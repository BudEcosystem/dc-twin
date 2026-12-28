package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stmcginnis/gofish/redfish"
)

// wire is a tray's BMC behind TLS that counts connections and requests, and can close a connection
// on a request instead of answering it, as a BMC that restarts does.
type wire struct {
	*bmc
	mu    sync.Mutex
	conns int            // opened
	open  int            // open now
	seen  map[string]int // requests that arrived, by "METHOD path"
	// closeReused closes a connection on its second request, unanswered.
	closeReused bool
	// closeOn closes the connection on this request ("METHOD path"), unanswered.
	closeOn string
	// fail answers a path with this status.
	fail map[string]int
}

type connKey struct{}

func (w *wire) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	w.mu.Lock()
	w.seen[key]++
	n := r.Context().Value(connKey{}).(*int)
	*n++
	cut := w.closeReused && *n > 1 || w.closeOn == key
	status := w.fail[r.URL.Path]
	w.mu.Unlock()
	if cut {
		panic(http.ErrAbortHandler)
	}
	if status != 0 {
		rw.WriteHeader(status)
		return
	}
	if r.URL.Path == "/redfish/v1/SessionService/Sessions" {
		rw.WriteHeader(http.StatusCreated)
		return
	}
	w.bmc.ServeHTTP(rw, r)
}

// count returns how many requests with the prefix arrived since the last reset, and the
// connections opened, and starts both again.
func (w *wire) count(prefix string) (requests, conns int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k, n := range w.seen {
		if strings.HasPrefix(k, prefix) {
			requests += n
		}
	}
	conns = w.conns
	w.seen, w.conns = map[string]int{}, 0
	return requests, conns
}

func (w *wire) set(f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f()
}

// wired is a stack that has ingested one tray by its own connect.
func wired(t *testing.T, mutant string) (*stack, *Machine, *wire) {
	t.Helper()
	w := &wire{bmc: &bmc{leak: "OK"}, seen: map[string]int{}, fail: map[string]int{}}
	srv := httptest.NewUnstartedServer(w)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		w.set(func() { w.conns++ })
		return context.WithValue(ctx, connKey{}, new(int))
	}
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			w.set(func() { w.open++ })
		case http.StateClosed:
			w.set(func() { w.open-- })
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	s := &stack{machines: map[string]*Machine{}, alerts: map[string]*Alert{}, log: log.New(io.Discard, "", 0), mut: mutants{mutant: true}}
	m := &Machine{Serial: "tray-0", BMCIP: strings.TrimPrefix(srv.URL, "https://"), Type: "gb300-tray", Rack: "a03",
		Power: "On", Leak: "NoLeak", Handling: "None"}
	c, err := s.connect(m)
	if err != nil {
		t.Fatal(err)
	}
	m.client = c
	s.machines[m.Serial] = m
	return s, m, w
}

const testDetectors = "/redfish/v1/Chassis/Chassis_0/ThermalSubsystem/LeakDetection/LeakDetectors"

// A poll of a BMC opens no connection and, after the first, reads the system and the detectors only.
func TestPollsShareAConnectionAndWalkTheChassisOnce(t *testing.T) {
	s, m, w := wired(t, "none")
	s.checkMachine(m)
	if n, conns := w.count("GET /redfish/v1/Chassis"); n != 4 || conns != 1 {
		t.Errorf("connecting and the first poll: %d reads under Chassis on %d connections, want 4 on 1", n, conns)
	}
	for range 5 {
		s.checkMachine(m)
	}
	if n, conns := w.count("GET "); n != 5*3 || conns != 0 {
		t.Errorf("5 polls: %d reads on %d new connections, want 15 (two for the system, one detector) on none", n, conns)
	}
	// the chatty mutant is a defect and still reads everything
	s.readOnly(m)
	if n, _ := w.count("GET /redfish/v1/Chassis"); n != 3 {
		t.Errorf("chatty: %d reads under Chassis, want 3", n)
	}
}

// A BMC that closes a kept connection on the request that uses it loses no read, no reset and no
// session, and gets each reset and session once.
func TestABMCThatClosesKeptConnections(t *testing.T) {
	s, m, w := wired(t, "session-leak")
	s.checkMachine(m)
	w.count("")
	w.set(func() { w.closeReused = true })
	w.bmc.mu.Lock()
	w.bmc.leak = "Critical"
	w.bmc.mu.Unlock()
	m.lastSession = m.lastSession.Add(-10 * time.Second)
	s.checkMachine(m)
	if m.Health == "Unreachable" || m.Leak != "Leaking" || m.Handling != "ShuttingDown" {
		t.Errorf("health %q, leak %q, handling %q", m.Health, m.Leak, m.Handling)
	}
	if got := resetCounts([]*bmc{w.bmc}); got[0] != 1 {
		t.Errorf("%d resets, want 1", got[0])
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := w.seen["POST /redfish/v1/SessionService/Sessions"]; n != 1 {
		t.Errorf("%d session requests, want 1", n)
	}
}

// A reset the BMC takes and does not answer may have happened: it fails and is not sent again.
func TestAnUnansweredResetIsNotSentAgain(t *testing.T) {
	s, m, w := wired(t, "none")
	s.checkMachine(m)
	const reset = "POST /redfish/v1/Systems/System_0/Reset"
	w.set(func() { w.closeOn = reset })
	if err := s.resetSystem(m, redfish.GracefulShutdownResetType); err == nil {
		t.Error("an unanswered reset succeeded")
	}
	if n, _ := w.count(reset); n != 1 {
		t.Errorf("%d resets arrived, want 1", n)
	}
}

// What a poll concludes is what a walk of the chassis would: a detector that changes, one that
// does not answer, and detectors that could not be listed at first.
func TestLeaksAreSeenWithRememberedDetectors(t *testing.T) {
	s, m, w := wired(t, "ignore-leak")
	poll := func(leak string, fail map[string]int, want string) {
		t.Helper()
		w.set(func() { w.fail = fail })
		w.bmc.mu.Lock()
		w.bmc.leak = leak
		w.bmc.mu.Unlock()
		s.checkMachine(m)
		if m.Leak != want {
			t.Errorf("detector %q, failing %v: %s, want %s", leak, fail, m.Leak, want)
		}
	}
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError} {
		m.detectors, m.looked = nil, false
		poll("Critical", map[string]int{testDetectors: status}, "NoLeak") // the list fails: look again
		poll("Critical", nil, "Leaking")
		poll("OK", nil, "NoLeak")
		poll("Critical", map[string]int{testDetectors + "/0": status}, "NoLeak")
		if m.looked {
			t.Error("a detector did not answer and the chassis will not be walked again")
		}
		poll("Critical", nil, "Leaking")
	}
	// a chassis with no detectors is an answer, not a failure
	m.detectors, m.looked = nil, false
	poll("Critical", map[string]int{testDetectors: http.StatusNotFound}, "NoLeak")
	if !m.looked {
		t.Error("a chassis without detectors is walked at every poll")
	}
}

// A BMC that refuses the stack is asked again and again: no attempt may leave a connection open.
func TestAFailedConnectLeavesNoConnection(t *testing.T) {
	s, m, w := wired(t, "none")
	s.checkMachine(m)
	w.set(func() { w.fail = map[string]int{"/redfish/v1/": http.StatusUnauthorized} })
	for range 5 {
		if _, err := s.connect(m); err == nil {
			t.Fatal("connected")
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for { // the server hears of a closed connection a little later
		w.mu.Lock()
		open := w.open
		w.mu.Unlock()
		if open == 1 { // the tray's own
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connections open, want 1", open)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
