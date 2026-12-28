//go:build linux

package tap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vishvananda/netns"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/nos"
)

// sideBySide does what calling in turn does: every call when none fails, and when one does the
// error it would have stopped at, whichever call ended first; it never runs more than width.
func TestSideBySide(t *testing.T) {
	for _, width := range []int{1, 3, 8, 50} {
		for _, fails := range [][]int{nil, {0}, {4}, {4, 5, 6}, {19}, {2, 19}} {
			var mu sync.Mutex
			running, most := 0, 0
			var begun []int
			err := sideBySide(20, width, func(i int) error {
				mu.Lock()
				begun = append(begun, i)
				running++
				most = max(most, running)
				mu.Unlock()
				time.Sleep(time.Duration(20-i) * 100 * time.Microsecond) // a later call ends first
				mu.Lock()
				defer mu.Unlock()
				running--
				if slices.Contains(fails, i) {
					return fmt.Errorf("call %d", i)
				}
				return nil
			})
			if running != 0 {
				t.Errorf("width %d, failing %v: returned with %d calls running", width, fails, running)
			}
			if most > width {
				t.Errorf("width %d: %d calls at once", width, most)
			}
			slices.Sort(begun)
			for i, b := range begun {
				if i != b {
					t.Fatalf("width %d, failing %v: begun %v", width, fails, begun)
				}
			}
			if len(fails) == 0 {
				if err != nil || len(begun) != 20 {
					t.Errorf("width %d: %d calls, %v", width, len(begun), err)
				}
				continue
			}
			if want := fmt.Sprintf("call %d", fails[0]); err == nil || err.Error() != want {
				t.Errorf("width %d, failing %v: %v, want %s", width, fails, err, want)
			}
		}
	}
}

// No call is begun once one has failed: the others begun are only waited for.
func TestSideBySideStops(t *testing.T) {
	var begun, ended atomic.Int32
	all := make(chan struct{})
	err := sideBySide(20, 3, func(i int) error {
		if begun.Add(1) == 3 {
			close(all)
		}
		<-all
		defer ended.Add(1)
		if i == 1 {
			return errors.New("call 1")
		}
		time.Sleep(50 * time.Millisecond)
		return nil
	})
	if err == nil || err.Error() != "call 1" || begun.Load() != 3 || ended.Load() != 3 {
		t.Errorf("%d calls begun, %d ended (%v), want the 3 that were side by side", begun.Load(), ended.Load(), err)
	}
}

// The switches are created side by side and end up as creating them in turn left them.
func TestStartSwitches(t *testing.T) {
	needsRoot(t)
	e := fakeEngine(t)
	s := switchesSubstrate(t, t.Context())
	if err := s.startSwitches(); err != nil {
		t.Fatal(err)
	}
	if len(s.switches) != len(s.plan.Switches) || len(s.plan.Switches) < 5 {
		t.Fatalf("%d switches of %d", len(s.switches), len(s.plan.Switches))
	}
	for i, sw := range s.switches {
		sp := s.plan.Switches[i]
		if sw.plan != sp || s.byPath[sp.Device.Path] != sw || sw.c.Name != sp.Container || sw.c.ID != "id-"+sp.Container || !sw.ns.IsOpen() || sw.h == nil {
			t.Errorf("switch %d is %s (%+v), want %s", i, sw.plan.Device.Path, sw.c, sp.Device.Path)
		}
	}
	if e.most > switchesAtOnce() || (switchesAtOnce() > 1 && e.most < 2) {
		t.Errorf("%d creates at once, want 2 to %d", e.most, switchesAtOnce())
	}
	if n := len(e.calls("POST /containers/create")); n != len(s.plan.Switches) {
		t.Errorf("%d creates for %d switches", n, len(s.plan.Switches))
	}
	s.Close()
	if left := e.left(); len(left) != 0 {
		t.Errorf("left after Close: %v", left)
	}
}

