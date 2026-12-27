package compile

import (
	"fmt"
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/identity"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/pack"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// firstMAC is what a port's MAC would be if no other port had it.
func firstMAC(id *identity.Deriver, p *model.Port, index int) string {
	return id.MAC(p.Device.Path, p.Device.Identity.ProfileMajor, p.Name, identitySpec(p.Device).MacOUI, index)
}

// checkIdentities compiles an estate and requires that no MAC or serial repeats, that one of the
// ports that derive a MAC keeps it (so every MAC that never repeated is as derived), and that a
// device's identity says what its ports do. It returns how many ports had to change.
func checkIdentities(t *testing.T, reg *pack.Registry, est *schema.Estate) (*model.Model, int) {
	t.Helper()
	res, err := Compile(est, reg, Options{AllowTCG: true})
	if err != nil {
		t.Fatal(err)
	}
	m, id := res.Model, identity.New(est.Spec.Seed)
	macs, kept, derived, serials := map[string]string{}, map[string]bool{}, map[string]bool{}, map[string]string{}
	changed := 0
	for _, d := range m.Devices {
		if other := serials[d.Identity.Serial]; other != "" {
			t.Errorf("seed %d: %s and %s have serial %s", est.Spec.Seed, other, d.Path, d.Identity.Serial)
		}
		serials[d.Identity.Serial] = d.Path
		if bp := bmcPort(d); d.HasBMC() && d.Identity.BMCMAC != bp.MAC {
			t.Errorf("%s: BMC MAC %s, its port's %s", d.Path, d.Identity.BMCMAC, bp.MAC)
		}
		for _, p := range d.Ports {
			if p.MAC == "" {
				continue
			}
			if other := macs[p.MAC]; other != "" {
				t.Errorf("seed %d: %s and %s have MAC %s", est.Spec.Seed, other, p.Ref, p.MAC)
			}
			macs[p.MAC] = p.Ref
			if d.Identity.MACs[p.Name] != p.MAC {
				t.Errorf("%s: identity has MAC %s, the port %s", p.Ref, d.Identity.MACs[p.Name], p.MAC)
			}
			first := firstMAC(id, p, 0)
			derived[first] = true
			if p.MAC == first {
				kept[first] = true
			} else {
				changed++
			}
		}
	}
	for mac := range derived {
		if !kept[mac] {
			t.Errorf("seed %d: no port kept its derived MAC %s", est.Spec.Seed, mac)
		}
	}
	return m, changed
}

// Two ports of these seeds derive one MAC: the later in the estate's order gets its next one, and
// no other port changes (seed 13163 has a second pair).
func TestNoTwoPortsHaveOneMAC(t *testing.T) {
	reg, err := Registry()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		seed        int64
		kept, moved string
		changed     int
	}{
		{14, "a01/mgmt-switch-2:up2", "c01/mgmt-switch:eth7", 1},
		{13163, "a01/switch-tray-04:bmc0", "a02/compute-tray-17/bf3-0:bmc0", 2},
		{18267, "b02/pdu-a:mgmt0", "c01/pdu-b:mgmt0", 1},
		{22626, "a01/compute-tray-10:bmc0", "a01/compute-tray-16:bmc0", 1},
	} {
		est, _, err := LoadEstate("../../examples/estates/lab-model.yaml")
		if err != nil {
			t.Fatal(err)
		}
		est.Spec.Seed = c.seed
		m, changed := checkIdentities(t, reg, est)
		id := identity.New(c.seed)
		kept, moved := m.Ports["site-1/hall-a/"+c.kept], m.Ports["site-1/hall-a/"+c.moved]
		if first := firstMAC(id, kept, 0); first != firstMAC(id, moved, 0) || kept.MAC != first {
			t.Errorf("seed %d: %s has %s, not the MAC %s it shares with %s", c.seed, c.kept, kept.MAC, first, c.moved)
		}
		if want := firstMAC(id, moved, 1); moved.MAC != want || changed != c.changed {
			t.Errorf("seed %d: %s has %s, want %s; %d MACs changed, want %d", c.seed, c.moved, moved.MAC, want, changed, c.changed)
		}
	}
}

