package redfish_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	rfa "github.com/BudEcosystem/dc-twin/internal/adapter/redfish"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// everyDialect is an estate with two devices of one profile for every captured dialect.
func everyDialect(t *testing.T) (*twin.Twin, *rfa.Adapter, map[string][2]*model.Device) {
	t.Helper()
	return everyDialectSeeded(t, 7)
}

func everyDialectSeeded(t *testing.T, seed int) (*twin.Twin, *rfa.Adapter, map[string][2]*model.Device) {
	t.Helper()
	b, err := os.ReadFile("../../../examples/estates/oracle-libredfish.yaml")
	if err != nil {
		t.Fatal(err)
	}
	y := strings.ReplaceAll(string(b), "servers: 1", "servers: 2")
	y = strings.Replace(y, "positions: 4\n              racks:\n", "positions: 4\n              racks:\n                - { name: a03, position: 3, format: nvidia/gb300-nvl72 }\n", 1)
	y = strings.ReplaceAll(y, "capacityW: 600000", "capacityW: 900000")
	y = strings.Replace(y, "seed: 7", fmt.Sprintf("seed: %d", seed), 1)
	path := filepath.Join(t.TempDir(), "every-dialect.yaml")
	if err := os.WriteFile(path, []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate(path)
	if err != nil {
		t.Fatal(err)
	}
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	pairs := map[string][2]*model.Device{}
	for _, d := range tw.Engine.M.Devices {
		if !d.HasBMC() || d.Dialect == "" {
			continue
		}
		p := pairs[d.Dialect]
		if p[0] == nil {
			p[0] = d
		} else if p[1] == nil && d.ProfileName == p[0].ProfileName {
			p[1] = d
		}
		pairs[d.Dialect] = p
	}
	for name := range reg.Redfish {
		if dl, _ := reg.Dialect(name); dl != nil && dl.Spec.Backend == "mockup" && pairs[name][1] == nil {
			t.Errorf("%s: the test has no two devices of it", name)
		}
	}
	return tw, tw.Adapter("redfish").(*rfa.Adapter), pairs
}

// crawl is every resource the BMC serves: what its links reach, and what its capture holds
// whether linked or not. A schema or a message registry is the vendor's text, the same on every
// machine, and is left out; an attribute registry holds the machine's own names and is not.
func crawl(t *testing.T, tw *twin.Twin, a *rfa.Adapter, d *model.Device) map[string]map[string]any {
	t.Helper()
	todo := []string{"/redfish/v1"}
	for p := range captureOf(t, tw, d) {
		todo = append(todo, p)
	}
	docs, seen := map[string]map[string]any{}, map[string]bool{}
	for len(todo) > 0 {
		p := strings.TrimSuffix(todo[len(todo)-1], "/")
		todo = todo[:len(todo)-1]
		if seen[p] || strings.Contains(p, "/JsonSchemas") || strings.Contains(p, "/SchemaStore") {
			continue
		}
		seen[p] = true
		doc, ok := a.Get(d.Path, p)
		if !ok || doc["$schema"] != nil {
			continue
		}
		b, err := json.Marshal(doc) // what a client reads, and nothing of the renderer's
		if err != nil {
			t.Fatal(err)
		}
		doc = map[string]any{}
		_ = json.Unmarshal(b, &doc)
		docs[p] = doc
		leaves(doc, "", func(prop, v string) {
			if strings.HasSuffix(prop, "@odata.id") && strings.HasPrefix(v, "/redfish/v1") {
				link, _, _ := strings.Cut(v, "#")
				todo = append(todo, link)
			}
		})
	}
	return docs
}

// captureOf is the device's captured tree, as recorded.
func captureOf(t *testing.T, tw *twin.Twin, d *model.Device) map[string]map[string]any {
	t.Helper()
	dl, _ := tw.Reg.Dialect(d.Dialect)
	if dl == nil || dl.Spec.Backend != "mockup" {
		return nil
	}
	dir, err := twin.AssetPath(tw.Reg, dl.Spec.Mockup)
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]map[string]any{}
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || e.Name() != "index.json" {
			return err
		}
		rel, _ := filepath.Rel(dir, filepath.Dir(p))
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		doc := map[string]any{}
		if json.Unmarshal(b, &doc) == nil {
			docs["/"+filepath.ToSlash(rel)] = doc
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// leaves calls f with every string in v and the property it is under ("Oem.Dell.ServiceTag").
func leaves(v any, prop string, f func(prop, s string)) {
	switch x := v.(type) {
	case string:
		f(prop, x)
	case []any:
		for i, e := range x {
			leaves(e, prop+"["+strconv.Itoa(i)+"]", f)
		}
	case map[string]any:
		for k, e := range x {
			p := k
			if prop != "" {
				p = prop + "/" + k
			}
			leaves(e, p, f)
		}
	}
}

var (
	// a property that by its name holds an identity
	identityName = regexp.MustCompile(`(?i)(serial(number|no|numbers)?|uuid|guid|macaddress(es)?[0-9]?|macaddr|(router|base)mac[0-9]?|wwn|wwpn|wwnn|nqn|iqn|eui|duid|durablename|servicetag|assettag|(^|\.)(nodeid|systemid|uniqueid)|identifier|engineid|initiatorname|chassisid|portid|hostname|fqdn|racname|commonname(_cn)?|identificationnumber|serviceidentification|switchconnection(id)?|sku|thumbprint|fingerprint)$`)
	// and a value that is one wherever it is
	anIdentity = regexp.MustCompile(`(?i)(^|[^0-9a-f:-])([0-9a-f]{2}[:-]){5,15}[0-9a-f]{2}($|[^0-9a-f:-])|[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}|MAC[(:][0-9a-f]{12}`)
)

func identityLike(prop, v string) bool {
	return !isLink(prop, v) && (named(prop) || strings.ContainsAny(v, ":-(") && anIdentity.MatchString(v))
}

func isLink(prop, v string) bool {
	return v == "" || strings.HasPrefix(v, "/redfish/") || strings.Contains(prop, "@odata.")
}

var namedProps = map[string]bool{} // identityName's answers

func named(prop string) bool {
	last := prop[strings.LastIndexByte(prop, '/')+1:] // identityName looks at no more
	last, _, _ = strings.Cut(last, "[")
	is, ok := namedProps[last]
	if !ok {
		is = identityName.MatchString(last)
		namedProps[last] = is
	}
	return is
}

// words are the parts of a value that text elsewhere may quote ("Drive S6C1NA0TA00957 ...").
func words(v string) []string {
	return strings.FieldsFunc(strings.ToLower(v), func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'z') })
}

