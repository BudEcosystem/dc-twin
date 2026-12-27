package redfish

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Captured identities (D26). A capture is one machine's, and it writes that machine's identities
// in many places: under a property that says so (SerialNumber, scrubKeys), and inside other text
// (a NIC's name, a certificate's common name, a DHCP client's DUID). Each device answers with its
// own everywhere, derived so that values equal in the capture stay equal on the device.

// noIdentity are values a capture has where the part has no serial or tag: they name no device
// and are served as captured.
var noIdentity = map[string]bool{"n/a": true, "na": true, "none": true, "unknown": true, "not specified": true, "null": true}

// aboutNeighbour says a property describes the switch at the other end of a cable, not the machine:
// two machines on one switch report the same one, so it is served as captured. What the machine
// itself announces (LLDPTransmit) is the machine's.
func aboutNeighbour(property string) bool {
	switch property[strings.LastIndexByte(property, '.')+1:] { // iDRAC's attributes: "NIC.1.SwitchConnection"
	case "LLDPReceive", "SwitchConnectionID", "SwitchPortConnectionID", "SwitchConnection", "SwitchPortConnection":
		return true
	}
	return false
}

// captured is what a tree says about the machine it was captured from.
type captured struct {
	own      []string // the machine's own serial, in each form the capture has ("bind")
	hostname string   // the BMC's host name, when it holds the serial ("idrac-F54P1G3")
	// serials are the serials the tree gives anything (a drive, a DIMM), so that a boot option or
	// a log message that quotes one follows it
	serials map[string]bool
	// macs are the MACs the tree gives anything, by their form without separators ("5c257308f352"),
	// each as the machine's own NIC resources write it: a derived MAC depends on the captured
	// one's case (identity.Scrub), and one NIC's is written in capitals in one place and small
	// letters in another
	macs map[string]string
}

// capturedOf reads a tree's identities, once for every twin of the process.
func capturedOf(t *tree, orig map[string]string, system, bmcPort string) captured {
	t.capMu.Lock()
	defer t.capMu.Unlock()
	key := fmt.Sprint(orig, system, bmcPort)
	c, ok := t.captured[key]
	if !ok {
		c = readCaptured(t, orig, system, bmcPort)
		t.captured[key] = c
	}
	return c
}

func readCaptured(t *tree, orig map[string]string, system, bmcPort string) captured {
	c := captured{serials: map[string]bool{}, macs: map[string]string{}}
	for _, k := range []string{"serial", "serviceTag", "sku"} {
		if s := strings.TrimSpace(orig[k]); len(s) >= 7 && strings.ContainsAny(s, "0123456789") && !slices.Contains(c.own, s) {
			c.own = append(c.own, s)
		}
	}
	host := t.value(bmcPort + "#HostName")
	for _, s := range c.own {
		if strings.Contains(host, s) {
			c.hostname = host
		}
	}
	paths := make([]string, 0, len(t.docs))
	for path := range t.docs {
		if !strings.Contains(path, "/JsonSchemas/") && !strings.Contains(path, "/SchemaStore/") {
			paths = append(paths, path)
		}
	}
	// the system's own NICs first, then in path order, so every start agrees on a MAC's form
	nics := system + "/EthernetInterfaces/"
	sort.Slice(paths, func(i, j int) bool {
		if a, b := strings.HasPrefix(paths[i], nics), strings.HasPrefix(paths[j], nics); a != b {
			return a
		}
		return paths[i] < paths[j]
	})
	for _, path := range paths {
		// read past the tree's cache, which holds what clients ask for
		raw, err := os.ReadFile(t.docs[path])
		if err != nil || !holdsIdentity(raw) {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil {
			c.collect(doc)
		}
	}
	return c
}

// holdsIdentity says a raw document has a property collect looks for: most have none.
func holdsIdentity(raw []byte) bool {
	if bytes.Contains(raw, []byte(`MACAddress"`)) {
		return true
	}
	for k, kind := range scrubKeys {
		if kind == "serial" && bytes.Contains(raw, []byte(`"`+k+`"`)) {
			return true
		}
	}
	return false
}

func (c captured) collect(v any) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			c.collect(e)
		}
	case map[string]any:
		for _, k := range []string{"MACAddress", "PermanentMACAddress"} { // in this order
			if s, _ := x[k].(string); len(s) == 17 && !placeholderMAC(s) {
				if bare := bareMAC(s); c.macs[bare] == "" {
					c.macs[bare] = s
				}
			}
		}
		for k, e := range x {
			if s, ok := e.(string); ok {
				if scrubKeys[k] == "serial" && quotable(s) && !strings.ContainsFunc(s, notAlnum) {
					c.serials[s] = true
				}
				continue
			}
			c.collect(e)
		}
	}
}

