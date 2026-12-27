package redfish

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// unserved is the adapter over an example estate's BMCs with no server started: push needs none.
func unserved(t *testing.T, estate string) *Adapter {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/" + estate)
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: compile.HostArch(), AllowTCG: true})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	a := New()
	a.eng = e
	for _, d := range res.Model.Devices {
		if d.HasBMC() {
			spec, _ := reg.Dialect(d.Dialect)
			b := &bmc{a: a, dev: d, dialect: spec}
			a.bmcs[d.Path] = b
		}
	}
	return a
}

// everyPath is every path the model can commit an event at, of these devices, and shapes no device
// has: a name that begins with another's, a path that ends in a separator, one the estate does not
// know.
func everyPath(m *model.Model, ds []*model.Device) []string {
	paths := map[string]bool{"": true, "/": true, ":": true, "unknown": true, "un/known:x": true, m.Site: true, m.Site + "/": true}
	for _, d := range ds {
		for _, p := range []string{"", "/", ":", "0", "0/gpu-1", "-x:y", "/no/such:part", ":no-port", "://"} {
			paths[d.Path+p] = true
		}
		paths[strings.TrimSuffix(d.Path, d.Path[len(d.Path)-1:])] = true
		for _, c := range d.Components {
			paths[c.Path] = true
		}
		for _, p := range d.Ports {
			paths[p.Ref] = true
		}
		if r := d.RackOf(); r != nil {
			paths[r.Path] = true
		}
	}
	for _, l := range m.Links {
		if slices.Contains(ds, l.A.Device) {
			paths[l.ID] = true
		}
	}
	for f := range m.Feeds {
		paths[f], paths[m.Site+"/"+f], paths[m.Site+"/feeds/"+f] = true, true, true
	}
	for _, d := range m.Domains {
		paths[d.Path] = true
	}
	return slices.Sorted(maps.Keys(paths))
}

// The BMCs found on the way up an event's path are the ones that say the event touches them, each
// once, and there are no others.
func TestTheBMCsOfAnEventAreThoseItTouches(t *testing.T) {
	a := unserved(t, "mixed-hall.yaml")
	nested := 0
	for _, path := range everyPath(a.eng.M, a.eng.M.Devices) {
		var got, want []string
		for p := range upward(path) {
			if a.bmcs[p] != nil {
				got = append(got, p)
			}
		}
		for p, b := range a.bmcs {
			if b.touches(schema.Event{Path: path}) {
				want = append(want, p)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("event at %q: found the BMCs %q, it touches %q", path, got, want)
		}
		if len(want) > 1 {
			nested++
		}
	}
	if nested == 0 {
		t.Error("no event touched both a DPU's BMC and its host's, so nesting was not tested")
	}
}

// recorder is the subscribers' network: what was posted where.
type recorder struct {
	mu  sync.Mutex
	got []string
}

func (r *recorder) RoundTrip(rq *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(rq.Body)
	r.mu.Lock()
	r.got = append(r.got, rq.URL.String()+" "+string(b))
	r.mu.Unlock()
	return &http.Response{StatusCode: 204, Body: http.NoBody, Request: rq}, nil
}

// take waits for n posts, and returns what has come, sorted.
func (r *recorder) take(n int) (out []string) {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Microsecond) {
		r.mu.Lock()
		if len(r.got) >= n || time.Now().After(deadline) {
			out, r.got = r.got, nil
			r.mu.Unlock()
			slices.Sort(out)
			return out
		}
		r.mu.Unlock()
	}
}

// Every event is pushed to the subscriptions a scan of every BMC would push it to, with the same
// payload, and to no others: for each kind of event at each path. The events go one at a time, as
// a push is sent on its own and says nothing about the order it arrives in.
func TestPushesAreThoseOfAScan(t *testing.T) {
	a := unserved(t, "lab-model.yaml")
	rec := &recorder{}
	a.pushClient = &http.Client{Transport: rec}
	i := 0
	for _, d := range a.eng.M.Devices {
		if a.bmcs[d.Path] == nil {
			continue
		}
		for n := range i % 3 { // some have no subscription, some two
			if _, err := a.eng.AddSubscription(engine.Request{Path: d.Path, Canonical: "event.subscribe", Protocol: "redfish", Source: testSrc},
				model.Subscription{Destination: fmt.Sprintf("http://sink/%d/%d", i, n), Context: d.Path}); err != nil {
				t.Fatal(err)
			}
		}
		i++
	}
	scan := func(ev schema.Event) (out []string) {
		if ev.Kind == "request" {
			return nil
		}
		for _, b := range a.bmcs {
			if !b.touches(ev) {
				continue
			}
			for _, s := range b.dev.State.Subscribers {
				p := b.eventPayload(ev)
				p["Context"] = s.Context
				data, _ := json.Marshal(p)
				out = append(out, s.Destination+" "+string(data))
			}
		}
		slices.Sort(out)
		return out
	}
	kinds := []schema.Event{{Kind: "request"}, {Kind: "act"}, {Kind: "fault"}, {Kind: "observe"}, {Kind: "twin", Severity: "incident"}, {Kind: "run"},
		{Kind: "state", State: &schema.EventState{Field: "power", From: "On", To: "Off"}},
		{Kind: "state", State: &schema.EventState{Field: "health", To: model.Critical}, Severity: model.Critical}}
	var ds []*model.Device // two of each class, DPUs under their hosts among them
	classes := map[string]int{}
	for _, d := range a.eng.M.Devices {
		if classes[d.BaseClass]++; classes[d.BaseClass] <= 2 {
			ds = append(ds, d)
		}
	}
	seq, sent := uint64(0), 0
	for _, path := range everyPath(a.eng.M, ds) {
		for _, ev := range kinds {
			seq++
			ev.Seq, ev.Path, ev.Message = seq, path, "m"
			want := scan(ev)
			a.push(ev)
			// the payload's own encoding is not under test: compare it decoded and encoded alike
			got := rec.take(len(want))
			for i, g := range got {
				dest, body, _ := strings.Cut(g, " ")
				var v any
				_ = json.Unmarshal([]byte(body), &v)
				data, _ := json.Marshal(v)
				got[i] = dest + " " + string(data)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("%s at %q pushed\n%s\nwant\n%s", ev.Kind, path, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			sent += len(want)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if late := rec.take(0); len(late) > 0 {
		t.Errorf("%d pushes too many: %q", len(late), late)
	}
	if sent == 0 {
		t.Fatal("no event had a subscriber, so this tested nothing")
	}
}

// What an event costs is its path's depth, not the number of BMCs: a scan formed two strings for
// each BMC of the estate, for each event.
func TestAnEventIsNotComparedWithEveryBMC(t *testing.T) {
	a := unserved(t, "mixed-hall.yaml")
	var deep string
	for _, p := range everyPath(a.eng.M, a.eng.M.Devices) {
		if strings.Count(p, "/") > strings.Count(deep, "/") {
			deep = p
		}
	}
	looked := 0
	for range upward(deep) {
		looked++
	}
	if most := 1 + strings.Count(deep, "/") + strings.Count(deep, ":"); looked != most {
		t.Errorf("%d lookups for %q, want %d", looked, deep, most)
	}
	for _, path := range []string{"unknown", a.eng.M.Site + "/hall-a/no-such-rack/no-such-device/no-such-part"} {
		ev := schema.Event{Kind: "state", Path: path}
		if n := testing.AllocsPerRun(100, func() { a.push(ev) }); n > 2 {
			t.Errorf("an event at %q, which no BMC is at, takes %.0f allocations among %d BMCs", path, n, len(a.bmcs))
		}
	}
}
