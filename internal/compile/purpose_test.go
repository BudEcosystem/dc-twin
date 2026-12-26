package compile

import (
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// compileNetworks compiles the Supermicro DPU estate with its oob network changed and, when
// bmc is set, a second management network on the same fabric.
func compileNetworks(t *testing.T, oobPurpose string, bmc *schema.Network) (*Result, error) {
	t.Helper()
	reg, err := Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := LoadEstate("../../examples/estates/supermicro-nico-dpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	oob := est.Spec.Networks["oob"]
	oob.Purpose = oobPurpose
	est.Spec.Networks["oob"] = oob
	if bmc != nil {
		est.Spec.Networks["bmc"] = *bmc
	}
	return Compile(est, reg, Options{HostArch: "x86_64"})
}

// D94: a bmc and a switch-management network split a rack's management ports: every BMC (the
// server's and its BlueField's) is on bmc, every switch's management port on switch-management.
func TestManagementNetworksSplitByPurpose(t *testing.T) {
	res, err := compileNetworks(t, "switch-management", &schema.Network{Role: "management", DHCP: "stack", CIDR: "10.31.0.0/16", Fabric: "oob", Server: "127.0.0.1:26768", Purpose: "bmc"})
	if err != nil {
		t.Fatal(err)
	}
	m := res.Model
	if m.Networks["bmc"].Purpose != "bmc" || m.Networks["oob"].Purpose != "switch-management" {
		t.Fatalf("purposes: %q, %q", m.Networks["bmc"].Purpose, m.Networks["oob"].Purpose)
	}
	var bmcs, switches int
	for _, d := range m.Devices {
		for _, p := range d.Ports {
			if p.Role != "management" || p.Network == "" {
				continue
			}
			want := "bmc"
			if d.BaseClass == "switch" {
				want = "oob"
				switches++
			} else {
				bmcs++
			}
			if p.Network != want {
				t.Errorf("%s %s: network %s, want %s", d.Path, p.Name, p.Network, want)
			}
		}
	}
	if bmcs == 0 || switches == 0 {
		t.Errorf("%d BMC ports, %d switch management ports", bmcs, switches)
	}
}

// D94: a purpose is bmc or switch-management, on a management network; two networks of one
// purpose, or one taking every management port beside one with a purpose, are refused.
func TestManagementPurposeRefused(t *testing.T) {
	for _, c := range []struct {
		name, oob string
		bmc       *schema.Network
		want      string
	}{
		{"unknown purpose", "tenant", nil, "bmc or switch-management"},
		{"not management", "", &schema.Network{Role: "storage", DHCP: "none", CIDR: "10.61.0.0/16", Fabric: "frontend", Purpose: "bmc"}, "is for a management network"},
		{"one without a purpose", "", &schema.Network{Role: "management", DHCP: "stack", CIDR: "10.31.0.0/16", Fabric: "oob", Server: "127.0.0.1:1", Purpose: "bmc"}, "takes all its management ports"},
		{"two of one purpose", "bmc", &schema.Network{Role: "management", DHCP: "stack", CIDR: "10.31.0.0/16", Fabric: "oob", Server: "127.0.0.1:1", Purpose: "bmc"}, "maps to two networks"},
	} {
		_, err := compileNetworks(t, c.oob, c.bmc)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}