func digits(w string) int {
	n := 0
	for _, r := range w {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n
}

// mayBeEqual are the identity-like values two machines of one model do share, and why.
var mayBeEqual = []struct {
	why       string
	path      *regexp.Regexp // nil: any
	prop, val *regexp.Regexp // nil: any
}{
	{why: "the part has none", val: regexp.MustCompile(`(?i)^\s*(n/?a|none|null|unknown|not specified|default string|no link|auto|free form asset tag|[0:-]+|00:00:00:00:00:02|00000000-0000-0000-0000-000000000000|00-00-00-00-00-00:+.*)\s*$`)},
	{why: "a part number, or a model's or chip's code", prop: regexp.MustCompile(`(?i)(^|/)SKU$`), val: regexp.MustCompile(`^(0x[0-9A-F]{8}|MBF2H536C-CECOT|MM#999HCV|P[0-9]{5}-[0-9B]{3}|[0-9]{6}-001|0[12][A-Z]{2}[0-9]{3}|7Z23CTO1WW|920-24387-2540-000|810)$`)},
	{why: "the machine types an attribute registry is for", path: regexp.MustCompile(`(?i)registr`), prop: regexp.MustCompile(`SupportedSystems\[\d+\]/SystemId$`)},
	{why: "the vendor's text in an attribute registry, which names a setting", path: regexp.MustCompile(`(?i)registr`), prop: regexp.MustCompile(`/HelpText$`)},
	// Lenovo names a NIC's settings after its MAC, in the registry's text and as the keys of the
	// Bios resource, which a client writes: the twin does not rename settings.
	{why: "a BIOS setting's name", path: regexp.MustCompile(`(?i)registr`), prop: regexp.MustCompile(`(Name|Path|Attribute|DependencyFor)$`), val: regexp.MustCompile(`^(\./)?MellanoxNetworkAdapter[-_]A088C2C36F6E[-_]`)},
	// the switch at the other end of a cable is not the machine's: two machines on one switch
	// report the same one
	{why: "the connected switch and its port (Dell)", prop: aSwitch},
	{why: "the LLDP neighbour", prop: regexp.MustCompile(`(^|/)LLDPReceive/`)},
	{why: "Dell's code of the model", prop: regexp.MustCompile(`LCAttributes\.1\.SystemID$`)},
	{why: "a port's number on its adapter", prop: regexp.MustCompile(`(^|/)PortId$`), val: regexp.MustCompile(`^[0-9]I?$`)},
	{why: "the slot's label, not a tag", path: regexp.MustCompile(`^/redfish/v1/Chassis/DGX/PCIeDevices/`), prop: regexp.MustCompile(`^AssetTag$`)},
	{why: "a choice among fixed values (the manager's or the OS's name)", prop: regexp.MustCompile(`TrapSourceHostname$`)},
	{why: "the client of a captured session, not the machine", prop: regexp.MustCompile(`CurrentLoggedUsers\[\d+\]/IP_Hostname$`)},
	{why: "which vendor owns a Secure Boot key", prop: regexp.MustCompile(`(UefiSignatureOwner|OwnerGuid)$`)},
	{why: "a firmware volume's or a driver's type in a UEFI device path", prop: regexp.MustCompile(`UefiDevicePath$`), val: regexp.MustCompile(`^(VenHw|Fv|MemoryMapped)\(`)},
	{why: "a kind of error record or of part (UEFI CPER)", prop: regexp.MustCompile(`CPER/(NotificationType|SectionType|Oem/(Nvidia/)?FruID)$`)},
	{why: "an FPGA's strapped address where others have a UUID", val: regexp.MustCompile(`^STATIC:3:0$`)},
	{why: "the kind of device an update applies to (HPE)", path: regexp.MustCompile(`^/redfish/v1/UpdateService/`), prop: regexp.MustCompile(`(DeviceClass|Targets\[\d+\]|SoftwareId)$`)},
	// A captured certificate is served whole, with the fields and the fingerprint that match it:
	// vendors' authorities, and the BMC's own self-signed one, which the twin does not re-issue.
	{why: "a captured certificate", path: regexp.MustCompile(`/Certificates/|/SecureBootDatabases/|/UserCertificateMapping/`)},
	{why: "a captured certificate", prop: regexp.MustCompile(`SecurityCertificate\.\d\.(SerialNumber|(Issuer|Subject)CommonName)$`)},
	{why: "a captured certificate", path: regexp.MustCompile(`/HWCertificates/`)},
}

// notMachines are words of a captured identity that are its model's.
var notMachines = map[string]string{
	"gb200nvl": "in the BMC's host name, gb200nvl-bmc",
	"35353031": `"5501", in ASCII, in a Supermicro chassis' GUID; the BMC's MAC follows`,
}

func allowed(path, prop, v string) bool {
	for _, m := range mayBeEqual {
		if (m.path == nil || m.path.MatchString(path)) && (m.prop == nil || m.prop.MatchString(prop)) && (m.val == nil || m.val.MatchString(v)) {
			return true
		}
	}
	return false
}

// Two devices of one profile share no identity, in any resource of any captured dialect: a stack
// keys machines on serials, tags, UUIDs and MACs, and would take the two for one.
func TestNoTwoDevicesShareAnIdentity(t *testing.T) {
	tw, a, pairs := everyDialect(t)
	names := make([]string, 0, len(pairs))
	for n := range pairs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		pair := pairs[name]
		if pair[1] == nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			docs, others := crawl(t, tw, a, pair[0]), crawl(t, tw, a, pair[1])
			// what the captured machine's identities are, as words: neither device may quote one
			captured := map[string]bool{}
			for path, doc := range captureOf(t, tw, pair[0]) {
				if strings.Contains(path, "/JsonSchemas") || strings.Contains(path, "/SchemaStore") {
					continue
				}
				leaves(doc, "", func(prop, v string) {
					if isLink(prop, v) || !named(prop) || allowed(path, prop, v) {
						return
					}
					for _, w := range append(words(v), strings.ToLower(strings.ReplaceAll(v, ":", ""))) {
						if len(w) >= 7 && digits(w) >= 2 && notMachines[w] == "" {
							captured[w] = true
						}
					}
				})
			}
			first, shared, count := map[string]bool{}, map[string]string{}, 0
			for _, doc := range docs {
				leaves(doc, "", func(prop, v string) {
					if identityLike(prop, v) {
						first[v] = true
						count++
					}
				})
			}
			for path, doc := range others {
				leaves(doc, "", func(prop, v string) {
					if isLink(prop, v) {
						return
					}
					if first[v] && identityLike(prop, v) && !allowed(path, prop, v) {
						shared[v] = path + "#" + prop
						return
					}
					if digits(v) < 2 { // as no word of captured
						return
					}
					for _, w := range words(v) {
						if captured[w] && !allowed(path, prop, v) {
							shared[v] = path + "#" + prop + " (the capture's " + w + ")"
						}
					}
				})
			}
			t.Logf("%d resources, %d identity-like values, %d different", len(docs), count, len(first))
			vs := make([]string, 0, len(shared))
			for v := range shared {
				vs = append(vs, v)
			}
			sort.Strings(vs)
			for _, v := range vs {
				t.Errorf("%s and %s both serve %.90q at %s", pair[0].Path, pair[1].Path, v, shared[v])
			}
		})
	}
}

