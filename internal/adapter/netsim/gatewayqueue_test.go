package netsim

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// slowCable is a cable whose guest reads nothing while it is held.
type slowCable struct {
	*memCable
	mu   sync.Mutex
	gate chan struct{} // closed while the guest reads
}

func newSlowCable() *slowCable {
	c := &slowCable{memCable: newMemCable(), gate: make(chan struct{})}
	close(c.gate)
	return c
}

func (c *slowCable) hold() { c.mu.Lock(); c.gate = make(chan struct{}); c.mu.Unlock() }
func (c *slowCable) release() {
	c.mu.Lock()
	close(c.gate)
	c.mu.Unlock()
}

func (c *slowCable) WriteFrame(b []byte) error {
	c.mu.Lock()
	g := c.gate
	c.mu.Unlock()
	select {
	case <-g:
	case <-c.done:
	}
	return c.memCable.WriteFrame(b)
}

func slowPort(t *testing.T, routes map[string]string) (*slowCable, *HostPort) {
	t.Helper()
	cab := newSlowCable()
	relay := &fakeRelay{sent: make(chan []byte, 8), replies: make(chan []byte, 8), closed: make(chan struct{})}
	hp, err := NewHostPort(cab, HostPortConfig{Ref: "site-1/a03/host:p0", MAC: guestMAC,
		Plug:   func() (PortRelay, error) { return relay, nil },
		Routes: func() map[string]string { return routes }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hp.Close(); cab.close() })
	return cab, hp
}

// What many downloads have in flight at once waits in the port's queue, and none of it is
// dropped: the guest stops reading, a hundred connections each send their first window (ten
// segments), and the guest reads again.
func TestAPortsQueueHoldsAGuestsParallelDownloads(t *testing.T) {
	const conns, window, segment = 100, 10, 1448
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	send := make(chan struct{})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { <-send; c.Write(make([]byte, window*segment)); c.Close() }()
		}
	}()
	cab, hp := slowPort(t, map[string]string{"10.30.2.40:443": l.Addr().String()})
	g := guestStack(t, cab.memCable)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cs []net.Conn
	for range conns {
		c, err := gonet.DialContextTCP(ctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{10, 30, 2, 40}), Port: 443}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		cs = append(cs, c)
	}
	cab.hold()
	close(send)
	// all but the packet the cable has taken; what is dropped never waits here
	want := conns*window - 1
	for deadline := time.Now().Add(10 * time.Second); hp.link.NumQueued() < want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d packets wait for the guest, want %d: the rest were dropped", hp.link.NumQueued(), want)
		}
	}
	cab.release()
	for _, c := range cs {
		if n, err := io.Copy(io.Discard, c); err != nil || n != window*segment {
			t.Fatalf("a download of %d bytes: %d, %v", window*segment, n, err)
		}
	}
}

// A guest that reads nothing holds up no other port: its own port's stack drops once its queue is
// full and never waits, another port serves its own guest meanwhile, and the stuck port closes at once.
func TestAGuestThatReadsNothingHoldsUpNobody(t *testing.T) {
	addr := helloServer(t)
	stuck, hp := slowPort(t, nil)
	stuck.hold()

	const extra = 1000
	filled := make(chan int, 1)
	go func() {
		took := 0
		for range gatewayQueue + extra {
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(make([]byte, 60))})
			var l stack.PacketBufferList
			l.PushBack(pkt)
			n, _ := hp.link.WritePackets(l)
			took += n
			pkt.DecRef()
		}
		filled <- took
	}()
	select {
	case took := <-filled:
		if took < gatewayQueue || took > gatewayQueue+1 { // one may be on the cable
			t.Fatalf("the queue took %d packets, want %d", took, gatewayQueue)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a sender waits for a guest that reads nothing")
	}

	other, _, _, _ := startPort(t, nil, map[string]string{"10.30.2.40:443": addr})
	g := guestStack(t, other)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := gonet.DialContextTCP(ctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{10, 30, 2, 40}), Port: 443}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("another port, while one is stuck: %v", err)
	}
	defer c.Close()
	if b, err := io.ReadAll(c); err != nil || string(b) != "hello" {
		t.Fatalf("another port, while one is stuck: %q, %v", b, err)
	}

	closed := make(chan error, 1)
	go func() { closed <- hp.Close() }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("a stuck port does not close")
	}
	if n := hp.link.NumQueued(); n != 0 {
		t.Fatalf("a closed port still holds %d packets", n)
	}
}

// helloServer answers each connection with "hello".
func helloServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			fmt.Fprint(c, "hello")
			c.Close()
		}
	}()
	return l.Addr().String()
}
