//go:build linux

package tap

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/vishvananda/netns"

	"github.com/BudEcosystem/dc-twin/internal/nos"
)

// A Substrate leaves no connection to the engine behind: every apply makes another Substrate, in
// the same process.
func TestCloseEngineConnections(t *testing.T) {
	dir, err := os.MkdirTemp("", "engine") // t.TempDir's path is too long for a socket's
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	conns := func() int { mu.Lock(); defer mu.Unlock(); return len(open) }
	const callers = 4
	together := make(chan struct{}, callers)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete { // held until all callers are here: a connection each
				together <- struct{}{}
				for len(together) < callers {
					time.Sleep(time.Millisecond)
				}
			}
			_, _ = w.Write([]byte("{}"))
		}),
		ConnState: func(c net.Conn, st http.ConnState) {
			mu.Lock()
			defer mu.Unlock()
			switch st {
			case http.StateNew:
				open[c] = true
			case http.StateClosed, http.StateHijacked:
				delete(open, c)
			}
		},
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(dir, "s"))

	d, err := nos.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	s := &Substrate{plan: &Plan{}, ns: netns.None(), siteNS: netns.None(), docker: d}
	for range callers {
		s.switches = append(s.switches, &nosSwitch{c: &nos.Container{ID: "c"}, ns: netns.None()})
	}
	if conns() == 0 {
		t.Fatal("no connection is kept between calls: this test shows nothing")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); conns() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections to the engine still open after Close", conns())
		}
	}
}
