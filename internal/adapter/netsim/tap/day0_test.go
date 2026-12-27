package tap

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/day0"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/nos"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

func loadDay0Estate(t *testing.T, fabricNOS, install string) *schema.Estate {
	t.Helper()
	b, err := os.ReadFile("../../../../test/linuxnet/testdata/tap-day0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	images := "[]"
	if install == "onie" {
		images = `[{ match: { name: "onie-installer.*" }, nos: ` + fabricNOS + ` }]`
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "dctwin-day0"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.NewReplacer("ESTATE_NAME", "linuxnet-day0", "STACKS", "[]", "CUMULUS_VERSION", "", "PLAN_MODE", "given", "FABRIC_NOS", fabricNOS, "INSTALL_MODE", install, "ZTP_MODE", "enabled", "BOOT_TIME", "60s",
		"DAY0_BINARIES", bin, "ONIE_IMAGES", images, "KEA_CONTAINER", "dctwin-kea-test", "PROBE_NETNS", "dctwin-probe-test").Replace(string(b)))
	var est schema.Estate
	if err := schema.Decode(b, &est); err != nil {
		t.Fatal(err)
	}
	return &est
}

// A factory fabric (D72): its switches are marked factory with their identity, each one's
// management port is cabled onto the OOB network (D73) as an access port of its rack segment's
// VLAN on the real OOB switch, the design (D77) keeps what the twin would have configured, and the
// twin-configured OOB is not factory.
func TestPlanFactory(t *testing.T) {
	for _, n := range []string{nos.NVUEFRR, nos.SonicVS} {
		t.Run(n, func(t *testing.T) {
			est := loadDay0Estate(t, n, "onie")
			m := compileModel(t, est)
			p, err := BuildPlan(m, est, nil, "x86_64")
			if err != nil {
				t.Fatal(err)
			}
			factory, twin := 0, 0
			for _, sp := range p.Switches {
				f := sp.Config.Factory
				if f == nil {
					twin++
					if sp.NOS.Name != nos.NVUEFRR {
						t.Errorf("%s: an OOB switch runs %s", sp.Device.Path, sp.NOS.Name)
					}
					continue
				}
				factory++
				if sp.NOS.Name != n {
					t.Errorf("%s: runs %s, its fabric's NOS is %s", sp.Device.Path, sp.NOS.Name, n)
				}
				if !sp.Config.Mgmt || f.Install != "onie" || !f.ZTP || f.Identity.Serial == "" || f.Identity.MgmtMAC == "" || len(f.Images) != 1 {
					t.Errorf("%s: factory %+v, mgmt %v", sp.Device.Path, f, sp.Config.Mgmt)
				}
				if f.BootTime.Seconds() != 3 { // 60s × timeScale 0.05
					t.Errorf("%s: boot time %s", sp.Device.Path, f.BootTime)
				}
				if cmd := strings.Join(ztpDaemon(sp), " "); !strings.HasSuffix(cmd, " --nos "+sp.NOS.ZTPFlavour()+" --interval 500ms") { // 10s × 0.05
					t.Errorf("%s: its ZTP is run as %s", sp.Device.Path, cmd)
				}
				if len(sp.Binds) != 0 {
					t.Errorf("%s: binds %v (the substrate adds the day-0 ones at up)", sp.Device.Path, sp.Binds)
				}
				if _, err := sp.NOS.StartScript(sp.Config); err != nil {
					t.Errorf("%s: %v", sp.Device.Path, err)
				} else if s, _ := sp.NOS.StartScript(sp.Config); !strings.Contains(s, "onie-discover install") {
					t.Errorf("%s: its start script runs no ONIE discovery", sp.Device.Path)
				}
			}
			if factory != 4 || twin == 0 {
				t.Fatalf("%d factory switches (want 2 leaves, 2 spines), %d twin-configured", factory, twin)
			}
			if len(p.Mgmt) != factory {
				t.Fatalf("%d management ports planned for %d factory switches", len(p.Mgmt), factory)
			}
			for _, mp := range p.Mgmt {
				if mp.OOB == nil || mp.PeerIf == "" || mp.Bridge != nil {
					t.Errorf("%s: not on the real OOB switch: %+v", mp.Ref, mp)
					continue
				}
				found := false
				for _, v := range mp.OOB.Config.Vlans {
					for _, port := range v.Ports {
						found = found || port == mp.Peer.Name
					}
				}
				if !found {
					t.Errorf("%s: %s's port %s is in no VLAN", mp.Ref, mp.OOB.Config.Hostname, mp.Peer.Name)
				}
			}
			d := p.Day0Design(m)
			if d.Plan != "given" {
				t.Errorf("plan %q", d.Plan)
			}
			var leaves, spines int
			for _, s := range d.Switches {
				if !s.Factory {
					continue
				}
				switch s.Role {
				case "leaf":
					leaves++
				case "spine":
					spines++
				}
				if s.Loopback == "" || s.ASN == 0 || len(s.Interfaces) == 0 || s.Platform == "" {
					t.Errorf("%s: design %+v", s.Hostname, s)
				}
				for _, it := range s.Interfaces {
					if it.Kind == "fabric" && (it.PeerAddr == "" || !strings.Contains(it.Peer, ":")) {
						t.Errorf("%s %s: %+v", s.Hostname, it.Name, it)
					}
				}
			}
			if leaves != 2 || spines != 2 {
				t.Errorf("%d leaves and %d spines in the design", leaves, spines)
			}
			if len(d.Mgmt) == 0 || len(d.Cables) == 0 {
				t.Errorf("design: %d management networks, %d cables", len(d.Mgmt), len(d.Cables))
			}
			// the inputs a site's tooling reads, and the reference tooling's generator over them
			dir := t.TempDir()
			if err := day0.WriteInputs(filepath.Join(dir, "day0"), d); err != nil {
				t.Fatal(err)
			}
			if py, err := exec.LookPath("python3"); err == nil {
				out, err := exec.Command(py, "../../../../stacks/reference-day0/render.py", filepath.Join(dir, "day0"), filepath.Join(dir, "out"),
					"--server", "10.90.1.10:8080", "--password", "x").CombinedOutput()
				if err != nil {
					t.Fatalf("render.py: %v\n%s", err, out)
				}
				var kea map[string]any
				b, _ := os.ReadFile(filepath.Join(dir, "out", "kea-dhcp4.json"))
				if err := json.Unmarshal(b, &kea); err != nil {
					t.Fatalf("kea-dhcp4.json: %v", err)
				}
				files, _ := filepath.Glob(filepath.Join(dir, "out", "www", "ztp", "*"))
				if len(files) != factory {
					t.Errorf("render.py wrote %d ZTP files for %d factory switches: %s", len(files), factory, out)
				}
				if n == nos.NVUEFRR && len(files) > 0 {
					b, _ := os.ReadFile(files[0])
					if !strings.Contains(string(b), "CUMULUS-AUTOPROVISIONING") || !strings.Contains(string(b), "nv set router bgp autonomous-system") {
						t.Errorf("a ZTP script:\n%s", b)
					}
				}
			}
		})
	}
}

// A cable swap (generic/cabling) injected as the day-0 e2e injects it, by the design's port refs,
// is applied: each leaf's uplink reaches the other's spine port as built.
func TestCableSwapAsBuilt(t *testing.T) {
	est := loadDay0Estate(t, nos.NVUEFRR, "preinstalled")
	m := compileModel(t, est)
	p, err := BuildPlan(m, est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	d := p.Day0Design(m)
	var a, b string
	for _, c := range d.Cables {
		if strings.HasSuffix(c.ADevice, "spine-1") || strings.HasSuffix(c.BDevice, "spine-1") {
			leaf := c.ADevice + ":" + c.APort
			if strings.HasSuffix(c.ADevice, "spine-1") {
				leaf = c.BDevice + ":" + c.BPort
			}
			switch {
			case strings.Contains(leaf, "leaf-r01"):
				a = leaf
			case strings.Contains(leaf, "leaf-r02"):
				b = leaf
			}
		}
	}
	ref := func(hostPort string) string {
		host, port, _ := strings.Cut(hostPort, ":")
		for _, s := range d.Switches {
			if s.Hostname == host {
				return s.Path + ":" + port
			}
		}
		return hostPort
	}
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(m, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	portOf := func(r string) *model.Port {
		dev, port, _ := strings.Cut(r, ":")
		if d := m.DeviceBy[dev]; d != nil {
			return d.PortBy[port]
		}
		return nil
	}
	pa, pb := portOf(ref(a)), portOf(ref(b))
	if pa == nil || pb == nil {
		t.Fatalf("ports %s %s not found", ref(a), ref(b))
	}
	before := eng.AsBuiltPeer(pa)
	views, err := eng.Inject(ref(a), "generic/cabling/cable-swap", map[string]any{"with": ref(b)}, "swap", schema.EventSource{Class: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	after := eng.AsBuiltPeer(pa)
	t.Logf("%s reached %s, now %s; fault %+v", pa.Ref, before.Ref, after.Ref, views)
	if after == before || after != pb.Link.Peer(pb) {
		t.Fatalf("the swap is not applied: %s reaches %s", pa.Ref, after.Ref)
	}
}

// spec.adapters.network.nos.day0Binaries is where the Docker host keeps the day-0 programs;
// unset, the DCTWIN_DAY0_BINARIES environment variable, which a twin in a pod beside its Docker
// host is given; the estate's wins over the environment's, and either must be absolute.
func TestPlanDay0BinariesFromEnvironment(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/dsx-day0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	plan := func(line string) (*Plan, error) {
		var est schema.Estate
		if err := schema.Decode([]byte(strings.ReplaceAll(string(b), "day0Binaries: ./bin", line)), &est); err != nil {
			t.Fatal(err)
		}
		return BuildPlan(compileModel(t, &est), &est, nil, "x86_64")
	}
	t.Setenv("DCTWIN_DAY0_BINARIES", "/opt/dctwin-day0")
	if p, err := plan(""); err != nil || p.Day0Binaries != "/opt/dctwin-day0" {
		t.Fatalf("from the environment: %q, %v", p.Day0Binaries, err)
	}
	if p, err := plan("day0Binaries: /srv/day0"); err != nil || p.Day0Binaries != "/srv/day0" {
		t.Fatalf("the estate's over the environment's: %q, %v", p.Day0Binaries, err)
	}
	t.Setenv("DCTWIN_DAY0_BINARIES", "day0")
	// named as the variable it came from, not as the estate's field
	if _, err := plan(""); err == nil || !strings.Contains(err.Error(), `DCTWIN_DAY0_BINARIES "day0": an absolute path`) {
		t.Fatalf("a relative path: %v", err)
	}
}

// dsx-day0 on GB300 NVL72 racks: both management switches of each rack leave the factory, their
// management ports on the aggregation switch, and the site's servers attach at ports nothing else
// is cabled to.
func TestPlanDSXDay0GB300(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/dsx-day0-gb300.yaml")
	if err != nil {
		t.Fatal(err)
	}
	est := &schema.Estate{}
	if err := schema.Decode(b, est); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DCTWIN_DAY0_BINARIES", "/opt/dctwin-day0")
	p, err := BuildPlan(compileModel(t, est), est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	var factory []string
	for _, sp := range p.Switches {
		if sp.Config.Factory != nil {
			factory = append(factory, sp.Device.Path)
		}
	}
	sort.Strings(factory)
	if want := "site-1/hall-a/r01/mgmt-switch-1 site-1/hall-a/r01/mgmt-switch-2 site-1/hall-a/r02/mgmt-switch-1 site-1/hall-a/r02/mgmt-switch-2"; strings.Join(factory, " ") != want {
		t.Errorf("factory: %v", factory)
	}
	if len(p.Mgmt) != 4 || len(p.Attach) != 3 {
		t.Errorf("%d management ports, %d attached", len(p.Mgmt), len(p.Attach))
	}
}

// A DSX day 0 (18 — Z7d): the factory OOB leaves' management ports lease through the aggregation
// switch the twin configures, and NVCM's blueprint has each leaf's BMC segment as VLAN 201 in
// VRF OOB, the aggregation switch as the device NVCM does not provision, and an EVPN peering
// between their loopbacks.
func TestPlanDSXDay0(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/dsx-day0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "dctwin-day0"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.ReplaceAll(string(b), "day0Binaries: ./bin", "day0Binaries: "+bin))
	var est schema.Estate
	if err := schema.Decode(b, &est); err != nil {
		t.Fatal(err)
	}
	m := compileModel(t, &est)
	p, err := BuildPlan(m, &est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	var factory []string
	for _, sp := range p.Switches {
		if sp.Config.Factory != nil {
			factory = append(factory, sp.Device.Path)
			if !sp.Config.Mgmt {
				t.Errorf("%s: its management port is not planned", sp.Device.Path)
			}
		}
	}
	sort.Strings(factory)
	if strings.Join(factory, " ") != "site-1/hall-a/r01/mgmt-switch site-1/hall-a/r02/mgmt-switch" {
		t.Errorf("factory: %v", factory)
	}
	for _, mp := range p.Mgmt {
		if mp.OOB == nil || mp.OOB.Device.Name != "oob-agg-1" {
			t.Errorf("%s's management port is not on the aggregation switch", mp.Ref)
		}
	}
	// the aggregation switch, cabled to factory leaves, runs LLDP; a twin switch no factory
	// switch's front panel reaches does not
	for _, sp := range p.Switches {
		if want := sp.Device.Name == "oob-agg-1"; sp.Config.Factory == nil && sp.Config.LLDP != want {
			t.Errorf("%s: LLDP %v", sp.Device.Path, sp.Config.LLDP)
		}
	}
	dir := t.TempDir()
	if out := os.Getenv("DCTWIN_DESIGN_OUT"); out != "" {
		dir = out // to look at, or to load into NVCM by hand
	}
	if err := day0.WriteInputs(dir, p.Day0Design(m)); err != nil {
		t.Fatal(err)
	}
	bp := filepath.Join(dir, "nvcm", "context", day0.NVCMBlueprint)
	for _, f := range []string{"devices/r01-mgmt-switch.json", "devices/r02-mgmt-switch.json", "devices/n01-oob-agg-1.json", "helpers.json"} {
		if _, err := os.Stat(filepath.Join(bp, f)); err != nil {
			t.Errorf("blueprint: %v", err)
		}
	}
	leaf, _ := os.ReadFile(filepath.Join(bp, "devices/r01-mgmt-switch.json"))
	for _, want := range []string{`"name": "vlan201"`, `"rd": "*:2000"`, `"name": "lo-oob"`, `"l3_vlan_id": 4002`, `"vid": 201`} {
		if !strings.Contains(string(leaf), want) {
			t.Errorf("r01-mgmt-switch lacks %s", want)
		}
	}
	peer, _ := os.ReadFile(filepath.Join(bp, "bgp_routing_instances.yaml"))
	if !strings.Contains(string(peer), "source_interface: lo") {
		t.Errorf("no EVPN peering:\n%s", peer)
	}
	if t.Failed() {
		t.Logf("leaf:\n%s", leaf)
	}
}

// Every BlueField has a hostname of its own: a sub-device is named after its parent
// ("<rack>-<server>-bf3-0"), so a rack of servers with BlueFields writes one cabling.csv row
// name per BlueField, and a switch keeps "<rack>-<name>".
func TestDay0DesignNamesEachBlueField(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/supermicro-nico-dpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.NewReplacer("servers: 1", "servers: 3", "HBN_BINARIES", "/opt/hbn", "SVC_NS", "dctwin-svc-test").Replace(string(b)))
	var est schema.Estate
	if err := schema.Decode(b, &est); err != nil {
		t.Fatal(err)
	}
	m := compileModelFor(t, &est, "x86_64")
	p, err := BuildPlan(m, &est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	d := p.Day0Design(m)
	bf := map[string]bool{}
	for _, c := range d.Cables {
		for _, n := range []string{c.ADevice, c.BDevice} {
			if strings.Contains(n, "bf3") {
				bf[n] = true
			}
		}
	}
	var got []string
	for n := range bf {
		got = append(got, n)
	}
	sort.Strings(got)
	if want := "b01-server-01-bf3-0 b01-server-02-bf3-0 b01-server-03-bf3-0"; strings.Join(got, " ") != want {
		t.Errorf("BlueFields in the cabling: %v, want %s", got, want)
	}
	hosts := map[string]bool{}
	for _, s := range d.Switches {
		hosts[s.Hostname] = true
	}
	if !hosts["a10-spine-1"] || !hosts["b01-leaf-b01-1"] {
		t.Errorf("switch hostnames changed: %v", hosts)
	}
	for _, sp := range p.Switches {
		if sp.NOS.Name == nos.HBN && sp.Config.Hostname != "b01-server-01-bf3-0" {
			t.Errorf("HBN of %s is named %s", sp.Device.Path, sp.Config.Hostname)
		}
	}
	// cabling.csv and the NetBox export name the same BlueFields
	dir := t.TempDir()
	if err := day0.WriteInputs(dir, d); err != nil {
		t.Fatal(err)
	}
	// (the NetBox export describes a switch port by its peer where the peer is a NOS: here the
	// one BlueField whose HBN is emulated, under the vm server)
	for f, names := range map[string][]string{"cabling.csv": got, "netbox/interfaces.csv": {"b01-server-01-bf3-0"}} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			if !strings.Contains(string(data), n) {
				t.Errorf("%s does not name %s:\n%s", f, n, data)
			}
		}
		if strings.Contains(string(data), "b01-bf3-0") {
			t.Errorf("%s names a BlueField by its rack alone:\n%s", f, data)
		}
	}
}

// D86: with HBN, a leaf's unnumbered session to a BlueField names its peer by the BlueField's
// physical port (p0, p1), as cabling.csv does, not by HBN's interface (p0_if): every peer the
// design gives a switch interface is one end of one of its cables.
func TestDay0DesignNamesBlueFieldPeersByPhysicalPort(t *testing.T) {
	est := loadEstate(t, "tap-dpu.yaml")
	m := compileModelFor(t, est, "x86_64")
	p, err := BuildPlan(m, est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	d := p.Day0Design(m)
	ends := map[string]bool{}
	for _, c := range d.Cables {
		for _, e := range [][3]string{{c.ADevice, c.APort, c.AIf}, {c.BDevice, c.BPort, c.BIf}} {
			ends[e[0]+":"+e[1]] = true
			if e[2] != "" {
				ends[e[0]+":"+e[2]] = true
			}
		}
	}
	var dpuPeers int
	for _, s := range d.Switches {
		for _, it := range s.Interfaces {
			if it.Peer == "" {
				continue
			}
			if strings.HasSuffix(it.Peer, "_if") {
				t.Errorf("%s %s: peer %s is HBN's interface name", s.Hostname, it.Name, it.Peer)
			}
			if !ends[it.Peer] {
				t.Errorf("%s %s: peer %s is no cable end in cabling.csv", s.Hostname, it.Name, it.Peer)
			}
			if strings.Contains(it.Peer, "bf3") {
				dpuPeers++
			}
		}
	}
	if dpuPeers == 0 {
		t.Fatal("the design names no BlueField peer")
	}
}

// D94: two management networks split a rack's management ports by purpose. The switches'
// management ports stay on switch-management; every BMC goes to the bmc network, a VLAN of its
// own on the rack's management switch (2000 + the segment's index), relayed to its own server.
// The design names each VLAN's purpose, so a site's day 0 relays each to its own DHCP.
func TestDay0DesignSplitsBMCsFromSwitchManagement(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/dsx-day0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "dctwin-day0"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.ReplaceAll(string(b), "day0Binaries: ./bin", "day0Binaries: "+bin))
	var est schema.Estate
	if err := schema.Decode(b, &est); err != nil {
		t.Fatal(err)
	}
	oob := est.Spec.Networks["oob"]
	oob.Purpose, oob.Server = "switch-management", "10.95.0.11:67"
	est.Spec.Networks["oob"] = oob
	bmc := oob
	bmc.Purpose, bmc.CIDR, bmc.Server = "bmc", "10.31.0.0/16", "10.95.0.10:67"
	est.Spec.Networks["bmc"] = bmc
	m := compileModel(t, &est)
	for _, n := range []string{"oob", "bmc"} {
		for _, p := range m.Networks[n].Ports {
			if sw := p.Device.BaseClass == "switch"; sw != (n == "oob") {
				t.Errorf("%s %s is on network %s", p.Device.Path, p.Name, n)
			}
		}
	}
	if len(m.Networks["bmc"].Ports) == 0 {
		t.Fatal("no port is on the bmc network")
	}
	p, err := BuildPlan(m, &est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	d := p.Day0Design(m)
	var sawBMC, sawSwitch bool
	for _, s := range d.Switches {
		for _, v := range s.Vlans {
			switch v.Purpose {
			case "bmc":
				sawBMC = true
				if v.ID < 2000 || v.ID >= 3000 || !strings.HasPrefix(v.Gateway, "10.31.") || strings.Join(v.Relay, ",") != "10.95.0.10" {
					t.Errorf("%s: bmc VLAN %+v", s.Hostname, v)
				}
			case "switch-management":
				sawSwitch = true
				if v.ID < 1000 || v.ID >= 2000 || !strings.HasPrefix(v.Gateway, "10.30.") || strings.Join(v.Relay, ",") != "10.95.0.11" {
					t.Errorf("%s: switch-management VLAN %+v", s.Hostname, v)
				}
			default:
				t.Errorf("%s: VLAN %s has no purpose", s.Hostname, v.Name)
			}
		}
		if s.Hostname == "r01-mgmt-switch" {
			var bmcVlan bool
			for _, v := range s.Vlans {
				bmcVlan = bmcVlan || v.Purpose == "bmc" && len(v.Ports) > 0
			}
			if !bmcVlan {
				t.Errorf("r01-mgmt-switch: no bmc VLAN with ports: %+v", s.Vlans)
			}
		}
	}
	if !sawBMC || !sawSwitch {
		t.Errorf("bmc VLAN %v, switch-management VLAN %v", sawBMC, sawSwitch)
	}
	for _, mn := range d.Mgmt {
		if mn.Purpose != "switch-management" {
			t.Errorf("a switch's management network %+v", mn)
		}
	}
	if t.Failed() {
		for _, s := range d.Switches {
			t.Logf("%s: %+v", s.Hostname, s.Vlans)
		}
	}
}

// Each switch-management gateway is on one real switch (D97). In the NCP site's estate the OOB
// aggregation switch serves every rack management switch's own port, and each rack management
// switch its rack's leaves, spine and core: the rack switches keep their racks' /24s, and the
// aggregation switch serves the rack switches on one VLAN of its own, from the top of the CIDR,
// relayed to the same server. The design names each management network's gateway switch and the
// switches that lease on it.
func TestEachManagementGatewayIsOnOneSwitch(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/dsx-ncp-hgx.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.ReplaceAll(string(b), "HBN_BINARIES", t.TempDir()))
	var est schema.Estate
	if err := schema.Decode(b, &est); err != nil {
		t.Fatal(err)
	}
	m := compileModel(t, &est)
	p, err := BuildPlan(m, &est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	d := p.Day0Design(m)
	held := map[string][]string{}
	var agg []string
	for _, s := range d.Switches {
		for _, v := range s.Vlans {
			held[v.Gateway] = append(held[v.Gateway], s.Hostname+" "+v.Name)
			if s.Hostname == "n01-oob-agg-1" && v.Purpose == "switch-management" {
				agg = append(agg, fmt.Sprintf("%s %s %v %v", v.Name, v.Gateway, v.Ports, v.Relay))
			}
		}
	}
	for gw, on := range held {
		if len(on) > 1 {
			t.Errorf("gateway %s is on %v", gw, on)
		}
	}
	// the shared uplink segment, and rack c01's own: the NVL72 rack has no switch with a management
	// port inside it, so its segment holds only its management switches' eth0s, on this switch
	shared := false
	for _, a := range agg {
		shared = shared || strings.HasPrefix(a, "Vlan1255 10.30.255.1/24 ")
		if !strings.HasSuffix(a, "[10.95.0.11]") {
			t.Errorf("an aggregation switch-management VLAN not relayed to the site's Kea: %s", a)
		}
	}
	if !shared || len(agg) != 2 {
		t.Fatalf("the aggregation switch's switch-management VLANs: %v; want Vlan1255 at 10.30.255.1/24 and rack c01's", agg)
	}
	var mine *day0.MgmtNet
	for i, mn := range d.Mgmt {
		if mn.GatewaySwitch == "n01-oob-agg-1" && mn.Prefix == "10.30.255.0/24" {
			mine = &d.Mgmt[i]
		}
		if mn.GatewaySwitch == "n01-oob-agg-1" && mn.Rack == "site-1/hall-b/c01" && !slices.Contains(mn.Switches, "c01-mgmt-switch-2") {
			t.Errorf("c01's switch-management network: %+v", mn)
		}
		if mn.GatewaySwitch == "a01-mgmt-switch" && (mn.Prefix != "10.30.0.0/24" || !slices.Contains(mn.Switches, "a01-leaf-a01-1")) {
			t.Errorf("a01's management network: %+v", mn)
		}
	}
	if mine == nil || mine.Prefix != "10.30.255.0/24" || mine.Gateway != "10.30.255.1" || !slices.Contains(mine.Switches, "a01-mgmt-switch") || !slices.Contains(mine.Switches, "b01-mgmt-switch") {
		t.Fatalf("the aggregation switch's management network: %+v", mine)
	}
	addrs := day0.NVCMMgmtAddrs(d)
	if a := addrs["a01-mgmt-switch"]; a != "" && !strings.HasPrefix(a, "10.30.255.") {
		t.Errorf("NVCM reserves %s for a01-mgmt-switch, off the segment it leases on", a)
	}
}

// A service port names its host and the prefixes behind it, so the site can route them (D99):
// the spine's port toward dsx-site carries the site cluster's pool, the harness's none.
func TestServicePortsNameWhatIsBehindThem(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/dsx-ncp-hgx.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.ReplaceAll(string(b), "HBN_BINARIES", t.TempDir()))
	var est schema.Estate
	if err := schema.Decode(b, &est); err != nil {
		t.Fatal(err)
	}
	m := compileModel(t, &est)
	p, err := BuildPlan(m, &est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range p.Day0Design(m).Switches {
		for _, f := range s.Interfaces {
			if f.Kind == "service" {
				got[s.Hostname+" "+f.Name] = fmt.Sprintf("%s %s %v", f.Address, f.PeerAddr, f.Routes)
			}
		}
	}
	want := map[string]string{
		"n01-spine-1 swp63":    "10.91.0.1/24 10.91.0.10 [10.95.0.0/24]",
		"n01-spine-1 swp62":    "10.91.1.1/24 10.91.1.10 []",
		"n01-oob-agg-1 swp127": "10.90.1.1/24 10.90.1.10 [10.95.0.0/24]",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %q, want %q (all: %v)", k, got[k], w, got)
		}
	}
}

// A management network wider than the VLAN id space still plans: its uplink segment, at the top of
// the CIDR, takes a free id rather than one past 4094 (D97).
func TestUplinkSegmentOfAWideNetworkHasAVlan(t *testing.T) {
	b, err := os.ReadFile("../../../../examples/estates/dsx-ncp-hgx.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ReplaceAll(string(b), "HBN_BINARIES", t.TempDir())
	s = strings.Replace(s, "cidr: 10.30.0.0/16", "cidr: 172.16.0.0/12", 1)
	var est schema.Estate
	if err := schema.Decode([]byte(s), &est); err != nil {
		t.Fatal(err)
	}
	m := compileModel(t, &est)
	p, err := BuildPlan(m, &est, nil, "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, sw := range p.Day0Design(m).Switches {
		for _, v := range sw.Vlans {
			if v.ID < 2 || v.ID > 4094 {
				t.Errorf("%s: %s has id %d", sw.Hostname, v.Name, v.ID)
			}
			found = found || v.Gateway == "172.31.255.1/24"
		}
	}
	if !found {
		t.Fatal("no uplink segment at the top of 172.16.0.0/12")
	}
}

// ZTP looks every 10 s as a real switch's does, more often only under a time scale below 1.
func TestZTPInterval(t *testing.T) {
	for scale, want := range map[float64]time.Duration{1: 10 * time.Second, 4: 10 * time.Second, 0.5: 5 * time.Second, 0.05: 500 * time.Millisecond, 0.001: 500 * time.Millisecond} {
		if got := ztpInterval(scale); got != want {
			t.Errorf("time scale %g: every %s, want %s", scale, got, want)
		}
	}
}
