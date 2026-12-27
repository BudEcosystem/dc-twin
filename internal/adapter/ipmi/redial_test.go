package ipmi

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
)

// The console's reader redials a socket that drops every connection at a pace.
func TestSOLReaderRedialsAtAPace(t *testing.T) {
	_, a := lab(t)
	path, n, keep, held := flakySocket(t)
	prev := ConsoleSocket
	ConsoleSocket = func(_, _ string) string { return path }
	defer func() { ConsoleSocket = prev }()
	var b *bmc
	for _, x := range a.bmcs {
		if x.d.Path == dell {
			b = x
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	st := &solState{cancel: cancel}
	b.mu.Lock()
	b.d.Fidelity, b.sol = "vm", st // its console is a guest's
	b.mu.Unlock()
	done := make(chan struct{})
	go func() { b.solReader(ctx, st, make(chan []byte, 1)); close(done) }()
	defer func() { cancel(); <-done }()
	checkRedials(t, n, keep, held)
}

// flakySocket is a serial console socket that accepts and closes at once until keep is closed, and
// then holds its connections (held); n counts them all. QEMU was not seen to
// close at once: a stopped guest's socket refuses.
func flakySocket(t *testing.T) (path string, n *atomic.Int64, keep chan struct{}, held chan net.Conn) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "console.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	n, keep, held = new(atomic.Int64), make(chan struct{}), make(chan net.Conn, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			select {
			case <-keep:
				held <- c
			default:
				c.Close()
			}
		}
	}()
	return path, n, keep, held
}

// checkRedials holds a reader of the socket to its pace: a few dials while each connection is
// closed at once, one that is kept once the socket keeps them, and no wait after one that lasted.
func checkRedials(t *testing.T, n *atomic.Int64, keep chan struct{}, held chan net.Conn) {
	t.Helper()
	next := func(what string) net.Conn {
		select {
		case c := <-held:
			return c
		case <-time.After(10 * time.Second):
			t.Fatal("no connection " + what)
			return nil
		}
	}
	start := time.Now()
	time.Sleep(500 * time.Millisecond)
	dials, wait, most := n.Load(), time.Duration(0), int64(1)
	for at := time.Duration(0); at <= time.Since(start); at += wait {
		wait = netsim.RedialWait(wait, 0)
		most++
	}
	if dials < 2 || dials > most {
		t.Errorf("dialled %d times, want 2 to %d", dials, most)
	}
	close(keep)
	c := next("once the socket keeps them")
	time.Sleep(1100 * time.Millisecond)
	c.Close()
	dropped := time.Now()
	next("after one that lasted").Close()
	if d := time.Since(dropped); d > time.Second {
		t.Errorf("dialled again %s after a connection that lasted, want at once", d)
	}
}