// What Redfish says of a machine is what the twin's other doors say of it: IPMI's FRU and system
// GUID, a vm host's SMBIOS and the DHCP client's identifiers are all the model's Identity.
func TestEveryDialectServesTheModelsIdentity(t *testing.T) {
	_, a, pairs := everyDialect(t)
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range pairs {
		dl, _ := reg.Dialect(name)
		if dl == nil || dl.Spec.Backend != "mockup" {
			continue
		}
		for _, d := range pair {
			at := func(ref string) string {
				path, prop, _ := strings.Cut(ref, "#")
				doc, _ := a.Get(d.Path, path)
				var v any = doc
				for _, k := range strings.Split(prop, ".") {
					m, _ := v.(map[string]any)
					v = m[k]
				}
				s, _ := v.(string)
				return s
			}
			for kind, want := range map[string]string{"serial": d.Identity.Serial, "serviceTag": d.Identity.Serial, "sku": d.Identity.Serial, "uuid": d.Identity.UUID} {
				if ref := dl.Spec.Bind[kind]; ref != "" && at(ref) != want {
					t.Errorf("%s: %s is %q, the model's is %q", d.Path, ref, at(ref), want)
				}
			}
			if got := at(dl.Spec.BMCPort + "#MACAddress"); dl.Spec.BMCPort != "" && !strings.EqualFold(got, d.Identity.BMCMAC) {
				t.Errorf("%s: the BMC's MAC is %q, the model's is %q", d.Path, got, d.Identity.BMCMAC)
			}
		}
	}
}

