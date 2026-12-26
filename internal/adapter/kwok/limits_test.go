package kwok

import (
	"context"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"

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
}

func (s *apiStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p, kind := r.URL.Path, "node"
	if strings.Contains(p, "/leases") {
		kind = "lease"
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
		s.objs[p] = o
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

func TestLimitsFollowTheNumberOfHosts(t *testing.T) {
	for _, c := range []struct {
		hosts        int
		node, leases limits
	}{
		{1, limits{100, 200, 16}, limits{100, 200, 16}},
		{100, limits{100, 200, 16}, limits{100, 200, 16}},
		{200, limits{200, 200, 25}, limits{100, 200, 16}},
		{1000, limits{1000, 200, 64}, limits{200, 200, 25}},
		{4000, limits{1000, 200, 64}, limits{800, 200, 100}},
	} {
		if n, l := nodeLimits(c.hosts), leaseLimits(c.hosts); n != c.node || l != c.leases {
			t.Errorf("%d hosts: nodes %+v, leases %+v; want %+v, %+v", c.hosts, n, l, c.node, c.leases)
		}
	}
}

// TestRegisteringCosts: each host is registered with the same five requests at any limit, and the
// two clients are limited separately.
func TestRegisteringCosts(t *testing.T) {
	s := &apiStub{}
	a := startOn(t, s, time.Hour)
	n := len(a.hosts)
	eventually(t, "every host's lease", func() (ok bool) {
		s.read(func() { ok = s.counts["POST lease"] == n })
		return
	})
	want := map[string]int{"POST node": n, "GET node": n, "PATCH node": n, "GET lease": n, "POST lease": n}
	s.read(func() {
		if !maps.Equal(s.counts, want) {
			t.Errorf("requests to register %d hosts: %v, want %v", n, s.counts, want)
		}
	})
	node, lease := a.cs.CoreV1().RESTClient().GetRateLimiter(), a.hb.CoordinationV1().RESTClient().GetRateLimiter()
	if node == lease || node.QPS() != nodeLimits(n).qps || lease.QPS() != leaseLimits(n).qps {
		t.Errorf("limiters: nodes %v/s, leases %v/s, shared %v", node.QPS(), lease.QPS(), node == lease)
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
