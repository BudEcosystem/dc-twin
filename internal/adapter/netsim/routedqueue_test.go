package netsim

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"
)

// siteFrame is a frame from a host of the site network to a guest, numbered in its payload.
func siteFrame(dst netip.Addr, n int) []byte {
	return UDPFrame{SrcMAC: net.HardwareAddr{2, 9, 9, 9, 9, 9}, DstMAC: net.HardwareAddr{0x02, 0xdc, 0, 0, 0, 1},
		SrcIP: netip.MustParseAddr("10.90.0.5"), DstIP: dst, SrcPort: 7, DstPort: 9,
		Payload: binary.BigEndian.AppendUint32(nil, uint32(n))}.Marshal()
}

// routedPort is a host port on a site network's interface, with its guest's address attached.
func routedPort(t *testing.T, u *Uplink, addr string) (*HostPort, *memCable, netip.Addr) {
	t.Helper()
	cab := newMemCable()
	hp, err := NewHostPort(cab, HostPortConfig{Ref: addr, MAC: guestMAC, Uplink: u})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cab.close(); hp.Close() })
	ip := netip.MustParseAddr(addr)
	u.attach(ip, hp)
	return hp, cab, ip
}

func siteInterface(t *testing.T) *Uplink {
	t.Helper()
	sn, err := ParseSiteNetwork("prefix=10.90.0.0/24 gateway=10.90.0.1 link=127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	u := NewUplink(sn, net.HardwareAddr{0x02, 0xdc, 0, 0, 0, 1}, nil)
	t.Cleanup(func() { u.Close() })
	return u
}

// A guest that stops reading its cable (a paused VM) loses its own packets once its queue is
// full; the site network's other guests get theirs, all and in order.
func TestAStuckGuestDoesNotStopTheSiteNetwork(t *testing.T) {
	u := siteInterface(t)
	stuck, _, stuckIP := routedPort(t, u, "10.40.2.11") // nothing reads its cable
	_, cab, ip := routedPort(t, u, "10.40.2.12")
	const n = routedQueue + 2000
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		for i := 0; i < n; i++ {
			u.frame(siteFrame(stuckIP, i))
			if i < 5000 {
				u.frame(siteFrame(ip, i))
			}
		}
	}()
	late := time.After(20 * time.Second)
	for want := 0; want < 5000; want++ {
		select {
		case b := <-cab.toGuest:
			f, ok := ParseUDPFrame(b)
			if !ok || int(binary.BigEndian.Uint32(f.Payload)) != want {
				t.Fatalf("the other guest got %v (%v) for packet %d", f.Payload, ok, want)
			}
		case <-late:
			t.Fatalf("the other guest waits for packet %d while one guest does not read", want)
		}
	}
	select {
	case <-handled:
	case <-late:
		t.Fatal("the site network's interface waits for the guest that does not read")
	}
	// its cable took 256 and a write waits with one more; the queue holds routedQueue
	if d := stuck.Dropped.Load(); d < n-routedQueue-257 || d > n-routedQueue {
		t.Errorf("the stuck guest's port dropped %d of %d packets", d, n)
	}
}

// A guest that reads again gets what its port held, in order, and then what follows.
func TestAGuestThatReadsAgainCatchesUp(t *testing.T) {
	u := siteInterface(t)
	hp, cab, ip := routedPort(t, u, "10.40.2.11")
	for i := 0; i < 3000; i++ { // more than its cable takes, less than the queue
		u.frame(siteFrame(ip, i))
	}
	go func() {
		for i := 3000; i < 3100; i++ {
			u.frame(siteFrame(ip, i))
		}
	}()
	for want := 0; want < 3100; want++ {
		select {
		case b := <-cab.toGuest:
			f, _ := ParseUDPFrame(b)
			if got := int(binary.BigEndian.Uint32(f.Payload)); got != want {
				t.Fatalf("got packet %d, want %d", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("packet %d did not come", want)
		}
	}
	if d := hp.Dropped.Load(); d != 0 {
		t.Errorf("%d packets dropped that the queue had room for", d)
	}
}

// Closing a port whose guest does not read lets go of its queue and its writer.
func TestClosingAStuckGuestsPortEndsItsWriter(t *testing.T) {
	u := siteInterface(t)
	hp, cab, ip := routedPort(t, u, "10.40.2.11")
	for i := 0; i < 1000; i++ {
		u.frame(siteFrame(ip, i))
	}
	hp.Close()
	cab.close()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		hp.routedOut.mu.Lock()
		writing, left := hp.routedOut.writing, len(hp.routedOut.q)
		hp.routedOut.mu.Unlock()
		if !writing && left == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("the port is closed; its writer runs: %v, %d packets held", writing, left)
		}
	}
}
