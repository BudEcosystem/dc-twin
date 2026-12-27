package redfish

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

var testSrc = schema.EventSource{Class: "test", Principal: "test"}

// leaser stands in for a dhcp adapter that started first: it gives every BMC its first lease as
// soon as the redfish adapter, starting after it, has had that BMC's turn.
type leaser struct {
	given chan map[string]string // device -> address, once all are given
}

var testLeaser = &leaser{}

func init() { twin.Register("leaser-test", func() adapter.Adapter { return testLeaser }) }

func (l *leaser) Name() string           { return "leaser-test" }
func (l *leaser) Stop() error            { return nil }
func (l *leaser) Report() adapter.Report { return adapter.Report{Adapter: l.Name()} }

func (l *leaser) Start(ctx context.Context, rt *adapter.Runtime) error {
	l.given = make(chan map[string]string, 1)
	var todo []*model.Device
	rt.Engine.Read(func(m *model.Model) {
		for _, d := range m.Devices {
			if d.HasBMC() && d.Dialect != "" {
				todo = append(todo, d)
			}
		}
	})
	go func() {
		given := map[string]string{}
		for len(given) < len(todo) && ctx.Err() == nil {
			routes := rt.Net.Routes()
			for i, d := range todo {
				if given[d.Path] == "" && routes[Hostname(d)+":443"] != "" {
					ip := fmt.Sprintf("10.99.%d.%d", i/200, 1+i%200)
					rt.Engine.SetLease(d.Path, &model.Lease{IP: ip}, testSrc)
					given[d.Path] = ip
				}
			}
		}
		l.given <- given
	}()
	return nil
}

func upLab(t *testing.T, adapters ...string) *twin.Twin {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/lab-model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: adapters})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tw.Down)
	return tw
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out: " + what)
		}
	}
}

// A BMC given its lease while the adapter starts, after its own turn and before the subscription,
// is routed at that address.
func TestALeaseGivenWhileTheBMCsStartIsRouted(t *testing.T) {
	tw := upLab(t, "leaser-test", "redfish")
	a := tw.Adapter("redfish").(*Adapter)
	given := <-testLeaser.given
	if len(given) < 20 {
		t.Fatalf("%d BMCs leased, want the lab's", len(given))
	}
	missing := func() (out []string) {
		routes := tw.Net.Routes()
		for p, ip := range given {
			if addr, _, _ := a.BMC(p); routes[ip+":443"] != addr {
				out = append(out, p+" at "+ip)
			}
		}
		return out
	}
	for deadline := time.Now().Add(3 * time.Second); len(missing()) > 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	if m := missing(); len(m) > 0 {
		t.Fatalf("%d of %d leased BMCs have no route: %s", len(m), len(given), strings.Join(m, ", "))
	}
}

// sink is an EventService subscriber: how often it was sent each event, by message.
type sink struct {
	mu  sync.Mutex
	got map[string]int
}

func (s *sink) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	var p struct{ Events []struct{ Message string } }
	_ = json.NewDecoder(r.Body).Decode(&p)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range p.Events {
		s.got[e.Message]++
	}
}

func (s *sink) count(msg string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got[msg]
}

