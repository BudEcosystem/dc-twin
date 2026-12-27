package kwok

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	ktesting "k8s.io/client-go/testing"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/engine"
)

// apiStub is an API server that keeps what it is sent and counts requests by kind. It is no
// real API server: no validation, conflicts, priority or fairness.
type apiStub struct {
	mu       sync.Mutex
	objs     map[string]runtime.Object
	counts   map[string]int
	renewals map[string]int // lease updates by path
	// gate, when set, holds node creations past the first `free` until it is closed.
	free int
	gate chan struct{}
	// slow, when set, is how long a lease update takes.
	slow time.Duration
}

func (s *apiStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p, kind := r.URL.Path, "node"
	if strings.Contains(p, "/leases") {
		kind = "lease"
	}
	if r.Method == http.MethodPut && kind == "lease" {
		time.Sleep(s.slow)
	}
	s.mu.Lock()
	what := r.Method + " " + kind
	s.counts[what]++
	if what == "POST node" && s.gate != nil && s.counts[what] > s.free {
		s.mu.Unlock()
		<-s.gate
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case p == "/version":
		s.counts[what]--
		fmt.Fprint(w, `{"major":"1","minor":"34","gitVersion":"v1.34.0"}`)
		return
	case p == "/api/v1/nodes" && r.Method == http.MethodGet:
		s.counts[what]--
		fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","items":[]}`)
		return
	case r.Method == http.MethodPost || r.Method == http.MethodPut:
		o, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPost {
			p += "/" + o.(metav1.Object).GetName()
		} else if kind == "lease" {
			s.renewals[p]++
		}
		if r.Method == http.MethodPost || s.objs[p] != nil {
			s.objs[p] = o
		}
	}
	o := s.objs[strings.TrimSuffix(p, "/status")]
	if o == nil {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		return
	}
	_ = scheme.Codecs.LegacyCodec(corev1.SchemeGroupVersion, coordinationv1.SchemeGroupVersion).Encode(o, w)
}

