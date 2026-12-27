package netsim

import (
	"net"
	"testing"
	"time"
)

// The wait grows while the link drops every connection, and is gone after one that lasted.
func TestRedialWait(t *testing.T) {
	var wait time.Duration
	for i, want := range []time.Duration{50, 100, 200, 400, 800, 1000, 1000} {
		if wait = RedialWait(wait, time.Millisecond); wait != want*time.Millisecond {
			t.Errorf("dropped %d times: wait %s, want %s", i+1, wait, want*time.Millisecond)
		}
	}
	if wait = RedialWait(wait, time.Minute); wait != 0 {
		t.Errorf("after a connection that lasted: wait %s, want none", wait)
	}
	if wait = RedialWait(wait, 0); wait != redialMin {
		t.Errorf("dropped again: wait %s, want %s", wait, redialMin)
	}
}

// A link that accepts and closes at once is dialled a few times, not as fast as it answers, and
// still dialled: it is linked when it keeps a connection.
func TestUplinkRedialsAtAPace(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	keep := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case <-keep:
				defer c.Close()
			default:
				c.Close()
			}
		}
	}()
	sn, err := ParseSiteNetwork("prefix=10.90.0.0/24 gateway=10.90.0.1 link=" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	u := NewUplink(sn, net.HardwareAddr{0x02, 0xdc, 0, 0, 0, 0x01}, nil)
	defer u.Close()
	start := time.Now()
	time.Sleep(500 * time.Millisecond)
	// 50 ms doubling: the n-th redial is at least 50 ms * (2^n - 1) after the first
	most := int64(2)
	for d := redialMin; d <= time.Since(start); d = 2*d + redialMin {
		most++
	}
	if n := u.Connects.Load(); n < 2 || n > most {
		t.Errorf("dialled %d times in %s, want 2 to %d", n, time.Since(start), most)
	}
	close(keep)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		n := u.Connects.Load()
		time.Sleep(100 * time.Millisecond)
		if u.Linked() && u.Connects.Load() == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not linked once the link keeps its connections")
		}
	}
}
