//go:build linux

package tap

import (
	"net"
	"testing"
)

// A shared port's NIC sorts what it reads by destination (D95): the BMC's frames to its stack,
// the Arm's to the share, group frames to both, and nothing for a MAC on neither.
func TestSharedPortSortsFramesByDestination(t *testing.T) {
	bmc, _ := net.ParseMAC("5c:25:73:d8:96:41")
	arm, _ := net.ParseMAC("5c:25:73:d8:96:40")
	other, _ := net.ParseMAC("02:00:00:00:00:09")
	frame := func(dst net.HardwareAddr) []byte {
		f := make([]byte, 60)
		copy(f, dst)
		return f
	}
	for _, c := range []struct {
		name         string
		f            []byte
		shared       net.HardwareAddr
		toOwn, toArm bool
	}{
		{"to the BMC", frame(bmc), arm, true, false},
		{"to the Arm", frame(arm), arm, false, true},
		{"broadcast", frame(net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}), arm, true, true},
		{"LLDP multicast", frame(net.HardwareAddr{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e}), arm, true, true},
		{"another MAC", frame(other), arm, false, false},
		{"to the Arm, unshared", frame(arm), nil, false, false},
		{"broadcast, unshared", frame(net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}), nil, true, false},
		{"runt", []byte{1, 2, 3}, arm, false, false},
	} {
		own, sh := deliverTo(c.f, bmc, c.shared)
		if own != c.toOwn || sh != c.toArm {
			t.Errorf("%s: to the BMC %v, to the Arm %v; want %v, %v", c.name, own, sh, c.toOwn, c.toArm)
		}
	}
}
