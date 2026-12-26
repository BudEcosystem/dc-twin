package nos

import (
	"os/exec"
	"strings"
	"testing"
)

// An NVUE switch's start script installs the dhclient exit hook that moves eth0's lease default
// into the VRF eth0 is in (D102), and the script is valid shell.
func TestNVUEStartScriptMovesTheLeaseDefaultIntoItsVRF(t *testing.T) {
	e, ok := Lookup(NVUEFRR)
	if !ok {
		t.Fatal("no generic/nvue-frr")
	}
	script, err := e.StartScript(mgmtSwitch())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"cat > /etc/dhcp/dhclient-exit-hooks.d/dctwin-vrf <<'DCTWIN_VRF'",
		"ip route replace default via $dctwin_r dev eth0 vrf $dctwin_vrf",
		"ip route del default via $dctwin_r dev eth0 table main",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("start script has no %q", want)
		}
	}
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("start script: %v\n%s", err, out)
	}
}