func (s *apiStub) read(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// startOn starts the adapter for the lab estate's hosts against s.
func startOn(t *testing.T, s *apiStub, renew time.Duration) *Adapter {
	t.Helper()
	s.objs, s.counts, s.renewals = map[string]runtime.Object{}, map[string]int{}, map[string]int{}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	old := SetRenewEvery(renew)
	t.Cleanup(func() { SetRenewEvery(old) })
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: %q}}]
users: [{name: u, user: {}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`, srv.URL)
	a := New()
	if err := a.Start(context.Background(), &adapter.Runtime{Engine: labEngine(t),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Outputs: map[string]string{OutputKubeconfig: kc}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	return a
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for t0 := time.Now(); time.Since(t0) < 20*time.Second; time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLeaseLimitsFollowTheHosts(t *testing.T) {
	for _, c := range []struct {
		hosts          int
		qps            float32
		burst, workers int
	}{{1, 100, 200, 16}, {100, 100, 200, 16}, {200, 100, 200, 16}, {1000, 125, 16, 31}, {4000, 500, 16, 125}} {
		if q, b, w := leaseLimits(c.hosts); q != c.qps || b != c.burst || w != c.workers {
			t.Errorf("%d hosts: %v/s, burst %d, %d workers; want %v, %d, %d", c.hosts, q, b, w, c.qps, c.burst, c.workers)
		}
	}
}

// TestPaceFollowsTheServer: the registration rate rises from the base only while the server
// answers quickly and the rate is in use, and falls when the server pushes back or slows down.
func TestPaceFollowsTheServer(t *testing.T) {
	now := time.Now()
	window := func(p *pace, took time.Duration, refused bool) {
		p.answered(now, took, refused) // opens the first window, or falls inside this one
		p.sent = 1 << 20
		now = now.Add(paceWindow)
		p.answered(now, took, refused)
	}
	want := func(p *pace, when string, qps float32, workers int) {
		t.Helper()
		if p.QPS() != qps || p.workers() != workers {
			t.Errorf("%s: %v/s with %d workers, want %v and %d", when, p.QPS(), p.workers(), qps, workers)
		}
	}
	const quick, far = 5 * time.Millisecond, 200 * time.Millisecond

	small := newPace(100)
	for _, refused := range []bool{false, true} {
		window(small, quick, refused)
		want(small, "100 hosts", 100, 16)
	}

	p := newPace(1000)
	want(p, "at the start", 100, 16)
	for range 4 {
		window(p, quick, false)
	}
	want(p, "after two seconds of quick answers", 1000, 32)
	window(p, quick, true)
	want(p, "refused", 500, 32)
	window(p, quick, false)
	want(p, "quick again", 600, 32)
	window(p, far, false)
	want(p, "answers slowed down", 300, 32)
	for range 8 {
		window(p, far, false)
	}
	want(p, "still slow", 25, 16)

	// A server that is only far away is not a slow one.
	p = newPace(1000)
	for range 4 {
		window(p, far, false)
	}
	want(p, "every answer takes 200 ms", 1000, 32)

	// Renewals alone do not raise the rate, and a quiet spell takes it back to the base.
	q := newPace(1000)
	for range 4 {
		q.answered(now, quick, false)
		now = now.Add(paceWindow)
	}
	want(q, "nothing registered", 100, 16)
	p.lastSend = time.Now().Add(-2 * paceIdle)
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	want(p, "after a quiet spell", 100, 16)
}

// TestRegisteringCosts: a new host is registered with two requests at any limit, and the two
// clients are limited separately.
func TestRegisteringCosts(t *testing.T) {
	s := &apiStub{}
	a := startOn(t, s, time.Hour)
	n := len(a.hosts)
	eventually(t, "every host's lease", func() (ok bool) {
		s.read(func() { ok = s.counts["POST lease"] == n })
		return
	})
	want := map[string]int{"POST node": n, "POST lease": n}
	s.read(func() {
		maps.DeleteFunc(s.counts, func(_ string, n int) bool { return n == 0 })
		if !maps.Equal(s.counts, want) {
			t.Errorf("requests to register %d hosts: %v, want %v", n, s.counts, want)
		}
	})
	node, lease := a.cs.CoreV1().RESTClient().GetRateLimiter(), a.hb.CoordinationV1().RESTClient().GetRateLimiter()
	if node == lease || node.QPS() != baseQPS || lease.QPS() != baseQPS {
		t.Errorf("limiters: nodes %v/s, leases %v/s, shared %v", node.QPS(), lease.QPS(), node == lease)
	}
	// What the watcher does when the engine drops it for falling behind: look at every host
	// again. Hosts that have not changed cost the API server nothing.
	for _, h := range a.hosts {
		h.mu.Lock()
		if err := a.sync(context.Background(), h); err != nil {
			t.Errorf("%s: %v", h.name, err)
		}
		h.mu.Unlock()
	}
	s.read(func() {
		if !maps.Equal(s.counts, want) {
			t.Errorf("requests after looking at every host again: %v, want %v", s.counts, want)
		}
	})
}

// TestRegisteringReadsWhatItDoesNotKnow: a Node this twin just made is not read back, but one that
// an earlier run left is, and so is a lease that is there already. The status is posted only if the API server did not keep the one the Node was made with.
func TestRegisteringReadsWhatItDoesNotKnow(t *testing.T) {
	ctx := context.Background()
	e := labEngine(t)
	srv := device(t, e, "b02/server-02")
	const node, lease = "nodes ", "leases "
	for _, c := range []struct {
		what   string
		remove string // of what an earlier run left
		strips bool   // the API server drops the status a Node is made with
		want   string
	}{
		{"nothing there", node + lease, false, "create nodes, create leases, "},
		{"nothing there, status dropped", node + lease, true, "create nodes, patch nodes, create leases, "},
		{"the Node deleted, its lease left", node, false, "create nodes, create leases, get leases, update leases, "},
		{"both there", "", false, "create nodes, get nodes, get nodes, update nodes, get nodes, patch nodes, get leases, update leases, "},
	} {
		cs := fake.NewSimpleClientset()
		run := func() *host {
			a := New()
			a.rt = &adapter.Runtime{Engine: e, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			a.cs, a.hb = cs, cs
			h := &host{d: srv, name: NodeName(srv), static: static(e, srv),
				condSince: map[corev1.NodeConditionType]metav1.Time{}, condWas: map[corev1.NodeConditionType]corev1.ConditionStatus{}}
			if err := a.sync(ctx, h); err != nil {
				t.Fatalf("%s: %v", c.what, err)
			}
			return h
		}
		h := run()
		if strings.Contains(c.remove, node) {
			_ = cs.CoreV1().Nodes().Delete(ctx, h.name, metav1.DeleteOptions{})
		}
		if strings.Contains(c.remove, lease) {
			_ = cs.CoordinationV1().Leases(leaseNS).Delete(ctx, h.name, metav1.DeleteOptions{})
		}
		if c.strips {
			cs.PrependReactor("create", "nodes", func(act ktesting.Action) (bool, runtime.Object, error) {
				n := act.(ktesting.CreateAction).GetObject().(*corev1.Node).DeepCopy()
				n.Status = corev1.NodeStatus{}
				return true, n, cs.Tracker().Add(n)
			})
		}
		cs.ClearActions()
		h = run()
		got := ""
		for _, act := range cs.Actions() {
			got += act.GetVerb() + " " + act.GetResource().Resource + ", "
		}
		if got != c.want {
			t.Errorf("%s: requests %q, want %q", c.what, got, c.want)
		}
		if n, err := cs.CoreV1().Nodes().Get(ctx, h.name, metav1.GetOptions{}); err != nil || len(n.Status.Conditions) == 0 || len(n.Status.Capacity) == 0 {
			t.Errorf("%s: the Node has no status (%v)", c.what, err)
		}
		if h.lease == nil || !h.beating.Load() {
			t.Errorf("%s: the lease is not renewed from here on", c.what)
		}
	}
}

// TestRenewalsDoNotWaitForRegistration: while the API server sits on node creations, the nodes
// already registered keep their leases.
func TestRenewalsDoNotWaitForRegistration(t *testing.T) {
	const registered = 10
	s := &apiStub{free: registered, gate: make(chan struct{})}
	release := sync.OnceFunc(func() { close(s.gate) })
	defer release()
	a := startOn(t, s, 20*time.Millisecond)
	eventually(t, "three renewals of each registered node's lease", func() bool {
		renewed := 0
		s.read(func() {
			for _, n := range s.renewals {
				if n >= 3 {
					renewed++
				}
			}
		})
		return renewed == registered
	})
	release()
	eventually(t, "the other hosts to register", func() (ok bool) {
		s.read(func() { ok = s.counts["POST lease"] == len(a.hosts) })
		return
	})
}

// TestStoppedHostIsNotRenewed: a host that stops, or whose Node is deleted, after a round of
// renewals began is not renewed by it.
func TestStoppedHostIsNotRenewed(t *testing.T) {
	ctx := context.Background()
	e := labEngine(t)
	srv := device(t, e, "b02/server-02")
	a := New()
	a.rt = &adapter.Runtime{Engine: e, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cs := fake.NewSimpleClientset()
	a.cs, a.hb = cs, cs
	h := &host{d: srv, name: NodeName(srv), static: static(e, srv),
		condSince: map[corev1.NodeConditionType]metav1.Time{}, condWas: map[corev1.NodeConditionType]corev1.ConditionStatus{}}
	writes := func() (n int) {
		for _, act := range cs.Actions() {
			if act.GetResource().Resource == "leases" && act.GetVerb() != "get" {
				n++
			}
		}
		return n
	}
	step := func(what string, f func() error, want int) {
		t.Helper()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := writes(); got != want {
			t.Fatalf("%s: %d lease writes, want %d", what, got, want)
		}
	}
	sync := func() error { return a.sync(ctx, h) }
	beat := func() error { return a.beat(ctx, h) }
	step("before registering", beat, 0)
	step("registering", sync, 1)
	step("running", beat, 2)
	if err := e.Power(engine.Request{Path: srv.Path, Canonical: "power.off.force", Source: src}); err != nil {
		t.Fatal(err)
	}
	step("powered off", sync, 2)
	step("stopped", beat, 2)
	if err := cs.CoreV1().Nodes().Delete(ctx, h.name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.Power(engine.Request{Path: srv.Path, Canonical: "power.on", Source: src}); err != nil {
		t.Fatal(err)
	}
	if err := a.sync(ctx, h); err == nil {
		t.Fatal("a status write to a deleted Node succeeded")
	}
	step("Node deleted", beat, 2)
}

// TestRenewalAfterAFailure: a renewal that failed on the way is sent again as it was, one request
// a host when the API server comes back; one that finds the lease changed reads it and renews it
// in the same round.
func TestRenewalAfterAFailure(t *testing.T) {
	ctx := context.Background()
	cs := fake.NewSimpleClientset()
	a := New()
	h := &host{name: "n"}
	var fail error
	cs.PrependReactor("update", "leases", func(ktesting.Action) (bool, runtime.Object, error) {
		err := fail
		fail = nil
		return err != nil, nil, err
	})
	verbs := func() (v string) {
		for _, act := range cs.Actions() {
			v += act.GetVerb() + " "
		}
		cs.ClearActions()
		return v
	}
	for _, c := range []struct {
		what  string
		fail  error
		ok    bool
		verbs string
	}{
		{"first", nil, true, "get create "},
		{"connection refused", errors.New("connection refused"), false, "update "},
		{"server back", nil, true, "update "},
		{"changed by someone else", apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, "n", nil), true, "update get update "},
		{"deleted", apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, "n"), false, "update "},
		{"after it was deleted", nil, true, "get update "},
	} {
		fail = c.fail
		if err := a.renew(ctx, cs, h); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.what, err)
		}
		if v := verbs(); v != c.verbs {
			t.Errorf("%s: requests %q, want %q", c.what, v, c.verbs)
		}
	}
}

// TestStopDeleteAndReregisterDuringRenewals: hosts stop and start, and their Nodes and leases are
// deleted, while renewals of the same hosts are on their way. Run it with -race. Afterwards every
// host is registered once, the running ones are renewed, the stopped ones are not, and nothing is
// sent once the adapter has stopped.
func TestStopDeleteAndReregisterDuringRenewals(t *testing.T) {
	s := &apiStub{slow: 2 * time.Millisecond}
	a := startOn(t, s, 5*time.Millisecond)
	e := a.rt.Engine
	n := len(a.hosts)
	node := func(h *host) string { return "/api/v1/nodes/" + h.name }
	lease := func(h *host) string {
		return "/apis/coordination.k8s.io/v1/namespaces/" + leaseNS + "/leases/" + h.name
	}
	eventually(t, "every host's lease", func() (ok bool) {
		s.read(func() { ok = s.counts["POST lease"] == n })
		return
	})
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 300 {
				h := a.hosts[(i*7+w*13)%n]
				switch (i + w) % 4 {
				case 0:
					e.SetBooted(h.d.Path, "firmware", src)
				case 1:
					e.SetBooted(h.d.Path, "os", src)
				case 2:
					s.read(func() { delete(s.objs, node(h)) })
				case 3:
					s.read(func() { delete(s.objs, lease(h)) })
				}
				a.markPath(h.d.Path)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Wait()

	// Every host stops once more, in a way it has not before, so that the adapter writes to each
	// Node and finds the ones still missing. Then every other host starts.
	settled := func(up func(i int) bool) func() bool {
		return func() bool {
			a.markAll()
			ok := true
			for i, h := range a.hosts {
				h.mu.Lock()
				ok = ok && h.exists && h.up == up(i) && h.beating.Load() == up(i)
				h.mu.Unlock()
				s.read(func() { ok = ok && s.objs[node(h)] != nil && (!up(i) || s.objs[lease(h)] != nil) })
			}
			return ok
		}
	}
	for _, h := range a.hosts {
		e.SetBooted(h.d.Path, "firmware, for the last time", src)
	}
	eventually(t, "every host to be registered and stopped", settled(func(int) bool { return false }))
	for i, h := range a.hosts {
		if i%2 == 0 {
			e.SetBooted(h.d.Path, "os", src)
		}
	}
	eventually(t, "every other host to run", settled(func(i int) bool { return i%2 == 0 }))
	a.mu.Lock()
	if a.registered != n {
		t.Errorf("%d hosts counted as registered, want %d", a.registered, n)
	}
	a.mu.Unlock()
	time.Sleep(50 * time.Millisecond) // renewals already on their way when the hosts stopped
	before := map[string]int{}
	s.read(func() { maps.Copy(before, s.renewals) })
	eventually(t, "the running hosts to be renewed", func() (ok bool) {
		s.read(func() {
			ok = true
			for i, h := range a.hosts {
				ok = ok && (i%2 == 1 || s.renewals[lease(h)] >= before[lease(h)]+3)
			}
		})
		return
	})
	if err := a.Stop(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	after := map[string]int{}
	s.read(func() {
		maps.Copy(after, s.counts)
		for i, h := range a.hosts {
			if i%2 == 1 && s.renewals[lease(h)] != before[lease(h)] {
				t.Errorf("%s is stopped and its lease was renewed", h.name)
			}
		}
	})
	time.Sleep(50 * time.Millisecond)
	s.read(func() {
		if !maps.Equal(s.counts, after) {
			t.Errorf("requests after Stop: %v, then %v", after, s.counts)
		}
	})
}
