package engine

import (
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// scanEvents is LastEvents the plain way: every match copied oldest first, then the newest limit.
func scanEvents(window []schema.Event, since uint64, limit int, filter func(schema.Event) bool) []schema.Event {
	var out []schema.Event
	for _, ev := range window {
		if ev.Seq > since && (filter == nil || filter(ev)) {
			out = append(out, ev)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// numbered commits a read whose status is n.
func numbered(e *Engine, n int) {
	e.Commit(schema.Event{Kind: "observe", Path: "p", Message: "x", Request: &schema.EventRequest{Canonical: "inventory.read", Status: n}})
}

func TestLastEventsAnswersAsAPlainScanDoes(t *testing.T) {
	e := mixedHall(t)
	e.retain = 200 // so the window is trimmed many times over
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 3000; i++ {
		numbered(e, rng.Intn(10))
		if i%3 != 0 {
			continue
		}
		oldest, last := e.OldestRetained(), e.Seq()
		sinces := []uint64{0, 1, oldest - 1, oldest, last - 1, last, last + 1, last + 1000, ^uint64(0), oldest + uint64(rng.Intn(200))}
		limits := []int{-1, 0, 1, 2, 50, 199, 200, 1 << 62, rng.Intn(250)}
		since, limit, below := sinces[rng.Intn(len(sinces))], limits[rng.Intn(len(limits))], rng.Intn(12)
		var filter func(schema.Event) bool
		if below < 11 {
			filter = func(ev schema.Event) bool { return ev.Request != nil && ev.Request.Status < below }
		}
		if got, want := e.LastEvents(since, limit, filter), scanEvents(e.events, since, limit, filter); !reflect.DeepEqual(got, want) {
			t.Fatalf("since %d limit %d status<%d over %d..%d: %d events, want %d", since, limit, below, oldest, last, len(got), len(want))
		}
		if got, want := e.Events(since, filter), scanEvents(e.events, since, 0, filter); !reflect.DeepEqual(got, want) {
			t.Fatalf("Events since %d status<%d: %d events, want %d", since, below, len(got), len(want))
		}
	}
}

func TestLastEventsLooksNoFurtherThanItsLimit(t *testing.T) {
	e := mixedHall(t)
	for i := 0; i < 5000; i++ {
		numbered(e, i%10)
	}
	looked := 0
	count := func(match func(schema.Event) bool) func(schema.Event) bool {
		looked = 0
		return func(ev schema.Event) bool { looked++; return match(ev) }
	}
	e.LastEvents(0, 100, count(func(schema.Event) bool { return true }))
	if looked != 100 {
		t.Errorf("limit 100, every event matches: looked at %d events, want 100", looked)
	}
	e.LastEvents(0, 100, count(func(ev schema.Event) bool { return ev.Request.Status == 9 }))
	if looked != 991 {
		t.Errorf("limit 100, every tenth event matches: looked at %d events, want 991", looked)
	}
	e.LastEvents(e.Seq()-20, 0, count(func(schema.Event) bool { return true }))
	if looked != 20 {
		t.Errorf("the last 20 by sequence number: looked at %d events, want 20", looked)
	}
}

// A query's scan runs without the engine's lock, so a commit made meanwhile must not wait for it,
// nor change what it reads, even when the commit trims the window. Under -race this also shows
// that nothing writes to an event once it is committed.
func TestAQueryAndCommitsDoNotDisturbEachOther(t *testing.T) {
	e := mixedHall(t)
	e.retain = 100
	for i := 0; i < 90; i++ {
		numbered(e, i)
	}
	// from inside a query, commit enough to trim the window several times
	want := scanEvents(e.events, 0, 0, nil)
	first := true
	done := make(chan []schema.Event, 1)
	go func() {
		done <- e.LastEvents(0, 0, func(schema.Event) bool {
			if first {
				first = false
				for i := 0; i < 1000; i++ {
					numbered(e, i)
				}
			}
			return true
		})
	}()
	select {
	case got := <-done:
		if !reflect.DeepEqual(got, want) {
			t.Errorf("a query beside commits: %d events, want the %d there were when it began", len(got), len(want))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a commit waits for a query's scan")
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for q := 0; q < 4; q++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				evs := e.LastEvents(0, n%3*20, func(ev schema.Event) bool {
					return ev.Kind != "" && (ev.Request == nil || ev.Request.Canonical != "" && ev.Request.Class != "")
				})
				for i := range evs {
					_ = fmt.Sprint(evs[i].T, evs[i].Request, evs[i].State, evs[i].Data)
					if i > 0 && evs[i].Seq != evs[i-1].Seq+1 {
						t.Errorf("event %d follows %d", evs[i].Seq, evs[i-1].Seq)
						return
					}
				}
			}
		}()
	}
	// the engine's own behaviours commit too: power, health, faults, boot settings
	d := e.M.Devices[0]
	for _, x := range e.M.Devices {
		if x.HasBMC() {
			d = x
			break
		}
	}
	src := schema.EventSource{Class: "user", Principal: "test"}
	for i := 0; i < 3000; i++ {
		numbered(e, i)
		if i%100 == 0 {
			on := []string{"power.off.force", "power.on"}[i/100%2]
			_ = e.Power(Request{Path: d.Path, Canonical: on, Source: src})
			_ = e.SetBoot(Request{Path: d.Path, Canonical: "boot.override", Source: src}, BootPatch{Order: []string{"Pxe", fmt.Sprint(i)}})
			_ = e.Advance(time.Second)
		}
	}
	close(stop)
	wg.Wait()
}

// What a query returns is its own copy: holding it does not keep a trimmed window in memory.
func TestAQuerysAnswerDoesNotKeepTheWindow(t *testing.T) {
	e := mixedHall(t)
	e.retain = 1000
	for i := 0; i < 900; i++ {
		numbered(e, i)
	}
	window := weak.Make(&e.events[0])
	evs := e.LastEvents(0, 0, nil)
	for i := 0; i < 200; i++ {
		numbered(e, i)
	}
	for i := 0; i < 10 && window.Value() != nil; i++ {
		runtime.GC()
	}
	if window.Value() != nil {
		t.Error("the trimmed window is still in memory while a query's answer is held")
	}
	runtime.KeepAlive(evs)
}