// Each vendor's other forms of an identity agree with the plain one, as they do on the hardware.
func TestDerivedFormsAgree(t *testing.T) {
	_, a, pairs := everyDialect(t)
	get := func(d *model.Device, path string) map[string]any {
		doc, ok := a.Get(d.Path, path)
		if !ok {
			t.Fatalf("%s: no %s", d.Path, path)
		}
		b, _ := json.Marshal(doc)
		doc = map[string]any{}
		_ = json.Unmarshal(b, &doc)
		return doc
	}
	values := func(doc map[string]any, prop string) []string {
		var out []string
		leaves(doc, "", func(p, v string) {
			if p == prop || strings.HasSuffix(p, "/"+prop) {
				out = append(out, v)
			}
		})
		return out
	}
	is := func(d *model.Device, path, prop, want string) {
		t.Helper()
		got := values(get(d, path), prop)
		if len(got) == 0 {
			t.Errorf("%s: %s has no %s", d.Path, path, prop)
		}
		for _, v := range got {
			if v != want {
				t.Errorf("%s: %s#%s is %q, want %q", d.Path, path, prop, v, want)
			}
		}
	}
	for _, name := range []string{"oem-dell/idrac", "oem-dell/idrac-multi-dpu"} {
		for _, d := range pairs[name] {
			const system, attributes = "/redfish/v1/Systems/System.Embedded.1", "/redfish/v1/Managers/iDRAC.Embedded.1/Attributes"
			tag, mac := d.Identity.Serial, strings.ToLower(d.Identity.BMCMAC)
			is(d, "/redfish/v1", "ServiceTag", tag)
			is(d, "/redfish/v1", "ManagerMACAddress", mac)
			is(d, "/redfish/v1/Chassis/System.Embedded.1", "SKU", tag)
			for _, prop := range []string{"SKU", "SerialNumber", "ChassisServiceTag", "NodeID"} {
				is(d, system, prop, tag)
			}
			is(d, attributes, "CurrentNIC.1.MACAddress", mac)
			is(d, attributes, "CurrentNIC.1.DNSRacName", rfa.Hostname(d))
			// SMBIOS stores a UUID's first three fields least significant byte first
			u := strings.ReplaceAll(d.Identity.UUID, "-", "")
			raw := u[6:8] + u[4:6] + u[2:4] + u[0:2] + u[10:12] + u[8:10] + u[14:16] + u[12:14] + u[16:]
			backwards := ""
			for i := len(raw); i > 0; i -= 2 {
				backwards += raw[i-2 : i]
			}
			dashed := func(h string) string { return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:] }
			is(d, system, "smbiosGUID", dashed(raw))
			is(d, system, "PlatformGUID", dashed(backwards))
			is(d, system, "UUID", d.Identity.UUID)
		}
	}
	for _, d := range pairs["oem-supermicro/redfish"] {
		m := strings.ToUpper(strings.ReplaceAll(d.Identity.BMCMAC, ":", ""))
		is(d, "/redfish/v1/Chassis/1", "GUID", "35353031-4D53-"+m[:4]+"-"+m[4:8]+"-"+m[8:]+"00000000")
	}
	for _, d := range pairs["oem-lenovo/xcc"] {
		is(d, "/redfish/v1", "UUID", d.Identity.UUID)
		drive := get(d, "/redfish/v1/Systems/1/Storage/M.2/Drives/Drive.M.2_Bay_0")
		if drive["SKU"] != drive["SerialNumber"] {
			t.Errorf("%s: a drive's SKU is %v and its serial %v", d.Path, drive["SKU"], drive["SerialNumber"])
		}
	}
	for _, d := range pairs["nvidia/bluefield"] {
		doc := get(d, "/redfish/v1/Systems/Bluefield/Oem/Nvidia")
		mac, guid := values(doc, "BaseMAC"), values(doc, "BaseGUID")
		if len(mac) != 1 || len(guid) != 1 || guid[0] != mac[0][:6]+"0300"+mac[0][6:] {
			t.Errorf("%s: base GUID %v of base MAC %v", d.Path, guid, mac)
		}
	}
	// one NIC has one MAC, in its own resource and in the name of its boot option
	for _, d := range pairs["oem-hpe/ilo"] {
		macs := map[string]bool{}
		for i := 1; i <= 7; i++ {
			nic := get(d, fmt.Sprintf("/redfish/v1/Systems/1/EthernetInterfaces/%d", i))
			macs[strings.ToUpper(nic["MACAddress"].(string))] = true
		}
		fn := get(d, "/redfish/v1/Chassis/1/NetworkAdapters/DE080000/NetworkDeviceFunctions/0")
		mac, guid := strings.ReplaceAll(values(fn, "MACAddress")[0], ":", ""), values(fn, "NodeGUID")[0]
		if want := mac[:4] + ":" + mac[4:6] + "ff:ff" + mac[6:8] + ":" + mac[8:]; guid != want {
			t.Errorf("%s: node GUID %s of MAC %s, want %s", d.Path, guid, mac, want)
		}
		found := 0
		for i := 1; i < 40; i++ {
			doc, ok := a.Get(d.Path, fmt.Sprintf("/redfish/v1/Systems/1/BootOptions/%d", i))
			if !ok {
				continue
			}
			name, _ := doc["DisplayName"].(string)
			for m := range macs {
				if strings.Contains(name, m) {
					found++
				}
			}
		}
		if found == 0 {
			t.Errorf("%s: no boot option names a MAC of the system's NICs %v", d.Path, macs)
		}
	}
}

