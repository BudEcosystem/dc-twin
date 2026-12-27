package dhcp

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/insomniacslk/dhcp/dhcpv4"
)

// fakePort is a BMC's NIC whose switch port refuses frames while it is admin down, and whose
// server answers at once: what the client must never do is go round as fast as either does.
type fakePort struct {
	netsim.L2Port // the methods the client does not call
	frames        chan []byte
	closed        chan struct{}

	mu     sync.Mutex
	down   bool
	answer func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4
	writes int // refused ones included
	sent   map[dhcpv4.MessageType]int
}

func (p *fakePort) WriteFrame(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes++
	if p.down {
		return errors.New("input/output error")
	}
	f, _ := netsim.ParseUDPFrame(b)
	m, err := dhcpv4.FromBytes(f.Payload)
	if err != nil {
		return err
	}
	p.sent[m.MessageType()]++
	if r := p.answer(m); r != nil {
		select {
		case p.frames <- netsim.UDPFrame{SrcMAC: f.SrcMAC, DstMAC: netsim.BroadcastMAC, SrcIP: netip.MustParseAddr("192.0.2.1"),
			DstIP: netip.MustParseAddr("255.255.255.255"), SrcPort: 67, DstPort: 68, Payload: r.ToBytes()}.Marshal():
		default:
		}
	}
	return nil
}

func (p *fakePort) ReadFrame(b []byte) (int, error) {
	select {
	case f := <-p.frames:
		return copy(b, f), nil
	case <-p.closed:
		return 0, netsim.ErrClosed
	}
}

func (p *fakePort) SetAddress(netip.Prefix, netip.Addr) error { return nil }

func (p *fakePort) set(down bool, answer func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down, p.answer = down, answer
}

func (p *fakePort) counts() (writes, discovers, requests int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes, p.sent[dhcpv4.MessageTypeDiscover], p.sent[dhcpv4.MessageTypeRequest]
}

func replyTo(m *dhcpv4.DHCPv4, t dhcpv4.MessageType, mods ...dhcpv4.Modifier) *dhcpv4.DHCPv4 {
	r, _ := dhcpv4.NewReplyFromRequest(m, append([]dhcpv4.Modifier{dhcpv4.WithMessageType(t),
		dhcpv4.WithYourIP(net.IPv4(192, 0, 2, 10)), dhcpv4.WithServerIP(net.IPv4(192, 0, 2, 1)),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.IPv4(192, 0, 2, 1)))}, mods...)...)
	return r
}

// serve answers DISCOVER with an OFFER and REQUEST with an ACK whose lease and T1 are given.
func serve(lease, t1 time.Duration) func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
	return func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
		if m.MessageType() == dhcpv4.MessageTypeDiscover {
			return replyTo(m, dhcpv4.MessageTypeOffer)
		}
		return replyTo(m, dhcpv4.MessageTypeAck, dhcpv4.WithLeaseTime(uint32(lease/time.Second)),
			dhcpv4.WithOption(dhcpv4.OptRenewTimeValue(t1)))
	}
}

// onFakePort is a lab BMC's endpoint on a fake port, every other client held in its start window.
func onFakePort(t *testing.T, retransmit time.Duration) (*endpoint, *fakePort) {
	t.Helper()
	_, a := up(t, loadLab(t), func(a *Adapter) { a.stagger, a.retransmit = 1000*time.Hour, retransmit })
	ep := a.endpoints["site-1/hall-a/b01/server-01"]
	ep.halt()
	p := &fakePort{frames: make(chan []byte, 64), closed: make(chan struct{}), sent: map[dhcpv4.MessageType]int{},
		answer: serve(time.Hour, 30*time.Minute)}
	ep.l2 = p
	go ep.readL2()
	t.Cleanup(func() { close(p.closed) })
	return ep, p
}

// A switch port that is admin down refuses every frame at once. The client asks about once a
// second, whatever it was sending, and leases promptly when the port comes up.
func TestRefusedFramesArePaced(t *testing.T) {
	ep, p := onFakePort(t, 4*time.Second)
	p.set(true, p.answer)
	ep.a.startEndpoint(ep, 0)
	time.Sleep(3 * time.Second)
	if n, _, _ := p.counts(); n < 2 || n > 4 {
		t.Errorf("%d frames written in 3 s to a port that refuses them, want about one a second", n)
	}
	p.set(false, p.answer)
	waitFor(t, 3*time.Second, "a lease once the port is up", func() bool { return ep.acks.Load() > 0 })

	// a rebooted BMC asks for its address (INIT-REBOOT) with the port down again
	p.set(true, p.answer)
	before, _, _ := p.counts()
	ep.a.startEndpoint(ep, 0)
	time.Sleep(3 * time.Second)
	if n, _, _ := p.counts(); n-before < 2 || n-before > 4 {
		t.Errorf("%d frames written in 3 s by a rebooted client", n-before)
	}
	p.set(false, p.answer)
	waitFor(t, 3*time.Second, "a lease after the reboot", func() bool { return ep.acks.Load() > 1 })
}

// A renewal the port refuses is asked again until T2 and then the lease's end: the client keeps
// its lease over a short outage and does not start over.
func TestRefusedRenewalKeepsTheLease(t *testing.T) {
	ep, p := onFakePort(t, 4*time.Second)
	p.set(false, serve(20*time.Second, time.Second))
	ep.a.startEndpoint(ep, 0)
	waitFor(t, 3*time.Second, "a lease", func() bool { return ep.acks.Load() > 0 })
	p.set(true, p.answer)
	before, _, _ := p.counts()
	time.Sleep(3 * time.Second)
	if n, _, _ := p.counts(); n-before < 1 || n-before > 4 {
		t.Errorf("%d frames written in 3 s by a renewing client", n-before)
	}
	acks := ep.acks.Load()
	p.set(false, p.answer)
	waitFor(t, 3*time.Second, "a renewal once the port is up", func() bool { return ep.acks.Load() > acks })
	if _, d, _ := p.counts(); d != 1 {
		t.Errorf("%d DISCOVERs, want the first one only", d)
	}
}