// A burst larger than the subscription's buffer (a power feed lost on a large estate) ends
// neither the pushed events nor the routing: every event of the burst is pushed once, and a lease
// that moved in it is routed where the BMC is now and not where it was, also when another BMC has
// been given the address it left.
func TestABurstEndsNeitherPushNorRoutes(t *testing.T) {
	// the second burst is larger than what the engine keeps in memory (200,000 events), so the
	// leases' own events are gone and only the state says where the BMCs are
	for name, burst := range map[string]int{"in the window": 5000, "past the window": 210000} {
		t.Run(name, func(t *testing.T) {
			if burst > 5000 && testing.Short() {
				t.Skip("commits 210,000 events")
			}
			tw := upLab(t, "leaser-test") // for its runtime; the adapter is started by hand below
			e := tw.Engine
			a := New()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if err := a.Start(ctx, tw.Runtime); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.Stop() })
			<-testLeaser.given
			var ds []*bmc
			for _, d := range e.M.Devices {
				if b := a.bmcs[d.Path]; b != nil && len(ds) < 2 {
					ds = append(ds, b)
				}
			}
			x, y := ds[0], ds[1]
			s := &sink{got: map[string]int{}}
			srv := httptest.NewServer(s)
			t.Cleanup(srv.Close)
			if _, err := e.AddSubscription(engine.Request{Path: x.dev.Path, Canonical: "event.subscribe", Protocol: "redfish", Source: testSrc},
				model.Subscription{Destination: srv.URL}); err != nil {
				t.Fatal(err)
			}
			lease := func(b *bmc, ip string) { e.SetLease(b.dev.Path, &model.Lease{IP: ip}, testSrc) }
			at := func(ip string, b *bmc) bool { return tw.Net.Routes()[ip+":443"] == b.addr }
			say := func(msg string) { e.Commit(schema.Event{Kind: "observe", Path: x.dev.Path, Message: msg}) }
			lease(x, "10.98.0.1")
			lease(y, "10.98.0.2")
			eventually(t, "the first leases' routes", func() bool { return at("10.98.0.1", x) && at("10.98.0.2", y) })

			// the watcher is replaced by one that has not run yet, so the engine drops it for certain
			cancel()
			ctx2, cancel2 := context.WithCancel(context.Background())
			t.Cleanup(cancel2)
			id, ch := e.Subscribe(4096)
			for i := 0; i < 4096; i++ {
				e.Commit(schema.Event{Kind: "observe", Path: "elsewhere", Message: "burst"})
			}
			lease(x, "10.98.0.3")
			lease(y, "10.98.0.1") // the address x left
			for i := 0; i < burst; i++ {
				e.Commit(schema.Event{Kind: "observe", Path: "elsewhere", Message: "burst"})
			}
			say("last of the burst")
			go a.watch(ctx2, id, ch)

			eventually(t, "the event pushed at the end of the burst", func() bool { return s.count("last of the burst") > 0 })
			eventually(t, "the routes of the leases that moved", func() bool { return at("10.98.0.3", x) && at("10.98.0.1", y) })
			if to, ok := tw.Net.Routes()["10.98.0.2:443"]; ok {
				t.Errorf("the address y left is still routed, to %s", to)
			}
			say("after the burst")
			lease(x, "10.98.0.4")
			eventually(t, "the event pushed after the burst", func() bool { return s.count("after the burst") > 0 })
			eventually(t, "the lease after the burst", func() bool { return at("10.98.0.4", x) })
			moved := s.count("lease changed from 10.98.0.1 to 10.98.0.3.")
			if burst == 5000 && moved != 1 {
				t.Errorf("the lease change in the burst was pushed %d times, want once", moved)
			}
			for _, m := range []string{"last of the burst", "after the burst"} {
				if n := s.count(m); n != 1 {
					t.Errorf("%q was pushed %d times, want once", m, n)
				}
			}
		})
	}
}

// A BMC's event stream whose client falls behind a burst goes on, with every event in order and once.
func TestAnEventStreamOutlivesABurst(t *testing.T) {
	tw := upLab(t, "redfish")
	a := tw.Adapter("redfish").(*Adapter)
	var b *bmc
	for _, x := range a.bmcs {
		if x.sseURI() != "" {
			b = x
			break
		}
	}
	if b == nil {
		t.Fatal("no BMC with an event stream")
	}
	req, _ := http.NewRequest("GET", "https://"+b.addr+b.sseURI(), nil)
	req.SetBasicAuth(b.dev.Identity.BMCUser, b.dev.Identity.BMCPassword)
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("the event stream: %s", resp.Status)
	}
	// 48 MB that nobody reads yet: far more than the connection buffers, and than 1,024 events
	const n = 6000
	pad := strings.Repeat("x", 8<<10)
	time.Sleep(200 * time.Millisecond) // the stream subscribes just after its headers
	for i := 0; i < n; i++ {
		tw.Engine.Commit(schema.Event{Kind: "observe", Path: b.dev.Path, Message: fmt.Sprintf("burst %d %s", i, pad)})
	}
	timeout := time.AfterFunc(60*time.Second, func() { resp.Body.Close() })
	defer timeout.Stop()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	next := 0
	for next < n && sc.Scan() {
		if !strings.Contains(sc.Text(), `"burst `) {
			continue
		}
		if !strings.Contains(sc.Text(), fmt.Sprintf(`"burst %d `, next)) {
			t.Fatalf("after %d events came %.200s", next, sc.Text())
		}
		next++
	}
	if next < n {
		t.Fatalf("the stream ended after %d of %d events: %v", next, n, sc.Err())
	}
}
