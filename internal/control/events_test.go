package control

import (
	"fmt"
	"io"
	"math/rand"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/selector"
)

// plainEvents answers GET /v1/events the plain way: every event of the log tested in turn, the
// selector matched afresh for each, and the limit applied to the copy of all that pass.
func plainEvents(log []schema.Event, q url.Values) string {
	since, _ := strconv.ParseUint(q.Get("since"), 10, 64)
	var sel *selector.Selector
	if s := q.Get("select"); s != "" {
		sel, _ = selector.Parse(s)
	}
	var evs []schema.Event
	for _, e := range log {
		if e.Seq <= since ||
			sel != nil && !sel.MatchPath(e.Path) && !sel.MatchPort(e.Path) ||
			q.Get("kind") != "" && e.Kind != q.Get("kind") ||
			q.Get("source") != "" && e.Source.Class != q.Get("source") ||
			q.Get("canonical") != "" && (e.Request == nil || e.Request.Canonical != q.Get("canonical")) ||
			q.Get("reads") == "false" && e.Request != nil && strings.HasSuffix(e.Request.Canonical, ".read") {
			continue
		}
		evs = append(evs, e)
	}
	if n, _ := strconv.Atoi(q.Get("limit")); n > 0 && len(evs) > n {
		evs = evs[len(evs)-n:]
	}
	w := httptest.NewRecorder()
	writeJSON(w, evs)
	return w.Body.String()
}

var eventPaths = []string{"site-1", "", "/", "site-1/", "/site-1/hall-a", "site-1/hall-a/a01", "site-1/hall-a/a01/compute-tray-05",
	"site-1/hall-a/a01/compute-tray-05/gpu-0", "site-1/hall-a/a01/compute-tray-05:eth0", "site-1/hall-a/a01/compute-tray-05:eth1",
	"site-1/hall-a/a01/xcompute-tray-05", "site-1/hall-a/a02/compute-tray-05", "site-1/hall-b/a01/compute-tray-05",
	"site-1/hall-a/a02/compute-tray-15", "site-1//a02", "site-1/hall-a/a01/s:1~site-1/hall-a/a02/s:2", "site-1/storage/s1/volume/7",
	"compute-tray-05", "a01/compute-tray-05", "site-1/hall-a/a*/compute-tray-05", ":eth0"}

func randomSelector(rng *rand.Rand) string {
	odd := []string{"", " ", "/", ":", ":eth0", "**", "*", "**/compute-tray-05", "a01/**", "a0*/compute-tray-*", "**:eth*", "gpu-0", "*/gpu-*",
		"compute-tray-05:eth{0..1}", "a0{1..2}/compute-tray-05", "compute-tray-{05,15}", "?class=compute-tray", "a01/* ?class=x&class=y",
		"a0[1-2]", "a01/{", "?bad", "ompute-tray-05", "tray-05", "site-1//a02", "//a01//", "s1/volume/*", "**/**", "a01/**/gpu-0", "05", "*05"}
	var parts []string
	for range 1 + rng.Intn(3) {
		if rng.Intn(2) == 0 {
			parts = append(parts, odd[rng.Intn(len(odd))])
			continue
		}
		// a path or a suffix of one, now and then with a segment made a glob
		segs := strings.Split(eventPaths[rng.Intn(len(eventPaths))], "/")
		segs = segs[rng.Intn(len(segs)):]
		if i := rng.Intn(len(segs)); rng.Intn(3) == 0 {
			segs[i] = segs[i][:rng.Intn(len(segs[i])+1)] + "*"
		}
		parts = append(parts, strings.Join(segs, "/"))
	}
	return strings.Join(parts, " ")
}

