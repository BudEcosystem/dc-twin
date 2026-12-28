package inhost

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
	"github.com/BudEcosystem/dc-twin/internal/model"
)

// The agent's reader redials a console socket that drops every connection at a pace.
func TestFollowRedialsAtAPace(t *testing.T) {
	path, n, keep, held := flakySocket(t)
	a := &Adapter{}
	g := &guest{a: a, d: &model.Device{Path: "x"}, sock: path}
	ctx, cancel := context.WithCancel(context.Background())
	a.wg.Add(1)
	go g.follow(ctx)
	defer func() {
		cancel()
		g.mu.Lock()
		if g.conn != nil {
			g.conn.Close()
		}
		g.mu.Unlock()
		a.wg.Wait()
	}()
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