// Two machines on one switch report the same switch, as captured; what a NIC itself announces
// over LLDP is its own.
func TestMachinesReportTheSwitchTheyShare(t *testing.T) {
	tw, a, pairs := everyDialect(t)
	for name, ids := range map[string]int{"oem-dell/idrac": 0, "oem-dell/idrac-multi-dpu": 0, "oem-hpe/ilo": 0} {
		captured := captureOf(t, tw, pairs[name][0])
		var announced [2]map[string]string
		for i, d := range pairs[name] {
			announced[i] = map[string]string{}
			for path, doc := range crawl(t, tw, a, d) {
				was := map[string]string{}
				leaves(captured[path], "", func(prop, v string) { was[prop] = v })
				leaves(doc, "", func(prop, v string) {
					switch {
					case aSwitch.MatchString(prop):
						if v != was[prop] {
							t.Errorf("%s: %s#%s is %q, the capture's switch is %q", d.Path, path, prop, v, was[prop])
						}
						if aNIC.MatchString(v) {
							ids++
						}
					case strings.Contains(prop, "LLDPTransmit/ChassisId") && aNIC.MatchString(v):
						announced[i][path+"#"+prop] = v
					}
				})
			}
		}
		if strings.HasPrefix(name, "oem-dell") && ids == 0 {
			t.Errorf("%s: no connected switch was found", name)
		}
		for at, v := range announced[0] {
			if announced[1][at] == v {
				t.Errorf("%s: two machines announce %s at %s", name, v, at)
			}
		}
		if name == "oem-hpe/ilo" && len(announced[0]) == 0 {
			t.Errorf("%s: no port announces itself", name)
		}
	}
}