func bareMAC(s string) string {
	return strings.ToLower(strings.NewReplacer(":", "", "-", "").Replace(s))
}

// quotable says s is long and mixed enough that text holding it means that serial.
func quotable(s string) bool {
	digits := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	return len(s) >= 7 && digits >= 3 && strings.Trim(s, "0") != ""
}

func notAlnum(r rune) bool {
	return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
}

// scrubText replaces the captured machine's identities within text: its host name and serial,
// the serials and MACs of its parts, and any MAC written with separators.
func (b *bmc) scrubText(s string) string {
	if len(s) < 7 || strings.HasPrefix(s, "/redfish/") { // a link names a resource by its id
		return s
	}
	if h := b.captured.hostname; h != "" {
		s = strings.ReplaceAll(s, h, b.hostname)
	}
	for _, own := range b.captured.own {
		s = strings.ReplaceAll(s, own, b.dev.Identity.Serial)
	}
	if strings.ContainsAny(s, ":-") {
		s = b.scrubTextMACs(s)
	}
	if strings.Contains(s, "MAC(") || strings.Contains(s, "NVMe(") || strings.Contains(s, "GPT,") { // a UEFI device path
		s = devicePathMAC.ReplaceAllStringFunc(s, func(m string) string { return "MAC(" + b.scrubCompactMAC(m[4:]) })
		s = devicePathNVMe.ReplaceAllStringFunc(s, func(m string) string {
			i := strings.IndexByte(m, ',') + 1
			return m[:i] + b.scrubReversedEUI(m[i:])
		})
		s = devicePathPartition.ReplaceAllStringFunc(s, func(m string) string { return "GPT," + b.scrubValue("uuid", m[4:]) })
	} else {
		s = b.scrubWords(s)
	}
	return s
}

// scrubWords replaces each word of s that is a captured serial or MAC.
func (b *bmc) scrubWords(s string) string {
	var out strings.Builder
	done := 0
	for i := 0; i < len(s); {
		if notAlnum(rune(s[i])) {
			i++
			continue
		}
		end := i + 1
		for end < len(s) && !notAlnum(rune(s[end])) {
			end++
		}
		word, is := s[i:end], ""
		switch {
		case b.captured.serials[word]:
			is = b.scrubValue("serial", word)
		case len(word) == 12 && (b.captured.macs[strings.ToLower(word)] != "" ||
			strings.HasSuffix(s[:i], "MAC:") && compactMAC.MatchString(word)): // "UEFI HTTPv4 (MAC:5C257308F362)"
			is = b.scrubCompactMAC(word)
		}
		if is != "" {
			out.WriteString(s[done:i])
			out.WriteString(is)
			done = end
		}
		i = end
	}
	if done == 0 {
		return s
	}
	out.WriteString(s[done:])
	return out.String()
}

var (
	compactMAC          = regexp.MustCompile(`^[0-9A-Fa-f]{12}$`)
	devicePathMAC       = regexp.MustCompile(`MAC\([0-9A-Fa-f]{12}`)
	devicePathNVMe      = regexp.MustCompile(`NVMe\(0x[0-9A-Fa-f]+,([0-9A-Fa-f]{2}-){7}[0-9A-Fa-f]{2}`)
	devicePathPartition = regexp.MustCompile(`GPT,[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}`)
)

