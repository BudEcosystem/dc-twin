package netsim

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// tunnel opens a CONNECT tunnel through a site gateway and returns the client's end, a reader of
// it and the endpoint's end.
func tunnel(t *testing.T, idle time.Duration) (*net.TCPConn, *bufio.Reader, *net.TCPConn) {
	t.Helper()
	n, err := New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.halfClosedIdle = idle
	if err := n.StartGateway("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	n.Route("10.30.0.13:443", l.Addr().String())
	c, err := net.Dial("tcp", n.Gateway)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "CONNECT 10.30.0.13:443 HTTP/1.1\r\nHost: 10.30.0.13:443\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	up, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { up.Close() })
	deadline := time.Now().Add(10 * time.Second)
	c.SetDeadline(deadline)
	up.SetDeadline(deadline)
	return c.(*net.TCPConn), br, up.(*net.TCPConn)
}

// A client that has finished sending still gets the answer, all of it.
func TestGatewayAnswersAClientThatFinishedSending(t *testing.T) {
	c, br, up := tunnel(t, halfClosedIdle)
	io.WriteString(c, "request")
	c.CloseWrite()
	if b, err := io.ReadAll(up); err != nil || string(b) != "request" {
		t.Fatalf("the endpoint read %q, %v", b, err)
	}
	const size = 4 << 20 // more than the sockets hold, so the answer is still on its way
	go func() { up.Write(make([]byte, size)); up.Close() }()
	if n, err := io.Copy(io.Discard, br); err != nil || n != size {
		t.Fatalf("the client read %d bytes of %d, %v", n, size, err)
	}
}

// And the other way: an endpoint that has finished sending still reads what the client sends.
func TestGatewayRelaysToAnEndpointThatFinishedSending(t *testing.T) {
	c, br, up := tunnel(t, halfClosedIdle)
	io.WriteString(up, "banner")
	up.CloseWrite()
	if b, err := io.ReadAll(br); err != nil || string(b) != "banner" {
		t.Fatalf("the client read %q, %v", b, err)
	}
	io.WriteString(c, "late")
	c.Close()
	if b, err := io.ReadAll(up); err != nil || string(b) != "late" {
		t.Fatalf("the endpoint read %q, %v", b, err)
	}
}

// A side that is reset ends the tunnel at once, though the other side is idle.
func TestGatewayEndsATunnelThatWasReset(t *testing.T) {
	for _, side := range []string{"client", "endpoint"} {
		t.Run(side, func(t *testing.T) {
			c, _, up := tunnel(t, halfClosedIdle)
			reset, idle := c, up
			if side == "endpoint" {
				reset, idle = up, c
			}
			reset.SetLinger(0)
			reset.Close()
			if _, err := idle.Read(make([]byte, 1)); err == nil {
				t.Fatal("the idle side read data")
			} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("the tunnel is still open")
			}
			// not only half closed: a write is refused once the gateway's end is gone
			for i := 0; ; i++ {
				if _, err := idle.Write([]byte("x")); err != nil {
					if ne, ok := err.(net.Error); ok && ne.Timeout() {
						t.Fatal("the gateway still holds the idle side's connection")
					}
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// A tunnel one side of which has ended is closed both ways once the other side has sent nothing
// for the limit, whichever side that is: an endpoint that ignores its client's end of stream does
// not hold it.
func TestGatewayClosesAHalfClosedTunnelThatCarriesNothing(t *testing.T) {
	const idle = 200 * time.Millisecond
	for _, side := range []string{"client", "endpoint"} {
		t.Run(side, func(t *testing.T) {
			c, _, up := tunnel(t, idle)
			ended, silent := c, up
			if side == "endpoint" {
				ended, silent = up, c
			}
			start := time.Now()
			ended.CloseWrite()
			// the side that ended is told: its connection is closed, though the other never spoke
			if _, err := ended.Read(make([]byte, 1)); err == nil {
				t.Fatal("read data nobody sent")
			} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("the tunnel is still open")
			}
			if d := time.Since(start); d < idle {
				t.Fatalf("closed after %s, before the limit", d)
			}
			// and so is the silent one's: a write is refused
			for {
				if _, err := silent.Write([]byte("x")); err != nil {
					if ne, ok := err.(net.Error); ok && ne.Timeout() {
						t.Fatal("the gateway still holds the silent side's connection")
					}
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

// The limit is on silence, not on the answer's length: one that keeps coming is relayed whole.
// And a tunnel neither side of which has ended may stay silent.
func TestGatewayKeepsAHalfClosedTunnelThatStillAnswers(t *testing.T) {
	const idle = 400 * time.Millisecond
	c, br, up := tunnel(t, idle)
	time.Sleep(3 * idle)
	c.CloseWrite()
	const parts = 30 // three times the limit
	go func() {
		for range parts {
			time.Sleep(idle / 10)
			io.WriteString(up, "part")
		}
		up.Close()
	}()
	if n, err := io.Copy(io.Discard, br); err != nil || n != 4*parts {
		t.Fatalf("the client read %d bytes of %d, %v", n, 4*parts, err)
	}
}