// An estate of many racks repeats MACs and, with a vendor's short serials, serials. Racks added
// after the others change no identity of the racks that were there.
func TestIdentitiesStayWhenAnEstateGrows(t *testing.T) {
	reg, err := Registry()
	if err != nil {
		t.Fatal(err)
	}
	hall := func(seed int64, racks int) *schema.Estate {
		var rows strings.Builder
		for i := 0; i < racks; i++ {
			if i%16 == 0 {
				fmt.Fprintf(&rows, "            - name: w%d\n              positions: 16\n              racks:\n", i/16)
			}
			fmt.Fprintf(&rows, "                - { name: r%d, position: %d, format: generic/cpu-rack, params: { server: oem-dell/r760, servers: 20 } }\n", i, i%16+1)
		}
		var est schema.Estate
		if err := schema.Decode([]byte(fmt.Sprintf(growingEstate, seed, rows.String())), &est); err != nil {
			t.Fatal(err)
		}
		return &est
	}
	crossed := 0 // MACs that a device of an added rack shares with one that was there
	for seed := int64(1); seed <= 4; seed++ {
		before, _ := checkIdentities(t, reg, hall(seed, 40))
		after, _ := checkIdentities(t, reg, hall(seed, 60))
		id := identity.New(seed)
		was := map[string]bool{}
		for ref, p := range before.Ports {
			if p.MAC == "" {
				continue
			}
			was[p.MAC] = true
			if q := after.Ports[ref]; q == nil || q.MAC != p.MAC {
				t.Errorf("seed %d: %s had MAC %s, now %+v", seed, ref, p.MAC, q)
			}
		}
		for path, d := range before.DeviceBy {
			if now := after.DeviceBy[path].Identity.Serial; now != d.Identity.Serial {
				t.Errorf("seed %d: %s had serial %s, now %s", seed, path, d.Identity.Serial, now)
			}
		}
		for ref, p := range after.Ports {
			if before.Ports[ref] == nil && p.MAC != "" && was[firstMAC(id, p, 0)] {
				crossed++
			}
		}
	}
	if crossed == 0 {
		t.Error("no added port derives the MAC of an earlier one: the test shows nothing")
	}
}

const growingEstate = `apiVersion: dc-twin/v1alpha1
kind: Estate
metadata: { name: growing }
spec:
  seed: %d
  clock: wall
  packs: [generic@0.1.0, nvidia@0.1.0, liteon@0.1.0, oem-dell@0.1.0]
  fidelity: { default: model }
  sites:
    - name: site-1
      halls:
        - name: hall-a
          rows:
%s  networks:
    oob: { role: management, dhcp: twin, cidr: 10.32.0.0/14, fabric: oob }
  fabrics:
    - { name: oob, template: oob-flat, nos: none }
  facility:
    power: { feeds: [{ name: A, capacityW: 90000000 }, { name: B, capacityW: 90000000 }] }
`

// The switches a fabric generates come after every rack's devices in the model. One in a rack that
// was there still keeps its MAC when a device of an added rack derives the same, and so does a
// device of no rack.
func TestAFabricSwitchKeepsItsMAC(t *testing.T) {
	r1, r2 := &model.Rack{Name: "r1"}, &model.Rack{Name: "r2"}
	c := &compiler{id: identity.New(1), m: &model.Model{Racks: []*model.Rack{r1, r2}}}
	add := func(path string, r *model.Rack, mac string) *model.Port {
		d := &model.Device{Path: path, Rack: r, Profile: &schema.DeviceProfile{},
			Identity: model.Identity{Serial: path, MACs: map[string]string{"p": mac}}}
		p := &model.Port{Ref: path + ":p", Name: "p", Device: d, MAC: mac}
		d.Ports = []*model.Port{p}
		c.m.Devices = append(c.m.Devices, d)
		return p
	}
	const a, b = "02:dc:7e:00:00:0a", "02:dc:7e:00:00:0b"
	added1, added2 := add("added-1", r2, a), add("added-2", r2, b)
	leaf, spine := add("leaf", r1, a), add("spine", nil, b)
	c.uniqueIdentities()
	if leaf.MAC != a || spine.MAC != b || added1.MAC == a || added2.MAC == b {
		t.Errorf("leaf %s, spine %s; the added rack's %s and %s", leaf.MAC, spine.MAC, added1.MAC, added2.MAC)
	}
}

// rederive moves a repeat past every value another item derives itself, and gives up on a value
// that is the same at every index (a serial format with no derived characters).
func TestRederive(t *testing.T) {
	type item struct{ v, next string }
	list := func(vs ...string) (out []*item) {
		for _, v := range vs {
			out = append(out, &item{v: v[:1], next: v[1:]})
		}
		return out
	}
	for _, c := range []struct{ in, want []string }{
		{[]string{"a", "abc", "b"}, []string{"a", "c", "b"}},    // b is the third's own
		{[]string{"a", "abc", "abd"}, []string{"a", "b", "d"}},  // b went to the second
		{[]string{"a", "aaaaaa", "b"}, []string{"a", "a", "b"}}, // nothing else to take
		{[]string{"a", "b", "c"}, []string{"a", "b", "c"}},      // none repeats
	} {
		items := list(c.in...)
		rederive(items, func(x *item) string { return x.v }, func(x *item, i int) {
			if i <= len(x.next) {
				x.v = x.next[i-1 : i]
			}
		})
		for i, x := range items {
			if x.v != c.want[i] {
				t.Errorf("%v: item %d is %q, want %q", c.in, i, x.v, c.want[i])
			}
		}
	}
}