// A server that answers at once with a NAK, or with a lease of no length, is asked at a bounded
// rate, and leases the client when it comes to its senses.
func TestInstantAnswersArePaced(t *testing.T) {
	nak := func(on dhcpv4.MessageType) func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
		return func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
			if m.MessageType() == on {
				return replyTo(m, dhcpv4.MessageTypeNak)
			}
			return replyTo(m, dhcpv4.MessageTypeOffer)
		}
	}
	for name, c := range map[string]struct {
		answer func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4
		max    int
	}{
		"NAK to every REQUEST":  {nak(dhcpv4.MessageTypeRequest), 10}, // DISCOVER and REQUEST: at once, at once again, then each second
		"NAK to every DISCOVER": {nak(dhcpv4.MessageTypeDiscover), 4},
		"T1 of 0":               {serve(time.Hour, 0), 6},
		"a lease of 0":          {serve(0, 0), 20}, // each second: renew, rebind, start over
	} {
		t.Run(name, func(t *testing.T) {
			ep, p := onFakePort(t, time.Second)
			p.set(false, c.answer)
			ep.a.startEndpoint(ep, 0)
			time.Sleep(3 * time.Second)
			if n, _, _ := p.counts(); n < 2 || n > c.max {
				t.Errorf("%d messages in 3 s, want 2 to %d", n, c.max)
			}
			acks := ep.acks.Load()
			p.set(false, serve(time.Hour, 30*time.Minute))
			waitFor(t, 4*time.Second, "a lease from a server that works", func() bool { return ep.acks.Load() > acks })
		})
	}
}

// The first NAK of a REQUEST goes back to INIT at once (RFC 2131 §3.1).
func TestFirstNAKStartsOverAtOnce(t *testing.T) {
	ep, p := onFakePort(t, time.Hour)
	ok, naks := serve(time.Hour, 30*time.Minute), 0
	p.set(false, func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
		if m.MessageType() == dhcpv4.MessageTypeRequest && naks == 0 {
			naks++
			return replyTo(m, dhcpv4.MessageTypeNak)
		}
		return ok(m)
	})
	ep.a.startEndpoint(ep, 0)
	waitFor(t, 5*time.Second, "a lease after one NAK", func() bool { return ep.acks.Load() > 0 })
}

// Each wait ends with its context: a halted client stops at once and sends nothing more.
func TestWaitsEndWithTheClient(t *testing.T) {
	for name, set := range map[string]func(p *fakePort){
		"refused frames": func(p *fakePort) { p.set(true, p.answer) },
		"NAKs": func(p *fakePort) {
			p.set(false, func(m *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 { return replyTo(m, dhcpv4.MessageTypeNak) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			ep, p := onFakePort(t, time.Hour)
			set(p)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { ep.run(ctx, 0); close(done) }()
			waitFor(t, 5*time.Second, "a first message", func() bool { n, _, _ := p.counts(); return n > 0 })
			time.Sleep(50 * time.Millisecond) // into the wait
			cancel()
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("the client still waits after its context ended")
			}
			n, _, _ := p.counts()
			time.Sleep(100 * time.Millisecond)
			if m, _, _ := p.counts(); m != n {
				t.Errorf("%d messages after the client ended", m-n)
			}
		})
	}
}

// A BMC that a fault holds unavailable while its renewal falls due leases again once the fault
// is cleared, though its controller never lost power (no OnBMCUp comes): it asks for its address
// while the lease still runs, and starts over once it has ended. While down it says nothing.
func TestClientResumesAfterAnUnavailableBMC(t *testing.T) {
	src := schema.EventSource{Class: "scenario", Principal: "test"}
	for name, c := range map[string]struct {
		lease     time.Duration
		discovers int // in all, the first lease's included
	}{
		"within the lease":  {time.Hour, 1},
		"the lease expired": {3 * time.Second, 2},
	} {
		t.Run(name, func(t *testing.T) {
			ep, p := onFakePort(t, time.Second)
			p.set(false, serve(c.lease, time.Second))
			ep.a.startEndpoint(ep, 0)
			waitFor(t, 5*time.Second, "a lease", func() bool { return ep.acks.Load() > 0 })
			if _, err := ep.a.rt.Engine.Inject(ep.device, "generic/bmc/unreachable", nil, "hang", src); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond) // an exchange under way ends
			acks := ep.acks.Load()
			before, _, _ := p.counts()
			time.Sleep(4 * time.Second) // past T1, and past the end of the short lease
			if n, _, _ := p.counts(); n != before {
				t.Errorf("%d messages from an unavailable BMC", n-before)
			}
			if _, err := ep.a.rt.Engine.Clear("hang", "", src); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 5*time.Second, "an ACK once the BMC is back", func() bool { return ep.acks.Load() > acks })
			if _, d, _ := p.counts(); d != c.discovers {
				t.Errorf("%d DISCOVERs, want %d", d, c.discovers)
			}
			acks = ep.acks.Load()
			waitFor(t, 5*time.Second, "the renewal after it", func() bool { return ep.acks.Load() > acks })
		})
	}
}