// One switch the engine will not create: the others begun are finished and removed, and the error
// is the one creating them in turn gives.
func TestStartSwitchesFails(t *testing.T) {
	needsRoot(t)
	e := fakeEngine(t)
	s := switchesSubstrate(t, t.Context())
	bad, later := s.plan.Switches[1].Container, s.plan.Switches[2].Container
	e.refuse = map[string]string{bad: "no space left", later: "a later one"}
	err := s.startSwitches()
	if want := fmt.Sprintf("create %s from %s: docker: 500 no space left", bad, s.plan.Switches[1].Image); err == nil || err.Error() != want {
		t.Errorf("%v, want %s", err, want)
	}
	if len(s.switches) == 0 || s.switches[0].plan != s.plan.Switches[0] {
		t.Errorf("the switch before it is not kept for Close: %v", s.switches)
	}
	s.Close()
	if left := e.left(); len(left) != 0 {
		t.Errorf("left after Close: %v", left)
	}
}

// The context ends while containers are being created: none is left.
func TestStartSwitchesCancelled(t *testing.T) {
	needsRoot(t)
	e := fakeEngine(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := switchesSubstrate(t, ctx)
	e.started = func(int) { cancel() }
	if err := s.startSwitches(); !errors.Is(err, context.Canceled) {
		t.Errorf("%v, want it cancelled", err)
	}
	s.Close()
	if left := e.left(); len(left) != 0 {
		t.Errorf("left after Close: %v", left)
	}
}

func needsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (CAP_SYS_ADMIN) to open netlink in a switch's namespace")
	}
}

// switchesSubstrate is a substrate up to the start of its switches: a factory estate's.
func switchesSubstrate(t *testing.T, ctx context.Context) *Substrate {
	est := loadDay0Estate(t, nos.NVUEFRR, "preinstalled")
	m := compileModel(t, est)
	p, err := BuildPlan(m, est, nil, compile.HostArch())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(m, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &Substrate{plan: p, eng: eng, log: slog.New(slog.DiscardHandler), stateDir: t.TempDir(), ns: netns.None(), siteNS: netns.None(), byPath: map[string]*nosSwitch{}}
	s.ctx, s.cancel = context.WithCancel(ctx)
	return s
}

// engineStub is a Docker Engine whose every container is the test's own process.
type engineStub struct {
	refuse  map[string]string // creates it refuses, by container name
	started func(n int)       // called as the nth container starts

	mu          sync.Mutex
	log         []string
	has         map[string]bool // containers there are, by id
	busy, most  int
	startsBegun int
}

func (e *engineStub) calls(prefix string) (out []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.log {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (e *engineStub) left() (out []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id := range e.has {
		out = append(out, id)
	}
	return out
}

func (e *engineStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	e.mu.Lock()
	e.log = append(e.log, r.Method+" "+r.URL.Path)
	e.mu.Unlock()
	switch {
	case r.URL.Path == "/containers/create":
		name := r.URL.Query().Get("name")
		e.mu.Lock()
		e.busy++
		e.most = max(e.most, e.busy)
		e.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.busy--
		if m := e.refuse[name]; m != "" {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": m})
			return
		}
		e.has["id-"+name] = true // whether or not its caller is still there, as an engine does
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "id-" + name})
	case parts[0] == "containers" && r.Method == http.MethodDelete:
		id := "id-" + strings.TrimPrefix(parts[1], "id-")
		e.mu.Lock()
		defer e.mu.Unlock()
		if !e.has[id] {
			w.WriteHeader(http.StatusNotFound)
		}
		delete(e.has, id)
	case parts[0] == "containers" && parts[2] == "start":
		e.mu.Lock()
		e.startsBegun++
		n := e.startsBegun
		e.mu.Unlock()
		if e.started != nil {
			e.started(n)
		}
		w.WriteHeader(http.StatusNoContent)
	case parts[0] == "containers" && parts[2] == "json":
		_, _ = fmt.Fprintf(w, `{"State":{"Pid":%d,"Running":true}}`, os.Getpid())
	default:
		_, _ = w.Write([]byte("{}"))
	}
}

func fakeEngine(t *testing.T) *engineStub {
	dir, err := os.MkdirTemp("", "engine") // t.TempDir's path is too long for a socket's
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	e := &engineStub{has: map[string]bool{}}
	srv := &http.Server{Handler: e}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(dir, "s"))
	return e
}
