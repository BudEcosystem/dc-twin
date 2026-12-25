package nicoagent

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"

	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
)

// fakeShare is a share of a real switch's port: what the NIC writes, and what the "switch" sends.
type fakeShare struct {
	out    chan []byte
	in     chan []byte
	closed chan struct{}
}

func (f *fakeShare) WriteFrame(b []byte) error { f.out <- append([]byte(nil), b...); return nil }
func (f *fakeShare) ReadFrame(b []byte) (int, error) {
	select {
	case x := <-f.in:
		return copy(b, x), nil
	case <-f.closed:
		return 0, netsim.ErrClosed
	}
}
func (f *fakeShare) Close() error {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
	return nil
}

// On a share of a real NOS's port (D95) the DPU's out-of-band NIC sends its own DHCP onto the
// port with its own MAC, and takes the address and router the relayed server gives it: no twin
// relay or gateway is in the path.
func TestSharedNICLeasesThroughTheSwitch(t *testing.T) {
	mac, _ := net.ParseMAC("5c:25:73:d8:96:40")
	sw, _ := net.ParseMAC("02:dc:00:00:20:00")
	port := &fakeShare{out: make(chan []byte, 64), in: make(chan []byte, 64), closed: make(chan struct{})}
	n, err := newSharedNIC(mac, port)
	if err != nil {
		t.Fatal(err)
	}
	defer n.close()

	// the switch's relay and NICo's server: answer the DISCOVER and the REQUEST
	go func() {
		for b := range port.out {
			u, ok := netsim.ParseUDPFrame(b)
			if !ok || u.DstPort != 67 {
				continue
			}
			if u.SrcMAC.String() != mac.String() {
				t.Errorf("the DHCP frame's source is %s, want the OOB MAC %s", u.SrcMAC, mac)
			}
			req, err := dhcpv4.FromBytes(u.Payload)
			if err != nil {
				continue
			}
			typ := dhcpv4.MessageTypeOffer
			if req.MessageType() == dhcpv4.MessageTypeRequest {
				typ = dhcpv4.MessageTypeAck
			}
			rep, _ := dhcpv4.NewReplyFromRequest(req, dhcpv4.WithMessageType(typ),
				dhcpv4.WithYourIP(net.IPv4(10, 31, 0, 7)), dhcpv4.WithNetmask(net.CIDRMask(24, 32)),
				dhcpv4.WithRouter(net.IPv4(10, 31, 0, 1)), dhcpv4.WithServerIP(net.IPv4(10, 95, 0, 10)),
				dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.IPv4(10, 95, 0, 10))))
			port.in <- netsim.UDPFrame{SrcMAC: sw, DstMAC: netsim.BroadcastMAC, SrcIP: netip.MustParseAddr("10.31.0.1"),
				DstIP: netip.MustParseAddr("255.255.255.255"), SrcPort: 67, DstPort: 68, Payload: rep.ToBytes()}.Marshal()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l, err := n.acquire(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if l.addr != netip.MustParsePrefix("10.31.0.7/24") || l.router != netip.MustParseAddr("10.31.0.1") || l.server != "10.95.0.10" {
		t.Fatalf("lease %v router %v server %s", l.addr, l.router, l.server)
	}
	if n.address() != l.addr {
		t.Fatalf("the stack holds %v, want %v", n.address(), l.addr)
	}
	n.close()
	select {
	case <-port.closed:
	case <-time.After(time.Second):
		t.Fatal("closing the NIC did not end its share of the port")
	}
}
