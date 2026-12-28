package nos

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// leftoverEngine has a container of the name an earlier start left, and refuses its removal the
// first refusals times (always, when negative) as Podman does while it still makes that container.
// It refuses the first creates in createRefusals the same way, with the answer given.
type leftoverEngine struct {
	mu             sync.Mutex
	refusals       int
	left           bool
	createRefusals int
	createStatus   int
	createMessage  string
	calls          []string
	refused        chan struct{} // told of each refusal
}

const leftoverRefusal = `refusing to remove "dctwin-x" as it exists in libpod as container 5fb5d607: container already exists`

func (e *leftoverEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, r.Method+" "+r.URL.Path)
	answer := func(code int, message string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	}
	switch {
	case r.Method == http.MethodDelete && r.URL.Path == "/containers/dctwin-x":
		switch {
		case !e.left:
			answer(404, "no such container")
		case e.refusals != 0:
			e.refusals--
			select {
			case e.refused <- struct{}{}:
			default:
			}
			answer(500, leftoverRefusal)
		default:
			e.left = false
			w.WriteHeader(204)
		}
	case r.URL.Path == "/containers/create" && e.createRefusals != 0:
		e.createRefusals--
		select {
		case e.refused <- struct{}{}:
		default:
		}
		answer(e.createStatus, e.createMessage)
	case r.URL.Path == "/containers/create":
		if e.left {
			answer(500, "that name is already in use")
			return
		}
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"Id":"c1"}`))
	case r.URL.Path == "/containers/c1/json":
		_, _ = w.Write([]byte(`{"State":{"Pid":42,"Running":true}}`))
	case r.URL.Path == "/containers/c1/wait":
		_, _ = w.Write([]byte(`{"StatusCode":0}`))
	default: // start, and the removal of c1
		w.WriteHeader(204)
	}
}

func (e *leftoverEngine) count(prefix string) (n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (e *leftoverEngine) serve(t *testing.T) *Docker {
	t.Helper()
	e.refused = make(chan struct{}, 1)
	sock := filepath.Join(t.TempDir(), "e.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: e}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return &Docker{Socket: sock, c: &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return net.Dial("unix", sock) }}}}
}

// onLeftover are the calls that take a name an earlier start may have left in use.
var onLeftover = map[string]func(context.Context, *Docker) error{
	"Run": func(ctx context.Context, d *Docker) error {
		_, err := d.Run(ctx, Spec{Name: "dctwin-x", Image: "img"})
		return err
	},
	"CanRun": func(ctx context.Context, d *Docker) error { return d.CanRun(ctx, "dctwin-x", "img", "") },
}

// A leftover the engine refuses to remove once or twice is removed all the same; one it removes at
// once, or that is not there, costs one call and no wait.
func TestLeftoverRemoved(t *testing.T) {
	for call, f := range onLeftover {
		for _, c := range []struct {
			name     string
			left     bool
			refusals int
			removals int
		}{{"none", false, 0, 1}, {"removed at once", true, 0, 1}, {"refused once", true, 1, 2}, {"refused twice", true, 2, 3}} {
			t.Run(call+"/"+c.name, func(t *testing.T) {
				e := &leftoverEngine{left: c.left, refusals: c.refusals}
				if err := f(t.Context(), e.serve(t)); err != nil {
					t.Fatal(err)
				}
				if n := e.count("DELETE /containers/dctwin-x"); n != c.removals {
					t.Errorf("%d removals, want %d", n, c.removals)
				}
				if n := e.count("POST /containers/create"); n != 1 {
					t.Errorf("%d creates, want 1", n)
				}
			})
		}
	}
}

// A leftover the engine never lets go of ends in an error that names it and gives the engine's
// reason, in bounded time and with nothing created.
func TestLeftoverRefused(t *testing.T) {
	defer func(d time.Duration) { leftoverGrace = d }(leftoverGrace)
	leftoverGrace = 500 * time.Millisecond
	for call, f := range onLeftover {
		t.Run(call, func(t *testing.T) {
			e := &leftoverEngine{left: true, refusals: -1}
			began := time.Now()
			err := f(t.Context(), e.serve(t))
			if err == nil || !strings.Contains(err.Error(), "the container dctwin-x an earlier start left") || !strings.Contains(err.Error(), leftoverRefusal) {
				t.Errorf("%v, want the container and the engine's reason", err)
			}
			if took := time.Since(began); took < leftoverGrace || took > leftoverGrace+5*time.Second {
				t.Errorf("gave up after %s, want about %s", took, leftoverGrace)
			}
			if n := e.count("POST /containers/create"); n != 0 {
				t.Errorf("%d creates with the leftover there", n)
			}
		})
	}
}

// A caller that gives up during the wait is answered at once.
func TestLeftoverCancelled(t *testing.T) {
	defer func(d time.Duration) { leftoverGrace = d }(leftoverGrace)
	leftoverGrace = time.Minute
	for call, f := range onLeftover {
		cancelled(t, call+"/removal refused", f, &leftoverEngine{left: true, refusals: -1})
		cancelled(t, call+"/create refused", f, &leftoverEngine{createRefusals: -1, createStatus: 409, createMessage: inUse[0].message})
	}
}

func cancelled(t *testing.T, name string, f func(context.Context, *Docker) error, e *leftoverEngine) {
	t.Run(name, func(t *testing.T) {
		d := e.serve(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan error, 1)
		go func() { ended <- f(ctx, d) }()
		<-e.refused
		cancel()
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "dctwin-x") {
				t.Errorf("%v, want it cancelled, naming the container", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("still trying 10 s after it was cancelled")
		}
	})
}

// inUse are an engine's ways to say that a container has the name, as they were answered.
var inUse = []struct {
	name    string
	status  int
	message string
}{
	{"docker", 409, `Conflict. The container name "/dctwin-x" is already in use by container "5fb5d607". You have to remove (or rename) that container to be able to reuse that name.`},
	{"podman storage", 500, `container create: creating container storage: the container name "dctwin-x" is already in use by 5fb5d607. You have to remove that container to be able to reuse that name: that name is already in use`},
	{"podman external", 500, `container create: creating container storage: the container name "dctwin-x" is already in use by 5fb5d607. You have to remove that container to be able to reuse that name: that name is already in use by an external entity`},
	{"podman libpod", 500, `container create: name "dctwin-x" is in use: container already exists`},
}

// A create refused because an earlier start's container took the name meanwhile is made again,
// after another removal.
func TestNameInUse(t *testing.T) {
	for call, f := range onLeftover {
		for _, u := range inUse {
			t.Run(call+"/"+u.name, func(t *testing.T) {
				e := &leftoverEngine{createRefusals: 1, createStatus: u.status, createMessage: u.message}
				if err := f(t.Context(), e.serve(t)); err != nil {
					t.Fatal(err)
				}
				if r, c := e.count("DELETE /containers/dctwin-x"), e.count("POST /containers/create"); r != 2 || c != 2 {
					t.Errorf("%d removals and %d creates, want 2 and 2", r, c)
				}
			})
		}
	}
}

// Removals and creates refused in turn share one bound, and the error gives the last reason.
func TestNameStaysInUse(t *testing.T) {
	defer func(d time.Duration) { leftoverGrace = d }(leftoverGrace)
	leftoverGrace = 500 * time.Millisecond
	for call, f := range onLeftover {
		t.Run(call, func(t *testing.T) {
			e := &leftoverEngine{left: true, refusals: 2, createRefusals: -1, createStatus: 500, createMessage: inUse[1].message}
			began := time.Now()
			err := f(t.Context(), e.serve(t))
			if err == nil || !strings.Contains(err.Error(), "the container dctwin-x an earlier start left") || !strings.Contains(err.Error(), inUse[1].message) {
				t.Errorf("%v, want the container and the engine's reason", err)
			}
			// one bound: the waits are 0.1, 0.2 and 0.4 s, cut at 0.5 s
			if took := time.Since(began); took < leftoverGrace || took > leftoverGrace+5*time.Second {
				t.Errorf("gave up after %s, want about %s", took, leftoverGrace)
			}
			if n := e.count("DELETE /containers/dctwin-x"); n > 3 {
				t.Errorf("%d removals in one bound, want at most 3", n)
			}
		})
	}
}

// Any other refusal of a create is the error at once.
func TestCreateRefusedOtherwise(t *testing.T) {
	for call, f := range onLeftover {
		for _, c := range []struct {
			status  int
			message string
		}{{500, "no space left on device"}, {500, "listen: address already in use"}, {404, "no such image"}, {400, "that name is already in use"}} {
			t.Run(call+"/"+c.message, func(t *testing.T) {
				e := &leftoverEngine{createRefusals: -1, createStatus: c.status, createMessage: c.message}
				err := f(t.Context(), e.serve(t))
				if err == nil || !strings.Contains(err.Error(), c.message) || strings.Contains(err.Error(), "earlier start") {
					t.Errorf("%v, want the engine's %q alone", err, c.message)
				}
				if r, c := e.count("DELETE /containers/dctwin-x"), e.count("POST /containers/create"); r != 1 || c != 1 {
					t.Errorf("%d removals and %d creates, want one of each", r, c)
				}
			})
		}
	}
}
