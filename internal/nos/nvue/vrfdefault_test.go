package nvue

import (
	"os/exec"
	"strings"
	"testing"
)

// Every VRF the switch renders ends in an unreachable default, as Cumulus's ifupdown2 installs
// one (D102), and eth0's DHCP default is moved into VRF mgmt; the post-up lines are valid shell.
func TestVRFsEndInAnUnreachableDefault(t *testing.T) {
	sw := spine()
	tree := Factory(sw)
	for _, l := range append(append([]string{}, spineCommands...),
		"nv set vrf blue evpn state enabled",
		"nv set vrf blue evpn vni 4001",
		"nv set nve vxlan source address 10.255.255.1",
	) {
		stage(t, v5183, tree, l)
	}
	f, err := Render(tree, sw)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"iface mgmt\n    address 127.0.0.1/8\n    vrf-table auto\n    post-up ip route replace unreachable default metric 4278198272 vrf mgmt\n    post-up ip -6 route replace unreachable default metric 4278198272 vrf mgmt\n",
		"    post-up ip route replace unreachable default metric 4278198272 vrf blue\n",
		"ip route replace default via $r dev eth0 vrf mgmt && ip route del default via $r dev eth0 table main",
	} {
		if !strings.Contains(f.Interfaces, want) {
			t.Errorf("interfaces has no %q:\n%s", want, f.Interfaces)
		}
	}
	for _, l := range strings.Split(f.Interfaces, "\n") {
		if c, ok := strings.CutPrefix(strings.TrimSpace(l), "post-up "); ok {
			if out, err := exec.Command("sh", "-n", "-c", c).CombinedOutput(); err != nil {
				t.Errorf("post-up %q: %v %s", c, err, out)
			}
		}
	}
}
