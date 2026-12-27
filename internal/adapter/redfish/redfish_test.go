package redfish_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	rfa "github.com/BudEcosystem/dc-twin/internal/adapter/redfish"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/redfish"
)

func up(t *testing.T) (*twin.Twin, *rfa.Adapter) {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/lab-model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	return tw, tw.Adapter("redfish").(*rfa.Adapter)
}

func dev(tw *twin.Twin, path string) *model.Device { return tw.Engine.M.DeviceBy[path] }

func connect(t *testing.T, a *rfa.Adapter, d *model.Device) *gofish.APIClient {
	t.Helper()
	addr, _, ok := a.BMC(d.Path)
	if !ok {
		t.Fatalf("no BMC for %s", d.Path)
	}
	c, err := gofish.Connect(gofish.ClientConfig{Endpoint: "https://" + addr, Username: d.Identity.BMCUser, Password: d.Identity.BMCPassword, Insecure: true, BasicAuth: false})
	if err != nil {
		t.Fatalf("gofish connect %s: %v", d.Path, err)
	}
	t.Cleanup(c.Logout)
	return c
}

func TestGofishAgainstGB300Tray(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/a01/compute-tray-07")
	c := connect(t, a, d)
	svc := c.Service
	if svc.Vendor != "NVIDIA" || svc.Product != "GB BMC" {
		t.Fatalf("service root identity: %q %q", svc.Vendor, svc.Product)
	}
	chassis, err := svc.Chassis()
	if err != nil {
		t.Fatal(err)
	}
	var c0 *redfish.Chassis
	for _, ch := range chassis {
		if ch.ID == "Chassis_0" {
			c0 = ch
		}
	}
	if c0 == nil || c0.Model != "NVIDIA GB300" || c0.SerialNumber != d.Identity.Serial {
		t.Fatalf("Chassis_0: %+v (want model NVIDIA GB300, serial %s)", c0, d.Identity.Serial)
	}
	systems, err := svc.Systems()
	if err != nil {
		t.Fatal(err)
	}
	var sys *redfish.ComputerSystem
	for _, s := range systems {
		if s.ID == "System_0" {
			sys = s
		}
	}
	if sys == nil || sys.UUID != d.Identity.UUID || sys.PowerState != redfish.OnPowerState {
		t.Fatalf("System_0: %+v", sys)
	}
	mgrs, _ := svc.Managers()
	found := false
	for _, m := range mgrs {
		eths, _ := m.EthernetInterfaces()
		for _, e := range eths {
			if strings.EqualFold(e.MACAddress, d.Identity.BMCMAC) {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no manager interface carries the BMC MAC %s", d.Identity.BMCMAC)
	}
	// power off through Redfish: the engine changes, and the request is logged by canonical name
	since := tw.Engine.Seq()
	if err := sys.Reset(redfish.ForceOffResetType); err != nil {
		t.Fatal(err)
	}
	if got := tw.Engine.DeviceView(d)["power"]; got != model.Off {
		t.Fatalf("engine power after ForceOff: %v", got)
	}
	evs := tw.Engine.Events(since, func(e schema.Event) bool {
		return e.Request != nil && e.Request.Canonical == "power.off.force" && e.Request.Protocol == "redfish" && e.Path == d.Path
	})
	if len(evs) != 1 {
		t.Fatalf("want one power.off.force request event, got %d", len(evs))
	}
	sys2, _ := redfish.GetComputerSystem(c, sys.ODataID)
	if sys2.PowerState != redfish.OffPowerState {
		t.Fatalf("Redfish PowerState after ForceOff: %s", sys2.PowerState)
	}
	// a leak at the tray reaches its Redfish leak detectors
	if _, err := tw.Engine.Inject(d.Path, "generic/leak/tray-detector", nil, "", schema.EventSource{Class: "user"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	var ld map[string]any
	getJSON(t, a, d, "/redfish/v1/Chassis/Chassis_0/ThermalSubsystem/LeakDetection/LeakDetectors/Chassis_0_LeakDetector_0_Manifold", &ld)
	if ld["DetectorState"] != "Critical" {
		t.Fatalf("leak detector: %v", ld["DetectorState"])
	}
	var root map[string]any
	getJSON(t, a, d, "/redfish/v1/Chassis/Chassis_0", &root)
	if root["Status"].(map[string]any)["HealthRollup"] != "Critical" {
		t.Fatalf("chassis health rollup: %v", root["Status"])
	}
}

func getJSON(t *testing.T, a *rfa.Adapter, d *model.Device, path string, v any) {
	t.Helper()
	addr, _, _ := a.BMC(d.Path)
	req, _ := http.NewRequest("GET", "https://"+addr+path, nil)
	req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d %s", path, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatal(err)
	}
}

func TestEveryDialectAnswersWithItsIdentity(t *testing.T) {
	tw, a := up(t)
	cases := map[string][2]string{ // device → vendor, product (as libredfish keys on them)
		"site-1/hall-a/a01/compute-tray-01":       {"NVIDIA", "GB BMC"},
		"site-1/hall-a/a02/compute-tray-01":       {"NVIDIA", "GB200 NVL"},
		"site-1/hall-a/a01/switch-tray-01":        {"NVIDIA", "P3809"},
		"site-1/hall-a/a01/compute-tray-01/bf3-0": {"Nvidia", ""},
		"site-1/hall-a/b01/server-01":             {"Dell", "Integrated Dell Remote Access Controller"},
		"site-1/hall-a/b02/server-01":             {"", ""},
		"site-1/hall-a/c01/server-02":             {"HPE", "ProLiant DL385 Gen10 Plus v2"},
		"site-1/hall-a/b05/server-01":             {"Lenovo", ""},
		"site-1/hall-a/c02/server-01":             {"dc-twin", "Generic BMC"},
	}
	for path, want := range cases {
		d := dev(tw, path)
		if d == nil {
			t.Fatalf("no device %s", path)
		}
		c := connect(t, a, d)
		if c.Service.Vendor != want[0] || (want[1] != "" && c.Service.Product != want[1]) {
			t.Errorf("%s: vendor %q product %q, want %v", path, c.Service.Vendor, c.Service.Product, want)
		}
		systems, err := c.Service.Systems()
		if err != nil || len(systems) == 0 {
			t.Errorf("%s: systems: %v", path, err)
			continue
		}
		t.Logf("%-42s %-8s %-40s system %s serial %q", path, c.Service.Vendor, c.Service.Product, systems[0].ID, systems[0].SerialNumber)
	}
	// the power shelf answers as Lite-On by its chassis
	shelf := dev(tw, "site-1/hall-a/a01/power-shelf-01")
	c := connect(t, a, shelf)
	ch, _ := c.Service.Chassis()
	if len(ch) == 0 || ch[0].Manufacturer != "LITE-ON TECHNOLOGY CORP." || ch[0].SerialNumber != shelf.Identity.Serial {
		t.Fatalf("liteon shelf chassis: %+v", ch)
	}
}

func TestBmclibPowerAcrossVendors(t *testing.T) {
	tw, a := up(t)
	for _, path := range []string{"site-1/hall-a/b01/server-01", "site-1/hall-a/b02/server-02", "site-1/hall-a/c02/server-02", "site-1/hall-a/b03/server-01"} {
		d := dev(tw, path)
		addr, _, _ := a.BMC(path)
		host, port, _ := strings.Cut(addr, ":")
		cl := bmclib.NewClient(host, d.Identity.BMCUser, d.Identity.BMCPassword, bmclib.WithRedfishPort(port), bmclib.WithRedfishUseBasicAuth(true))
		cl.Registry.Drivers = cl.Registry.Using("redfish")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := cl.Open(ctx); err != nil {
			cancel()
			t.Fatalf("%s: bmclib open: %v", path, err)
		}
		st, err := cl.GetPowerState(ctx)
		if err != nil || !strings.EqualFold(st, "on") {
			t.Fatalf("%s: power state %q %v", path, st, err)
		}
		if ok, err := cl.SetPowerState(ctx, "off"); !ok || err != nil {
			t.Fatalf("%s: power off: %v %v", path, ok, err)
		}
		if got := tw.Engine.DeviceView(d)["power"]; got != model.Off && got != model.PoweringOff {
			t.Fatalf("%s: engine power %v", path, got)
		}
		if ok, err := cl.SetBootDevice(ctx, "pxe", false, true); !ok || err != nil {
			t.Fatalf("%s: boot device: %v %v", path, ok, err)
		}
		bt := tw.Engine.DeviceView(d)["boot"].(map[string]any)
		if bt["overrideTarget"] != "Pxe" {
			t.Fatalf("%s: boot override %v", path, bt)
		}
		cl.Close(ctx)
		cancel()
		t.Logf("bmclib %s: power on→off, bootdev pxe → engine %v / %v", path, tw.Engine.DeviceView(d)["power"], bt["overrideTarget"])
	}
}

func TestSiteGatewayReachesABMCByHostName(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/a01/compute-tray-02")
	_, host, _ := a.BMC(d.Path)
	proxy, _ := url.Parse("http://" + tw.Net.Gateway)
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	req, _ := http.NewRequest("GET", "https://"+host+"/redfish/v1/Systems/System_0", nil)
	req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("through the gateway: %s", resp.Status)
	}
	req2, _ := http.NewRequest("GET", "https://10.99.99.99/redfish/v1", nil)
	if resp2, err := cl.Do(req2); err == nil {
		resp2.Body.Close()
		t.Fatal("the gateway must refuse addresses that are not estate endpoints")
	}
}

// BootProgress follows the model: None while off, OSRunning once booted, with the time the model
// changed. Ironic waits for it after a BIOS reboot; a frozen captured value stalls the step.
func TestBootProgressFollowsPower(t *testing.T) {
	tw, a := up(t)
	type progress struct {
		BootProgress struct{ LastState, LastStateTime string }
		PowerState   string
	}
	for path, sys := range map[string]string{
		"site-1/hall-a/c02/server-01":       "/redfish/v1/Systems/1",        // generated tree
		"site-1/hall-a/b02/server-01":       "/redfish/v1/Systems/1",        // Supermicro capture
		"site-1/hall-a/a01/compute-tray-07": "/redfish/v1/Systems/System_0", // GB300 capture
	} {
		d := dev(tw, path)
		read := func() progress {
			var p progress
			getJSON(t, a, d, sys, &p)
			return p
		}
		waitPower := func(want string) progress {
			deadline := time.Now().Add(2 * time.Minute)
			for {
				p := read()
				if p.PowerState == want || time.Now().After(deadline) {
					return p
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		if p := waitPower("On"); p.BootProgress.LastState != "OSRunning" {
			t.Fatalf("%s on: BootProgress %+v", path, p.BootProgress)
		}
		src := schema.EventSource{Class: "operator", Principal: "test"}
		if err := tw.Engine.Power(engine.Request{Path: d.Path, Canonical: "power.off.force", Source: src}); err != nil {
			t.Fatal(err)
		}
		off := waitPower("Off")
		if off.BootProgress.LastState != "None" {
			t.Fatalf("%s off: BootProgress %+v", path, off.BootProgress)
		}
		offAt, err := time.Parse(time.RFC3339, off.BootProgress.LastStateTime)
		if err != nil {
			t.Fatalf("%s: LastStateTime %q: %v", path, off.BootProgress.LastStateTime, err)
		}
		if err := tw.Engine.Power(engine.Request{Path: d.Path, Canonical: "power.on", Source: src}); err != nil {
			t.Fatal(err)
		}
		// On, then the profile's POST (boot.postSeconds, scaled), then the OS
		seen := map[string]bool{}
		on := waitPower("On")
		for deadline := time.Now().Add(2 * time.Minute); on.BootProgress.LastState != "OSRunning" && time.Now().Before(deadline); {
			seen[on.BootProgress.LastState] = true
			time.Sleep(100 * time.Millisecond)
			on = read()
		}
		onAt, _ := time.Parse(time.RFC3339, on.BootProgress.LastStateTime)
		if on.BootProgress.LastState != "OSRunning" || onAt.Before(offAt) {
			t.Fatalf("%s on again: BootProgress %+v (off at %s), seen %v", path, on.BootProgress, off.BootProgress.LastStateTime, seen)
		}
		if behaviourPost(d) > 0 && !seen["MemoryInitializationStarted"] {
			t.Fatalf("%s: BootProgress never showed POST on the way to OSRunning: %v", path, seen)
		}
	}
}

// The generated tree carries what an inspector records: CPU architecture and cores, and drives.
func TestGeneratedTreeInventory(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/c02/server-01")
	var cpu struct {
		ProcessorArchitecture, InstructionSet string
		TotalCores, TotalThreads              int
	}
	getJSON(t, a, d, "/redfish/v1/Systems/1/Processors/CPU_0", &cpu)
	if cpu.ProcessorArchitecture != "x86" || cpu.InstructionSet != "x86-64" || cpu.TotalCores != 32 || cpu.TotalThreads != 64 {
		t.Fatalf("CPU_0: %+v", cpu)
	}
	var coll struct {
		Members []struct {
			ID string `json:"@odata.id"`
		}
	}
	getJSON(t, a, d, "/redfish/v1/Systems/1/Storage", &coll)
	if len(coll.Members) != 1 {
		t.Fatalf("Storage members: %+v", coll.Members)
	}
	var st struct {
		Drives []struct {
			ID string `json:"@odata.id"`
		}
	}
	getJSON(t, a, d, coll.Members[0].ID, &st)
	if len(st.Drives) != 2 {
		t.Fatalf("drives: %+v", st.Drives)
	}
	var drive struct {
		CapacityBytes int64
		Protocol      string
	}
	getJSON(t, a, d, st.Drives[0].ID, &drive)
	if drive.CapacityBytes != 1920000000000 || drive.Protocol != "NVMe" {
		t.Fatalf("drive: %+v", drive)
	}
}

// A BMC's clock runs with the twin's, in its Manager's own offset; a stack that sets it (NICo
// does when it finds drift) sets where it runs from, not a value that then stands still.
func TestBMCClockRuns(t *testing.T) {
	tw, a := up(t)
	for path, mgr := range map[string]string{
		"site-1/hall-a/b01/server-01": "/redfish/v1/Managers/iDRAC.Embedded.1", // Dell capture
		"site-1/hall-a/c02/server-01": "/redfish/v1/Managers/1",                // generated tree
	} {
		d := dev(tw, path)
		var m struct{ DateTime, DateTimeLocalOffset string }
		getJSON(t, a, d, mgr, &m)
		got, err := time.Parse(time.RFC3339, m.DateTime)
		if err != nil {
			t.Fatalf("%s DateTime %q: %v", path, m.DateTime, err)
		}
		if drift := got.Sub(tw.Engine.Now()); drift > 5*time.Second || drift < -5*time.Second {
			t.Fatalf("%s DateTime %s is %v from the twin's clock", path, m.DateTime, drift)
		}
		if _, off := got.Zone(); m.DateTimeLocalOffset != "" && got.Format("-07:00") != m.DateTimeLocalOffset && !(off == 0 && m.DateTimeLocalOffset == "Z") {
			t.Fatalf("%s DateTime %s is not in its offset %s", path, m.DateTime, m.DateTimeLocalOffset)
		}

		set := tw.Engine.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		addr, _, _ := a.BMC(d.Path)
		req, _ := http.NewRequest("PATCH", "https://"+addr+mgr, strings.NewReader(`{"DateTime":"`+set+`"}`))
		req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
		req.Header.Set("Content-Type", "application/json")
		cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s PATCH DateTime: %d", path, resp.StatusCode)
		}
		getJSON(t, a, d, mgr, &m)
		got, _ = time.Parse(time.RFC3339, m.DateTime)
		if drift := got.Sub(tw.Engine.Now().Add(time.Hour)); drift > 5*time.Second || drift < -5*time.Second {
			t.Fatalf("%s after setting %s: DateTime %s", path, set, m.DateTime)
		}
	}
}

// A host's captured DPU resources follow the model's DPUs: a GB300 tray (one BlueField-3) shows
// one riser, a GB200 tray two, each with that DPU's own serial (what its BMC serves), and the
// Supermicro capture's BlueField-2, which the model's server lacks, is absent.
func TestHostDPUsAreTheModelsDPUs(t *testing.T) {
	tw, a := up(t)
	status := func(d *model.Device, path string) int {
		addr, _, _ := a.BMC(d.Path)
		req, _ := http.NewRequest("GET", "https://"+addr+path, nil)
		req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
		cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	members := func(d *model.Device, path string) string {
		var c struct{ Members []map[string]string }
		getJSON(t, a, d, path, &c)
		var ids []string
		for _, m := range c.Members {
			ids = append(ids, m["@odata.id"])
		}
		return strings.Join(ids, " ")
	}
	for tray, n := range map[string]int{"site-1/hall-a/a01/compute-tray-07": 1, "site-1/hall-a/a02/compute-tray-01": 2} {
		d := dev(tw, tray)
		chassis := members(d, "/redfish/v1/Chassis")
		for i := 1; i <= 2; i++ {
			riser := fmt.Sprintf("/redfish/v1/Chassis/Riser_Slot%d_BlueField_3_DPU", i)
			if i > n {
				if strings.Contains(chassis, riser) || status(d, riser) != http.StatusNotFound || status(d, riser+"/NetworkAdapters") != http.StatusNotFound {
					t.Fatalf("%s has %d DPU(s) but serves %s", tray, n, riser)
				}
				continue
			}
			var r struct{ SerialNumber string }
			getJSON(t, a, d, riser, &r)
			want := dev(tw, fmt.Sprintf("%s/bf3-%d", tray, i-1)).Identity.Serial
			if !strings.Contains(chassis, riser) || r.SerialNumber != want {
				t.Fatalf("%s %s: serial %q, want the DPU's %q (in collection: %v)", tray, riser, r.SerialNumber, want, strings.Contains(chassis, riser))
			}
			var na struct{ SerialNumber string }
			getJSON(t, a, d, riser+"/NetworkAdapters/"+strings.TrimPrefix(riser, "/redfish/v1/Chassis/"), &na)
			if na.SerialNumber != want {
				t.Fatalf("%s %s network adapter serial %q, want %q", tray, riser, na.SerialNumber, want)
			}
		}
	}
	smc := dev(tw, "site-1/hall-a/b02/server-01")
	for _, p := range []string{"/redfish/v1/Chassis/1/NetworkAdapters/10", "/redfish/v1/Systems/1/EthernetInterfaces/11"} {
		if status(smc, p) != http.StatusNotFound {
			t.Fatalf("Supermicro serves %s, a DPU its model lacks", p)
		}
	}
	if m := members(smc, "/redfish/v1/Chassis/1/NetworkAdapters"); strings.Contains(m, "/NetworkAdapters/10") || !strings.Contains(m, "/NetworkAdapters/9") {
		t.Fatalf("Supermicro NetworkAdapters: %s", m)
	}
}

// iDRAC schedules a job for a PATCH of Bios/Settings whatever attributes it carries: 202 and the
// job's Location, which libredfish's Dell setup reads (NICo's machine_setup).
func TestDellBiosPatchSchedulesAJob(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/b01/server-01")
	addr, _, _ := a.BMC(d.Path)
	body := `{"@Redfish.SettingsApplyTime":{"ApplyTime":"OnReset"},"Attributes":{"ProcVirtualization":"Disabled"}}`
	req, _ := http.NewRequest("PATCH", "https://"+addr+"/redfish/v1/Systems/System.Embedded.1/Bios/Settings", strings.NewReader(body))
	req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusAccepted || !strings.Contains(loc, "JID_") {
		t.Fatalf("PATCH Bios/Settings: %d, Location %q", resp.StatusCode, loc)
	}
	var job struct{ Id string }
	getJSON(t, a, d, loc, &job)
	if !strings.HasSuffix(loc, "/"+job.Id) {
		t.Fatalf("job at %s answers Id %q", loc, job.Id)
	}
}

// A BlueField's host PF MAC (its OEM BaseMAC, written without separators) is its own, not the
// capture's, so a stack keying machines on it (NICo's HostPFMacAddress) sees one per DPU; and a
// UEFI device path names a NIC by the MAC the rest of the tree gives that NIC.
func TestDPUMACsAreTheirOwn(t *testing.T) {
	tw, a := up(t)
	seen := map[string]string{}
	for _, p := range []string{"site-1/hall-a/a01/compute-tray-01/bf3-0", "site-1/hall-a/a01/compute-tray-02/bf3-0"} {
		d := dev(tw, p)
		var oem struct{ BaseMAC string }
		getJSON(t, a, d, "/redfish/v1/Systems/Bluefield/Oem/Nvidia", &oem)
		if len(oem.BaseMAC) != 12 || oem.BaseMAC == "5c257308f352" {
			t.Fatalf("%s BaseMAC %q is the capture's or malformed", p, oem.BaseMAC)
		}
		if other, dup := seen[oem.BaseMAC]; dup {
			t.Fatalf("%s and %s share BaseMAC %s", p, other, oem.BaseMAC)
		}
		seen[oem.BaseMAC] = p
		var eth struct{ MACAddress string }
		getJSON(t, a, d, "/redfish/v1/Systems/Bluefield/EthernetInterfaces/eth0", &eth)
		var boot struct{ UefiDevicePath string }
		getJSON(t, a, d, "/redfish/v1/Systems/Bluefield/BootOptions/Boot0000", &boot)
		want := "MAC(" + strings.ToUpper(strings.ReplaceAll(eth.MACAddress, ":", "")) + ","
		if eth.MACAddress == "5c:25:73:08:f3:62" || !strings.Contains(boot.UefiDevicePath, want) {
			t.Fatalf("%s: eth0 %s, Boot0000 %s (want %s)", p, eth.MACAddress, boot.UefiDevicePath, want)
		}
	}
}

// A GB tray boots from its DPU by the DPU's host PF MAC: the tray's UEFI network boot options
// for its BlueField name the BaseMAC that DPU's own BMC serves, in the option's name and in its
// device path alike (NICo's set_boot_order_dpu_first matches "UEFI HTTPv4 (MAC:<BaseMAC>)").
func TestTrayBootsFromItsDPUByTheDPUsMAC(t *testing.T) {
	tw, a := up(t)
	for _, p := range []string{"site-1/hall-a/a01/compute-tray-01", "site-1/hall-a/a01/compute-tray-02"} {
		var oem struct{ BaseMAC string }
		getJSON(t, a, dev(tw, p+"/bf3-0"), "/redfish/v1/Systems/Bluefield/Oem/Nvidia", &oem)
		want := strings.ToUpper(oem.BaseMAC)
		d := dev(tw, p)
		found := false
		for _, id := range []string{"Boot000B", "Boot000C", "Boot000D", "Boot000E"} {
			var bo struct{ DisplayName, UefiDevicePath string }
			getJSON(t, a, d, "/redfish/v1/Systems/System_0/BootOptions/"+id, &bo)
			if !strings.Contains(bo.DisplayName, "(MAC:"+want+")") || !strings.Contains(bo.UefiDevicePath, "MAC("+want+",") {
				t.Errorf("%s %s: %q %q, want its DPU's host PF %s in both", p, id, bo.DisplayName, bo.UefiDevicePath, want)
			}
			found = found || strings.HasPrefix(bo.DisplayName, "UEFI HTTPv4")
		}
		if !found {
			t.Errorf("%s: no UEFI HTTPv4 option for its DPU", p)
		}
		// the tray's other NICs keep one derived MAC in name and path
		var usb struct{ DisplayName, UefiDevicePath string }
		getJSON(t, a, d, "/redfish/v1/Systems/System_0/BootOptions/Boot0005", &usb)
		i := strings.Index(usb.DisplayName, "(MAC:")
		if i < 0 || !strings.Contains(usb.UefiDevicePath, "MAC("+usb.DisplayName[i+5:i+17]+",") || strings.Contains(usb.DisplayName, "EEA3AB6B5303") {
			t.Errorf("%s Boot0005: %q %q, want the same derived MAC in both", p, usb.DisplayName, usb.UefiDevicePath)
		}
	}
}

// behaviourPost is a profile's boot.postSeconds (0 when it has none).
func behaviourPost(d *model.Device) float64 {
	if b, ok := d.Profile.Spec.Behaviours["boot"]; ok {
		switch v := b["postSeconds"].(type) {
		case float64:
			return v
		case int:
			return float64(v)
		}
	}
	return 0
}

// A firmware update whose task is still running when its BMC is reset is lost with it (D53):
// once the BMC answers again, TaskService reports the task ended in Exception with TaskAborted,
// and nothing was staged.
func TestFirmwareTaskAbortedByBMCReset(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/c02/server-01") // generated tree
	addr, _, _ := a.BMC(d.Path)
	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	req, _ := http.NewRequest("POST", "https://"+addr+"/redfish/v1/UpdateService/Actions/UpdateService.SimpleUpdate",
		strings.NewReader(`{"ImageURI":"http://images.example/bmc-9.9.9.bin"}`))
	req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
	req.Header.Set("Content-Type", "application/json")
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusAccepted || loc == "" {
		t.Fatalf("SimpleUpdate: %d, Location %q", resp.StatusCode, loc)
	}
	// the task takes 20 s at the estate's timeScale (1 s); the BMC goes down 1 s (50 ms) after
	if err := tw.Engine.ResetBMC(engine.Request{Path: d.Path, Canonical: "bmc.reset", Source: schema.EventSource{Class: "stack", Principal: "test"}}); err != nil {
		t.Fatal(err)
	}
	type taskDoc struct {
		TaskState, TaskStatus string
		Messages              []struct{ MessageId string }
	}
	var task taskDoc
	went, back := false, false
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline) && !back; time.Sleep(100 * time.Millisecond) {
		up, _, _ := tw.Engine.BMCBehaviour(d)
		if !up {
			went = true
			continue
		}
		if !went {
			continue
		}
		req, _ := http.NewRequest("GET", "https://"+addr+loc, nil)
		req.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
		resp, err := cl.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &task) == nil {
			back = true
		}
	}
	if !back {
		t.Fatalf("the BMC did not go down and come back (went down %v)", went)
	}
	if task.TaskState != "Exception" || task.TaskStatus != "Critical" || len(task.Messages) == 0 || task.Messages[0].MessageId != "TaskEvent.1.0.TaskAborted" {
		t.Fatalf("after the BMC's reset: task %+v, want Exception/Critical/TaskAborted", task)
	}
	time.Sleep(2 * time.Second) // past the task's own completion time
	getJSON(t, a, d, loc, &task)
	if task.TaskState != "Exception" {
		t.Fatalf("the lost task later reports %s", task.TaskState)
	}
	tw.Engine.Read(func(*model.Model) {
		for comp, fw := range d.State.Firmware {
			if fw.Staged != "" || fw.Version == "bmc-9.9.9" {
				t.Errorf("%s: version %q staged %q after a lost update", comp, fw.Version, fw.Staged)
			}
		}
	})
}

// A device serves the firmware levels its profile states (D35): a dialect over its own product's
// capture serves the capture's levels, which every profile on it states as its baselines, and a
// dialect presenting another product's capture (the GB300 BMC over the GB200 capture) serves the
// profile's. So a profile's firmware list is what a reader of the device's FirmwareInventory finds.
func TestDevicesServeTheirProfilesFirmware(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, estate := range []string{"lab-model.yaml", "nvl72-nico.yaml", "mixed-hall.yaml", "oracle-libredfish.yaml"} {
		est, _, err := compile.LoadEstate("../../../examples/estates/" + estate)
		if err != nil {
			t.Fatal(err)
		}
		tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
		if err != nil {
			t.Fatal(err)
		}
		a := tw.Adapter("redfish").(*rfa.Adapter)
		checked := map[string]bool{} // one device per profile
		for _, d := range tw.Engine.M.Devices {
			if !d.HasBMC() || checked[d.ProfileName] {
				continue
			}
			spec, _ := reg.Dialect(d.Dialect)
			if spec == nil || spec.Spec.Backend != "mockup" {
				continue
			}
			checked[d.ProfileName] = true
			seen[d.ProfileName] = true
			baseline := map[string]string{}
			for _, fw := range d.Profile.Spec.Firmware {
				baseline[fw.Component] = fw.Baseline
			}
			for id, comp := range spec.Spec.Firmware {
				want, listed := baseline[comp]
				doc, ok := a.Get(d.Path, "/redfish/v1/UpdateService/FirmwareInventory/"+id)
				if !listed || !ok {
					continue
				}
				if got, _ := doc["Version"].(string); got != want {
					t.Errorf("%s (%s, dialect %s): %s serves %q, its profile's %s baseline is %q", estate, d.ProfileName, d.Dialect, id, got, comp, want)
				}
			}
		}
		tw.Down()
	}
	// the GB200 capture holds its GPUs' firmware at two levels (HGX_FW_GPU_1 differs), so the
	// tray keeps its profile's level whichever member a map ranges over first
	for _, p := range []string{"nvidia/gb200-compute-tray", "nvidia/gb300-compute-tray", "nvidia/bluefield-3"} {
		if !seen[p] {
			t.Errorf("no estate checked %s", p)
		}
	}
}

// A GB tray's GPU firmware inventory reports the model's GPUs (the capture has it Absent).
func TestGBTrayGPUFirmwareFollowsItsGPUs(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/a01/compute-tray-01")
	for i := 0; i < 4; i++ {
		for _, id := range []string{"HGX_FW_GPU_", "HGX_InfoROM_GPU_"} {
			doc, ok := a.Get(d.Path, "/redfish/v1/UpdateService/FirmwareInventory/"+id+strconv.Itoa(i))
			st, _ := doc["Status"].(map[string]any)
			if !ok || st["State"] != "Enabled" || st["Health"] != "OK" {
				t.Errorf("%s%d: status %v", id, i, st)
			}
		}
	}
}

// supermicroSetupAttrs is libredfish's Supermicro machine_setup_attrs (a51ffb1): each wanted
// attribute by its name without the _XXXX suffix, matched to every key of that name.
func supermicroSetupAttrs(cur map[string]any) map[string]any {
	byName := map[string][]string{}
	for k := range cur {
		name := k
		if i := strings.LastIndex(k, "_"); i >= 0 {
			name = strings.TrimRight(k[:i], "_")
		}
		byName[name] = append(byName[name], k)
	}
	want := map[string]any{}
	add := func(name string, v any) {
		for _, k := range byName[name] {
			want[k] = v
		}
	}
	add("QuietBoot", false)
	add("Re-tryBoot", "EFI Boot")
	add("CSMSupport", "Disabled")
	add("SecureBootEnable", false)
	add("TXTSupport", "Enabled")
	add("DeviceSelect", "TPM 2.0")
	add("IntelVTforDirectedI/O(VT-d)", "Enable")
	virt := "Enable"
	for _, k := range byName["IntelVirtualizationTechnology"] {
		if v := cur[k]; v == "Enabled" || v == "Disabled" {
			virt = "Enabled"
		}
	}
	add("IntelVirtualizationTechnology", virt)
	add("SR-IOVSupport", "Enabled")
	add("SR_IOVSupport", "Enabled")
	add("IPv4HTTPSupport", "Enabled")
	add("IPv4PXESupport", "Disabled")
	add("IPv6HTTPSupport", "Disabled")
	add("IPv6PXESupport", "Disabled")
	for k, v := range cur {
		if strings.HasPrefix(strings.SplitN(k, "_", 2)[0], "SecurityDeviceSupport") {
			if v == "Enabled" || v == "Disabled" {
				add("SecurityDeviceSupport", "Enabled")
			} else {
				add("SecurityDeviceSupport", "Enable")
			}
			break
		}
	}
	return want
}

// NICo's Supermicro machine_setup PATCHes the attributes it wants to the BIOS's settings object
// (/Bios/SD) and powers the host on; is_bios_setup (libredfish's diff_bios_bmc_attr) then wants
// the serial console fully enabled and every attribute applied in /Bios. Staged on an Off host,
// the PATCH applies at the power-on, as on a warm reset.
func TestSupermicroMachineSetupAppliesOnPowerOn(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/b02/server-01")
	diffs := func() []string {
		var out []string
		var sys struct {
			SerialConsole *struct {
				MaxConcurrentSessions *int
				SSH                   struct{ ServiceEnabled bool }
			}
		}
		getJSON(t, a, d, "/redfish/v1/Systems/1", &sys)
		var coll struct {
			Members []struct {
				ID string `json:"@odata.id"`
			}
		}
		getJSON(t, a, d, "/redfish/v1/Managers/1/SerialInterfaces", &coll)
		if len(coll.Members) == 0 {
			return []string{"no SerialInterfaces"}
		}
		var si map[string]any
		getJSON(t, a, d, coll.Members[len(coll.Members)-1].ID, &si)
		def := si["InterfaceEnabled"] == true
		for k, v := range map[string]string{"SignalType": "Rs232", "BitRate": "115200", "Parity": "None", "DataBits": "8",
			"StopBits": "1", "FlowControl": "None", "ConnectorType": "RJ45", "PinOut": "Cyclades"} {
			def = def && si[k] == v
		}
		if sc := sys.SerialConsole; sc == nil || !sc.SSH.ServiceEnabled || (sc.MaxConcurrentSessions != nil && *sc.MaxConcurrentSessions == 0) || !def {
			out = append(out, "serial_console")
		}
		var bios struct{ Attributes map[string]any }
		getJSON(t, a, d, "/redfish/v1/Systems/1/Bios", &bios)
		for k, v := range supermicroSetupAttrs(bios.Attributes) {
			exp, _ := json.Marshal(v)
			act, _ := json.Marshal(bios.Attributes[k])
			if _, ok := bios.Attributes[k]; !ok || string(exp) != string(act) {
				out = append(out, fmt.Sprintf("%s: %s, want %s", k, act, exp))
			}
		}
		return out
	}
	var bios struct {
		Settings struct {
			SettingsObject struct {
				ID string `json:"@odata.id"`
			}
		} `json:"@Redfish.Settings"`
		Attributes map[string]any
	}
	getJSON(t, a, d, "/redfish/v1/Systems/1/Bios", &bios)
	if bios.Settings.SettingsObject.ID != "/redfish/v1/Systems/1/Bios/SD" {
		t.Fatalf("Bios settings object %q, want /redfish/v1/Systems/1/Bios/SD", bios.Settings.SettingsObject.ID)
	}
	changed := map[string]any{}
	for k, v := range supermicroSetupAttrs(bios.Attributes) {
		exp, _ := json.Marshal(v)
		if act, _ := json.Marshal(bios.Attributes[k]); string(exp) != string(act) {
			changed[k] = v
		}
	}
	if len(changed) == 0 || len(diffs()) == 0 {
		t.Fatalf("the capture already has machine_setup's attributes: nothing to test")
	}
	if st, _, _ := send(t, a, d, "POST", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", `{"ResetType":"ForceOff"}`); st >= 300 {
		t.Fatalf("ForceOff: %d", st)
	}
	body, _ := json.Marshal(map[string]any{"Attributes": changed})
	if st, _, _ := send(t, a, d, "PATCH", bios.Settings.SettingsObject.ID, string(body)); st >= 300 {
		t.Fatalf("PATCH %s: %d", bios.Settings.SettingsObject.ID, st)
	}
	var sd struct{ Attributes map[string]any }
	getJSON(t, a, d, "/redfish/v1/Systems/1/Bios/SD", &sd)
	if len(sd.Attributes) != len(changed) || len(diffs()) == 0 {
		t.Fatalf("staged %d of %d attributes, or applied before the power-on (%v)", len(sd.Attributes), len(changed), sd.Attributes)
	}
	if st, _, _ := send(t, a, d, "POST", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", `{"ResetType":"On"}`); st >= 300 {
		t.Fatalf("On: %d", st)
	}
	deadline := time.Now().Add(10 * time.Second)
	for tw.Engine.DeviceView(d)["power"] != model.On && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := diffs(); len(got) != 0 {
		t.Fatalf("is_bios_setup false after the power-on: %v", got)
	}
	sd.Attributes = nil
	getJSON(t, a, d, "/redfish/v1/Systems/1/Bios/SD", &sd)
	if len(sd.Attributes) != 0 {
		t.Fatalf("Bios/SD still pending after the power-on: %v", sd.Attributes)
	}
}

// A BMC whose address is the stack's to give (dhcp: stack) has no address or name on the site
// until the stack's DHCP server leases it one: the gateway routes neither before; both after.
func TestAStackLeasedBMCIsReachableOnlyOnceLeased(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/nvl72-nico.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	a := tw.Adapter("redfish").(*rfa.Adapter)
	d := dev(tw, "site-1/hall-a/a03/compute-tray-01")
	_, host, ok := a.BMC(d.Path)
	if !ok {
		t.Fatal("no BMC")
	}
	if _, ok := tw.Net.Resolve(host + ":443"); ok {
		t.Fatalf("%s is routed before the stack leased it an address", host)
	}
	tw.Engine.SetLease(d.Path, &model.Lease{IP: "10.30.3.21", Server: "10.90.2.10"}, schema.EventSource{Class: "stack"})
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, byName := tw.Net.Resolve(host + ":443")
		_, byAddr := tw.Net.Resolve("10.30.3.21:443")
		if byName && byAddr {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after its lease: by name %v, by address %v", byName, byAddr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestHGXFirmwareFollowsTheModel: a Supermicro HGX host's captured GPU, NVSwitch and NIC inventory
// members are the model's gpu, nvswitch and nic firmware (D109), so an activated update moves them.
func TestHGXFirmwareFollowsTheModel(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/b02/server-01")
	if d == nil {
		t.Fatal("no b02/server-01 in lab-model")
	}
	version := func(id string) string {
		doc, ok := a.Get(d.Path, "/redfish/v1/UpdateService/FirmwareInventory/"+id)
		if !ok {
			t.Fatalf("%s not served", id)
		}
		v, _ := doc["Version"].(string)
		return v
	}
	for id, want := range map[string]string{"HGX_FW_GPU_SXM_3": "96.00.61.00.01", "GPU3": "96.00.61.00.01",
		"HGX_FW_NVSwitch_1": "96.10.35.00.01", "NIC4": "28.37.10.14", "BMC": "11.01.01"} {
		if got := version(id); got != want {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
	d.State.Firmware["gpu"].Staged = "96.00.9F.00.01"
	tw.Engine.ActivateFirmware(d.Path, 0)
	for _, id := range []string{"HGX_FW_GPU_SXM_1", "HGX_FW_GPU_SXM_8", "GPU5"} {
		if got := version(id); got != "96.00.9F.00.01" {
			t.Errorf("after activation %s: %q", id, got)
		}
	}
	if got := version("HGX_FW_NVSwitch_0"); got != "96.10.35.00.01" {
		t.Errorf("NVSwitch moved with the GPUs: %q", got)
	}
}

// TestHGXServesItsGPUs: a captured tree without GPU processors serves the model's (D109): each GPU
// with its serial, a chassis with temperature and power sensors, an Xid's health and SEL entry,
// and a Processor.Reset that clears what a GPU reset recovers.
func TestHGXServesItsGPUs(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/b02/server-01")
	if tw.Engine.DeviceView(d)["power"] != model.On {
		t.Skip("b02/server-01 is not on at start")
	}
	var procs struct{ Members []map[string]string }
	getJSON(t, a, d, "/redfish/v1/Systems/1/Processors", &procs)
	gpus, cpuSerials := 0, 0
	for _, m := range procs.Members {
		var p map[string]any
		getJSON(t, a, d, m["@odata.id"], &p)
		switch p["ProcessorType"] {
		case "GPU":
			gpus++
			if s, _ := p["SerialNumber"].(string); len(s) != 13 {
				t.Errorf("%s serial %q", m["@odata.id"], s)
			}
		case "CPU":
			if s, _ := p["SerialNumber"].(string); s != "" {
				cpuSerials++
			}
		}
	}
	if gpus != 8 || cpuSerials != 2 {
		t.Fatalf("Processors: %d GPUs, %d CPUs with serials", gpus, cpuSerials)
	}
	var chs struct{ Members []map[string]string }
	getJSON(t, a, d, "/redfish/v1/Chassis", &chs)
	found := false
	for _, m := range chs.Members {
		found = found || m["@odata.id"] == "/redfish/v1/Chassis/HGX_GPU_SXM_3"
	}
	if !found {
		t.Fatal("Chassis does not list HGX_GPU_SXM_3")
	}
	var temp, pw map[string]any
	getJSON(t, a, d, "/redfish/v1/Chassis/HGX_GPU_SXM_3/Sensors/HGX_GPU_SXM_3_TEMP_0", &temp)
	getJSON(t, a, d, "/redfish/v1/Chassis/HGX_GPU_SXM_3/Sensors/HGX_GPU_SXM_3_Power_0", &pw)
	if _, ok := temp["Reading"].(float64); !ok || temp["ReadingUnits"] != "Cel" {
		t.Errorf("temperature sensor: %v", temp)
	}
	if v, _ := pw["Reading"].(float64); v <= 0 {
		t.Errorf("power sensor: %v", pw)
	}
	// an Xid 48 on the third GPU: Critical on its processor, an entry in the SEL
	logs := len(d.State.Log)
	if _, err := tw.Engine.Inject(d.Path+"/gpu-2", "nvidia/xid/xid-48", nil, "", schema.EventSource{Class: "user"}); err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	getJSON(t, a, d, "/redfish/v1/Systems/1/Processors/GPU_SXM_3", &p)
	if st, _ := p["Status"].(map[string]any); st["Health"] != "Critical" {
		t.Fatalf("GPU_SXM_3 after Xid 48: %v", p["Status"])
	}
	if len(d.State.Log) <= logs || d.State.Log[len(d.State.Log)-1].Service != "SEL" {
		t.Fatalf("no SEL entry for the Xid")
	}
	// Processor.Reset clears it
	c := connect(t, a, d)
	resp, err := c.Post("/redfish/v1/Systems/1/Processors/GPU_SXM_3/Actions/Processor.Reset", map[string]any{"ResetType": "ForceRestart"})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	getJSON(t, a, d, "/redfish/v1/Systems/1/Processors/GPU_SXM_3", &p)
	if st, _ := p["Status"].(map[string]any); st["Health"] != "OK" {
		t.Fatalf("GPU_SXM_3 after Processor.Reset: %v", p["Status"])
	}
	if f := tw.Engine.Faults(d.Path + "/gpu-2"); len(f) != 0 {
		t.Fatalf("faults left after reset: %v", f)
	}
}

// A Supermicro BMC's system event log is Log1, not SEL: the twin's entries go there after the
// capture's, numbered after its highest id, so a reader that keeps the last id it read sees
// every power transition (Foundry T47, NCP BFX03-03). Clearing the manager's maintenance log
// leaves them.
func TestSupermicroLogsPowerInLog1(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/b02/server-01")
	const entries = "/redfish/v1/Systems/1/LogServices/Log1/Entries"
	type entry struct{ ID, MessageID, Created string }
	read := func() []entry {
		var col struct {
			Members []struct {
				ID        string `json:"Id"`
				MessageID string `json:"MessageId"`
				Created   string
			}
		}
		getJSON(t, a, d, entries, &col)
		var out []entry
		for _, m := range col.Members {
			out = append(out, entry{m.ID, m.MessageID, m.Created})
		}
		return out
	}
	captured := len(read())
	if captured == 0 {
		t.Fatal("the capture's Log1 is empty")
	}
	waitPower := func(want string) {
		deadline := time.Now().Add(10 * time.Second)
		for tw.Engine.DeviceView(d)["power"] != want && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
	}
	start := time.Now().Add(-time.Minute)
	for _, rt := range []string{"ForceOff", "On", "ForceRestart"} {
		if st, _, _ := send(t, a, d, "POST", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", `{"ResetType":"`+rt+`"}`); st >= 300 {
			t.Fatalf("%s: %d", rt, st)
		}
		if rt == "ForceOff" {
			waitPower(model.Off)
		} else {
			waitPower(model.On)
		}
	}
	got := read()
	var ids []string
	last := 0
	for _, e := range got[captured:] {
		n, err := strconv.Atoi(e.ID)
		if err != nil || n <= last || n <= captured {
			t.Fatalf("entry id %q after %d (captured %d): ids must be numeric and grow", e.ID, last, captured)
		}
		last = n
		if c, err := time.Parse(time.RFC3339, e.Created); err != nil || c.Before(start) {
			t.Fatalf("entry %s Created %q is not now", e.ID, e.Created)
		}
		ids = append(ids, e.MessageID)
	}
	want := []string{"OpenBMC.0.1.DCPowerOff", "OpenBMC.0.1.DCPowerOn", "OpenBMC.0.1.SystemRestart"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("Log1 twin entries %v, want %v", ids, want)
	}
	var one map[string]any
	getJSON(t, a, d, entries+"/"+got[len(got)-1].ID, &one)
	if one["MessageId"] != "OpenBMC.0.1.SystemRestart" {
		t.Fatalf("GET of the last entry: %v", one)
	}
	getJSON(t, a, d, entries+"/1", &one)
	if one["Id"] != "1" || one["Created"] == "" {
		t.Fatalf("captured entry 1: %v", one)
	}
	if st, _, _ := send(t, a, d, "POST", "/redfish/v1/Managers/1/LogServices/Log1/Actions/LogService.ClearLog", `{}`); st >= 300 {
		t.Fatalf("ClearLog: %d", st)
	}
	if n := len(read()); n != len(got) {
		t.Fatalf("clearing the manager's log changed the system's: %d entries, was %d", n, len(got))
	}
}

// A capture that lists its GPUs, under whichever system, keeps them: the twin adds none of its
// own, and a reset the captured GPU advertises is accepted, as before D109.
func TestCapturedGPUsAreNotServedTwice(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ estate, device, profile, gpu string }{
		{"dgx-nico-ready.yaml", "", "nvidia/dgx-h100", "GPU_SXM_1"},
		{"lab-model.yaml", "site-1/hall-a/a01/compute-tray-07", "", "GPU_0"},
	} {
		est, _, err := compile.LoadEstate("../../../examples/estates/" + c.estate)
		if err != nil {
			t.Fatal(err)
		}
		est.Spec.Stacks, est.Spec.Fidelity = nil, schema.FidelitySpec{Default: "model"}
		tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tw.Down)
		a := tw.Adapter("redfish").(*rfa.Adapter)
		var d *model.Device
		for _, x := range tw.Engine.M.Devices {
			if x.Path == c.device || (c.profile != "" && x.ProfileName == c.profile) {
				d = x
			}
		}
		if d == nil {
			t.Fatalf("%s: no device", c.estate)
		}
		var systems, chassis struct{ Members []map[string]string }
		getJSON(t, a, d, "/redfish/v1/Systems", &systems)
		for _, s := range systems.Members {
			if strings.HasSuffix(s["@odata.id"], "/HGX_Baseboard_0") {
				continue
			}
			var procs struct{ Members []map[string]string }
			getJSON(t, a, d, s["@odata.id"]+"/Processors", &procs)
			for _, m := range procs.Members {
				if strings.Contains(m["@odata.id"], "/GPU_") {
					t.Errorf("%s: the twin added %s beside the captured GPUs", d.ProfileName, m["@odata.id"])
				}
			}
		}
		getJSON(t, a, d, "/redfish/v1/Chassis", &chassis)
		seen := map[string]bool{}
		for _, m := range chassis.Members {
			if seen[m["@odata.id"]] {
				t.Errorf("%s: Chassis lists %s twice", d.ProfileName, m["@odata.id"])
			}
			seen[m["@odata.id"]] = true
		}
		gpu := "/redfish/v1/Systems/HGX_Baseboard_0/Processors/" + c.gpu
		if st, _, _ := send(t, a, d, "POST", gpu+"/Actions/Processor.Reset", `{"ResetType":"ForceRestart"}`); st != 204 {
			t.Errorf("%s: Processor.Reset on %s: %d, want 204", d.ProfileName, gpu, st)
		}
	}
}

// TestALargeUploadIsAnsweredOnceItIsAllSent uploads a firmware image larger than what is used of a
// body, from a client that sends all of a request before it reads the answer, as most do. A BMC that
// answered early would close the connection on it.
func TestALargeUploadIsAnsweredOnceItIsAllSent(t *testing.T) {
	tw, a := up(t)
	d := dev(tw, "site-1/hall-a/a01/compute-tray-07")
	addr, _, _ := a.BMC(d.Path)
	c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // test
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	answers := bufio.NewReader(c)
	const image = 100 << 20
	for _, chunked := range []bool{false, true} { // both on the one connection, which stays open
		since := tw.Engine.Seq()
		pr, pw := io.Pipe()
		go func() {
			mw := multipart.NewWriter(pw)
			_ = mw.SetBoundary("B")
			w, _ := mw.CreateFormFile("UpdateFile", "image.fwpkg")
			_, _ = io.CopyN(w, zeros{}, image)
			_ = mw.Close()
			_ = pw.Close()
		}()
		r, _ := http.NewRequest(http.MethodPost, "https://"+addr+"/redfish/v1/UpdateService/upload", pr)
		r.Header.Set("Content-Type", "multipart/form-data; boundary=B")
		r.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
		if !chunked {
			var empty bytes.Buffer
			mw := multipart.NewWriter(&empty)
			_ = mw.SetBoundary("B")
			_, _ = mw.CreateFormFile("UpdateFile", "image.fwpkg")
			_ = mw.Close()
			r.ContentLength = int64(empty.Len()) + image
		}
		if err := r.Write(c); err != nil {
			t.Fatalf("chunked %v: the upload was cut off: %v", chunked, err)
		}
		resp, err := http.ReadResponse(answers, r)
		if err != nil {
			t.Fatalf("chunked %v: %v", chunked, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != http.StatusAccepted || resp.Close {
			t.Fatalf("chunked %v: %s, closing the connection %v", chunked, resp.Status, resp.Close)
		}
		evs := tw.Engine.Events(since, func(e schema.Event) bool {
			return e.Path == d.Path && e.Request != nil && e.Request.Canonical == "firmware.update.multipart" && e.Request.Status == http.StatusAccepted
		})
		if len(evs) != 1 {
			t.Fatalf("chunked %v: %d updates logged, want 1", chunked, len(evs))
		}
	}
}

// zeros reads as zero bytes without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Every dialect's account PATCH changes the password, a BMC with no system (a PDU, a Delta shelf)
// included, and no password a stack PATCHed anywhere is among the BMC's saved settings or served
// back.
func TestPasswordPatchOnEveryDialect(t *testing.T) {
	const secret, oem = "r0tated-Pw", "0em-user-Pw"
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, name := range []string{"lab-model", "oracle-libredfish"} {
		est, _, err := compile.LoadEstate("../../../examples/estates/" + name + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		est.Spec.Adapters.Redfish.Auth = "" // the oracle's BMCs let everyone in
		dir := t.TempDir()
		tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: dir, Adapters: []string{"redfish"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tw.Down)
		a := tw.Adapter("redfish").(*rfa.Adapter)
		cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		for _, d := range tw.Engine.M.Devices {
			if !d.HasBMC() || d.Dialect == "" || seen[d.Dialect] {
				continue
			}
			seen[d.Dialect] = true
			t.Run(d.Dialect, func(t *testing.T) {
				addr, _, _ := a.BMC(d.Path)
				do := func(method, path, pass, body string) (int, string) {
					t.Helper()
					req, _ := http.NewRequest(method, "https://"+addr+path, strings.NewReader(body))
					req.SetBasicAuth(d.Identity.BMCUser, pass)
					resp, err := cl.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					b, _ := io.ReadAll(resp.Body)
					return resp.StatusCode, string(b)
				}
				id, mgr := "", ""
				tw.Engine.Read(func(m *model.Model) {
					for _, acct := range d.State.Accounts {
						if acct.User == d.Identity.BMCUser {
							id = acct.ID
						}
					}
				})
				account, factory := "/redfish/v1/AccountService/Accounts/"+id, d.Identity.BMCPassword
				if st, _ := do("PATCH", account, factory, `{"Password":"`+secret+`"}`); st != http.StatusNoContent {
					t.Fatalf("PATCH %s: %d", account, st)
				}
				if st, _ := do("GET", account, factory, ""); st != http.StatusUnauthorized {
					t.Errorf("GET with the old password: %d, want 401", st)
				}
				if st, doc := do("GET", account, secret, ""); st != http.StatusOK || strings.Contains(doc, secret) {
					t.Errorf("GET with the new password: %d; the password is in the answer: %v", st, strings.Contains(doc, secret))
				}
				if dl, _ := reg.Dialect(d.Dialect); dl != nil {
					mgr = dl.Spec.Manager
				}
				pass := secret
				if _, ok := tw.Engine.Authenticate(d, d.Identity.BMCUser, secret); !ok {
					pass = factory
				}
				// an OEM manager's way to set a user's password, as iDRAC's attributes
				if st, _ := do("PATCH", mgr, pass, `{"Attributes":{"Users.3.Password":"`+oem+`","Users.3.Enable":"Enabled"}}`); st != http.StatusNoContent {
					t.Errorf("PATCH %s: %d", mgr, st)
				}
				if st, doc := do("GET", mgr, pass, ""); st != http.StatusOK || strings.Contains(doc, oem) {
					t.Errorf("GET %s: %d; the password is in the answer: %v", mgr, st, strings.Contains(doc, oem))
				}
				tw.Engine.Read(func(*model.Model) {
					if b, _ := json.Marshal(d.State.Patches); strings.Contains(string(b), secret) || strings.Contains(string(b), oem) {
						t.Error("a password is among the BMC's patches")
					}
					if attrs, _ := d.State.Patches[mgr]["Attributes"].(map[string]any); attrs["Users.3.Enable"] != "Enabled" {
						t.Errorf("the setting beside the password was not kept: %v", attrs)
					}
				})
			})
		}
	}
	if len(seen) < 10 || !seen["liteon/power-shelf"] || !seen["delta/power-shelf"] || !seen["generic/dmtf-pdu"] {
		t.Errorf("dialects tried: %v", seen)
	}
}