// scrubTextMACs replaces each run of six two-digit groups, and the MAC a DHCP DUID ends with. A
// run of another length (a fingerprint, a time) is no MAC.
func (b *bmc) scrubTextMACs(s string) string {
	var out strings.Builder
	done := 0
	for i := 0; i+17 <= len(s); {
		if !isHex(s[i]) || !isHex(s[i+1]) || s[i+2] != ':' && s[i+2] != '-' || i > 0 && (isHex(s[i-1]) || s[i-1] == s[i+2]) {
			i++
			continue
		}
		sep, groups, end := s[i+2], 1, i+2
		for end+2 < len(s) && s[end] == sep && isHex(s[end+1]) && isHex(s[end+2]) {
			groups, end = groups+1, end+3
		}
		if end < len(s) && (isHex(s[end]) || s[end] == sep) {
			i = end
			continue
		}
		at := -1
		switch {
		case groups == 6:
			at = i
		case groups == 14 || groups == 16: // DUID-LLT over Ethernet, bare or with its length
			if d := end - (14*3 - 1); s[d:d+11] == strings.ReplaceAll("00:01:00:01", ":", string(sep)) {
				at = end - 17
			}
		}
		if at >= 0 && !placeholderMAC(s[at:end]) {
			out.WriteString(s[done:at])
			out.WriteString(b.scrubValue("mac", s[at:end]))
			done = end
		}
		i = end
	}
	if done == 0 {
		return s
	}
	out.WriteString(s[done:])
	return out.String()
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func (b *bmc) scrubValue(kind, s string) string {
	if noIdentity[strings.ToLower(strings.TrimSpace(s))] {
		return s
	}
	switch kind {
	case "serial":
		if v, ok := b.orig["serial"]; ok && v == s {
			return b.dev.Identity.Serial
		}
		for _, own := range b.captured.own {
			if s == own {
				return b.dev.Identity.Serial
			}
		}
	case "uuid":
		if v := b.orig["uuid"]; v != "" && strings.EqualFold(v, s) {
			return b.dev.Identity.UUID
		}
	case "mac":
		if mac, ok := b.dpuHostMAC(s); ok {
			return sameCase(mac, s)
		}
		if strings.EqualFold(b.orig["bmcMAC"], s) {
			return sameCase(b.dev.Identity.BMCMAC, s)
		}
		if compactMAC.MatchString(s) {
			return b.scrubCompactMAC(s)
		}
		if form := b.captured.macs[bareMAC(s)]; form != "" && strings.Contains(s, ":") {
			return sameCase(b.a.id.Scrub(kind, b.dev.Path, b.dev.Identity.ProfileMajor, form), s)
		}
	case "bmcMAC": // the BMC's own, alone or at the end of its DUID, whatever the capture has
		if i := len(s) - len(b.dev.Identity.BMCMAC); i >= 0 && b.dev.Identity.BMCMAC != "" {
			return s[:i] + sameCase(b.dev.Identity.BMCMAC, s)
		}
		return s
	case "hostname":
		return b.hostname
	case "smbiosGUID", "platformGUID":
		return b.dellGUID(kind, s)
	case "macGUID":
		return b.scrubMACGUID(s)
	case "guidOfBMCMAC":
		return b.scrubGUIDOfBMCMAC(s)
	case "snmpEngineID":
		// RFC 3411: the enterprise's number, 4 for "text", and the text, here the machine's serial
		if len(s) > 12 && strings.HasPrefix(s, "0x8") && s[10:12] == "04" {
			return s[:12] + sameCase(hex.EncodeToString([]byte(b.dev.Identity.Serial)), s[2:])
		}
		return s
	case "iqn": // an initiator name that ends in the machine's serial
		return s[:strings.LastIndex(s, "-")+1] + b.dev.Identity.Serial
	case "wwn": // a durable name: an IEEE EUI-64 or NAA name, or a UUID
		if len(s) == 36 && s[14] >= '1' && s[14] <= '5' && strings.ContainsRune("89abAB", rune(s[19])) {
			kind = "uuid"
			break
		}
		vendor := 6 // an EUI-64 starts with the vendor's OUI
		if len(s) >= 32 || s[0] == '3' || s[0] == '5' {
			vendor = 7 // an NAA name has its type before that
		}
		return b.scrubHex(kind, s, vendor)
	case "hex":
		return b.scrubHex(kind, s, 0)
	}
	if kind == "uuid" && len(s) == 32 { // written without dashes
		if strings.HasPrefix(s, "00000000000010008000") { // a MAC in the base UUID (Lenovo's adapters)
			return s[:20] + b.scrubCompactMAC(s[20:])
		}
		return b.scrubHex(kind, s, 0)
	}
	return b.a.id.Scrub(kind, b.dev.Path, b.dev.Identity.ProfileMajor, s)
}

// sameCase writes v in capitals or small letters as like is.
func sameCase(v, like string) string {
	lower, upper := strings.ToLower(like), strings.ToUpper(like)
	switch {
	case lower == upper: // no letter to tell by
		return v
	case like == upper:
		return strings.ToUpper(v)
	case like == lower:
		return strings.ToLower(v)
	}
	return v
}

// placeholderMAC says s is no card's: all zeros ("not set"), or a fixed address with no vendor's
// OUI (the host's end of iDRAC's USB NIC, 00:00:00:00:00:02).
func placeholderMAC(s string) bool { return strings.HasPrefix(bareMAC(s), "000000") }

// scrubHex replaces the hexadecimal digits of s after the first keep, keeping its separators and
// case. One value written with and without separators gets one replacement.
func (b *bmc) scrubHex(kind, s string, keep int) string {
	bare := strings.ToLower(strings.ReplaceAll(s, "-", ""))
	m := hex.EncodeToString(b.a.id.Material("scrub:"+kind+":"+bare, b.dev.Path, b.dev.Identity.ProfileMajor, 0, 64))
	m = sameCase(m, s)
	out := []byte(s)
	k := 0
	for i := range out {
		if !isHex(out[i]) {
			continue
		}
		if k >= keep {
			out[i] = m[k%len(m)]
		}
		k++
	}
	return string(out)
}

// scrubReversedEUI is a drive's EUI-64 as a UEFI device path writes it, last byte first
// ("E8-05-01-21-9A-38-25-00" of 0025389A210105E8). It follows the drive's DurableName.
func (b *bmc) scrubReversedEUI(s string) string {
	parts := strings.Split(s, "-")
	slices.Reverse(parts)
	eui := b.scrubHex("wwn", strings.Join(parts, "-"), 6)
	parts = strings.Split(eui, "-")
	slices.Reverse(parts)
	return strings.Join(parts, "-")
}

// dellGUID is the system's UUID as iDRAC writes it in its DellSystem resource: smbiosGUID is the
// UUID's bytes as SMBIOS stores them (the first three fields least significant byte first), and
// PlatformGUID the same bytes last to first.
func (b *bmc) dellGUID(kind, s string) string {
	raw, err := hex.DecodeString(strings.ReplaceAll(b.dev.Identity.UUID, "-", ""))
	if err != nil || len(raw) != 16 {
		return b.a.id.Scrub("uuid", b.dev.Path, b.dev.Identity.ProfileMajor, s)
	}
	g := []byte{raw[3], raw[2], raw[1], raw[0], raw[5], raw[4], raw[7], raw[6]}
	g = append(g, raw[8:]...)
	if kind == "platformGUID" {
		for i, j := 0, len(g)-1; i < j; i, j = i+1, j-1 {
			g[i], g[j] = g[j], g[i]
		}
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", g[0:4], g[4:6], g[6:8], g[8:10], g[10:16])
}

// scrubMACGUID is a 64-bit GUID a NIC builds from its MAC: the MAC's OUI, two bytes of the
// vendor's, and the MAC's other half ("5c2573030008f352" of 5c:25:73:08:f3:52). It follows the
// MAC the device has for it.
func (b *bmc) scrubMACGUID(s string) string {
	d := strings.ReplaceAll(s, ":", "")
	if len(d) != 16 {
		return s
	}
	mac := b.scrubHostPFMAC(d[:6] + d[10:])
	if len(mac) != 12 {
		return s
	}
	d = mac[:6] + d[6:10] + mac[6:]
	out := []byte(s)
	for i, k := 0, 0; i < len(out); i++ {
		if out[i] != ':' {
			out[i] = d[k]
			k++
		}
	}
	return string(out)
}

// scrubGUIDOfBMCMAC is a GUID that holds the BMC's MAC, as a Supermicro chassis' does
// ("35353031-4D53-7CC2-5550-A8FF00000000" of 7C:C2:55:50:A8:FF).
func (b *bmc) scrubGUIDOfBMCMAC(s string) string {
	plain := func(m string) string { return strings.ToUpper(strings.ReplaceAll(m, ":", "")) }
	d, was, is := plain(strings.ReplaceAll(s, "-", "")), plain(b.orig["bmcMAC"]), plain(b.dev.Identity.BMCMAC)
	if len(was) != 12 || len(is) != 12 || !strings.Contains(d, was) {
		return b.a.id.Scrub("uuid", b.dev.Path, b.dev.Identity.ProfileMajor, s)
	}
	d = strings.Replace(d, was, is, 1)
	out := []byte(s)
	for i, k := 0, 0; i < len(out); i++ {
		if out[i] != '-' {
			out[i] = d[k]
			k++
		}
	}
	return string(out)
}

// scrubHostPFMAC is a BlueField's OEM base (host PF) MAC, written without separators.
func (b *bmc) scrubHostPFMAC(s string) string {
	if !compactMAC.MatchString(s) {
		return s
	}
	// the model's host PF port, when the profile has one, is that MAC (D71)
	if p := b.dev.PortBy["pf0hpf"]; p != nil && p.MAC != "" {
		return sameCase(strings.ReplaceAll(p.MAC, ":", ""), s)
	}
	return b.scrubCompactMAC(s)
}

// scrubCompactMAC scrubs a MAC written without separators ("5c257308f352", "5C257308F362" in a
// UEFI device path) to the value the rest of the tree gives that MAC.
func (b *bmc) scrubCompactMAC(s string) string {
	l := strings.ToLower(s)
	colon := l[0:2] + ":" + l[2:4] + ":" + l[4:6] + ":" + l[6:8] + ":" + l[8:10] + ":" + l[10:12]
	return sameCase(bareMAC(b.scrubValue("mac", colon)), s)
}