var aSwitch = regexp.MustCompile(`(^|[/.])Switch(Port)?Connection(ID)?$`)

var aNIC = regexp.MustCompile(`(?i)^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)

// A twin started again from the same estate and seed serves the same identities, with nothing
// kept from the first: a new state directory, and its captures read again. Another seed is other
// machines.
func TestIdentitiesSurviveARestart(t *testing.T) {
	vendors := []string{"oem-dell/idrac", "oem-lenovo/xcc", "oem-hpe/ilo", "oem-supermicro/redfish"}
	run := func(seed int) map[string]map[string]string { // dialect -> resource#property -> value
		rfa.ForgetTrees()
		tw, a, pairs := everyDialectSeeded(t, seed)
		defer tw.Down()
		out := map[string]map[string]string{}
		for _, name := range vendors {
			d := pairs[name][0]
			host := rfa.Hostname(d) // the rack's and the device's names: any seed's
			out[name] = map[string]string{}
			for path, doc := range crawl(t, tw, a, d) {
				leaves(doc, "", func(prop, v string) {
					if identityLike(prop, v) && !strings.Contains(v, host) && !allowed(path, prop, v) {
						out[name][path+"#"+prop] = v
					}
				})
			}
		}
		return out
	}
	first, again, other := run(7), run(7), run(8)
	for _, name := range vendors {
		if len(first[name]) < 50 || len(first[name]) != len(again[name]) {
			t.Errorf("%s: %d identities, then %d", name, len(first[name]), len(again[name]))
		}
		for at, v := range first[name] {
			if again[name][at] != v {
				t.Errorf("%s: %s is %q, and %q after a restart", name, at, v, again[name][at])
			}
			if other[name][at] == v {
				t.Errorf("%s: %s is %q with another seed too", name, at, v)
			}
		}
		t.Logf("%s: %d identities", name, len(first[name]))
	}
}