func TestEventsAnswersAsAPlainScanDoes(t *testing.T) {
	tw := upMixedHall(t)
	srv, err := Serve(tw, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	rng := rand.New(rand.NewSource(1))
	pick := func(s ...string) string { return s[rng.Intn(len(s))] }
	for i := 0; i < 500; i++ {
		ev := schema.Event{Kind: pick("request", "state", "fault", "act"), Path: eventPaths[rng.Intn(len(eventPaths))],
			Source: schema.EventSource{Class: pick("stack", "behaviour", "user")}, Message: fmt.Sprint(i)}
		if rng.Intn(4) > 0 {
			ev.Request = &schema.EventRequest{Protocol: "redfish", Canonical: pick("inventory.read", "health.read", "power.on", "read", "")}
		}
		if rng.Intn(4) == 0 {
			ev.State = &schema.EventState{Field: "power", From: "Off", To: "On"}
			ev.Data = map[string]any{"n": i, "tags": []string{"<a>", "b"}}
		}
		tw.Engine.Commit(ev)
	}
	empty, limited := 0, 0
	for i := 0; i < 500; i++ {
		q := url.Values{}
		set := func(k string, vs ...string) {
			if rng.Intn(3) == 0 {
				q.Set(k, pick(vs...))
			}
		}
		last := int(tw.Engine.Seq())
		set("since", "0", "", "-1", "x", strconv.Itoa(rng.Intn(last)), strconv.Itoa(last-1), strconv.Itoa(last), strconv.Itoa(last+500), "18446744073709551615", "99999999999999999999")
		set("kind", "", "request", "state", "nothing")
		set("source", "", "stack", "user", "nobody")
		set("canonical", "", "inventory.read", "power.on", "none")
		set("reads", "false", "true", "")
		if rng.Intn(2) == 0 {
			q.Set("limit", pick("0", "-5", "", "x", "1", "2", "100", "500", "100000", "99999999999999999999", strconv.Itoa(rng.Intn(300))))
		}
		if rng.Intn(3) > 0 {
			q.Set("select", randomSelector(rng))
		}
		// the twin may commit something of its own between the two readings: then ask again
		for {
			log := tw.Engine.Events(0, nil)
			r := get(t, "http://"+srv.Info.Addr+"/v1/events?"+q.Encode(), srv.Info.Token)
			got, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if tw.Engine.Seq() != log[len(log)-1].Seq {
				continue
			}
			want := plainEvents(log, q)
			if string(got) != want {
				t.Fatalf("GET /v1/events?%s: %d bytes, want %d", q.Encode(), len(got), len(want))
			}
			if want == "null\n" {
				empty++
			}
			if n, _ := strconv.Atoi(q.Get("limit")); n > 0 && strings.Count(want, "\n    \"seq\"") == n {
				limited++
			}
			break
		}
	}
	if empty > 350 || limited < 30 {
		t.Errorf("%d empty answers and %d cut by a limit: the queries test too little", empty, limited)
	}
}

// A selector is matched once for each path, however many events name it (a match allocates, a
// remembered answer does not), and the filter remembers a bounded number of paths.
func TestEventFilterMatchesASelectorOncePerPath(t *testing.T) {
	for _, s := range []string{"site-1/hall-a/a01/compute-tray-05", "**/compute-tray-05", "a01/*:eth0"} {
		f := eventFilter(url.Values{"select": {s}})
		all := func() {
			for _, p := range eventPaths {
				f(schema.Event{Path: p})
			}
		}
		if n := testing.AllocsPerRun(1, all); n != 0 { // AllocsPerRun calls all once before it counts
			t.Errorf("select %s: %v allocations for paths seen before, want none", s, n)
		}
		for i := range selectedPathsKept + 10 {
			if f(schema.Event{Path: "site-1/storage/s1/volume/" + strconv.Itoa(i)}) {
				t.Fatalf("select %s matches volume %d", s, i)
			}
		}
		sel := selector.MustParse(s)
		for _, p := range eventPaths {
			if got, want := f(schema.Event{Path: p}), sel.MatchPath(p) || sel.MatchPort(p); got != want {
				t.Errorf("select %s after many paths: %q %v, want %v", s, p, got, want)
			}
		}
	}
}
