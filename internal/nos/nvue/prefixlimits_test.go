package nvue

import (
	"strings"
	"testing"
)

// A leaf's session toward a BlueField limits what the DPU may send (NICo's leaf prerequisite):
// `prefix-limits inbound maximum` on a unicast family is FRR's maximum-prefix; EVPN has none.
func TestPrefixLimitsOnABGPNeighbour(t *testing.T) {
	sw := spine()
	tree := Factory(sw)
	for _, l := range append(append([]string{}, spineCommands...),
		"nv set vrf default router bgp neighbor swp5 address-family ipv4-unicast prefix-limits inbound maximum 8",
		"nv set vrf default router bgp neighbor swp5 address-family ipv4-unicast prefix-limits inbound warning-threshold 75",
		"nv set vrf default router bgp neighbor 10.255.0.1 address-family ipv4-unicast prefix-limits inbound maximum 100",
		"nv set vrf default router bgp neighbor 10.255.0.1 address-family ipv4-unicast prefix-limits inbound reestablish-wait 90",
		"nv set vrf default router bgp neighbor swp5 address-family l2vpn-evpn state enabled",
	) {
		stage(t, v5183, tree, l)
	}
	if err := ValidateAt(v5183, nil, tree); err != nil {
		t.Fatalf("the staged tree: %v", err)
	}
	f, err := Render(tree, sw)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  neighbor swp5 maximum-prefix 8 75\n",
		"  neighbor 10.255.0.1 maximum-prefix 100 restart 2\n",
	} {
		if !strings.Contains(f.FRR, want) {
			t.Errorf("frr.conf has no %q:\n%s", want, f.FRR)
		}
	}
	l := "nv set vrf default router bgp neighbor swp5 address-family l2vpn-evpn prefix-limits inbound maximum 8"
	path, v, err := CLIPathAt(v5183, cliWordsOf(t, l), true)
	if err == nil {
		err = ValidateAt(v5183, path, v)
	}
	if err == nil {
		t.Error("EVPN took a prefix limit")
	}
}
