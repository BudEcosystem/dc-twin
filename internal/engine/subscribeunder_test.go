package engine

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A subscriber of a path is handed the events at it and under it, in order, and is not woken for any
// other; what the others get does not change.
func TestASubscriberIsHandedOnlyItsPathsEvents(t *testing.T) {
	e := mixedHall(t)
	since := e.Seq()
	_, all := e.Subscribe(1000)
	_, a := e.SubscribeUnder("a", 1000)
	_, none := e.SubscribeUnder("nowhere", 1) // would be dropped at the second event handed to it
	for i := 0; i < 300; i++ {
		e.Commit(schema.Event{Kind: "observe", Path: []string{"a", "b", "a/b", "a:p", "ab", ""}[i%6]})
	}
	if len(all) != 300 || len(a) != 150 || len(none) != 0 {
		t.Fatalf("%d, %d and %d events were handed over, want 300, 150 and 0", len(all), len(a), len(none))
	}
	for _, want := range e.Events(since, nil) {
		if ev := <-all; ev.Seq != want.Seq {
			t.Fatalf("a subscriber of everything got event %d, want %d", ev.Seq, want.Seq)
		}
		if want.Path == "a" || want.Path == "a/b" || want.Path == "a:p" {
			if ev := <-a; ev.Seq != want.Seq {
				t.Fatalf("a subscriber of a got event %d at %s, want %d", ev.Seq, ev.Path, want.Seq)
			}
		}
	}
	select {
	case _, open := <-none:
		t.Errorf("the subscriber of nowhere has something to look at (open: %v)", open)
	default:
	}
}

// Subscribers of one path each, dropped time and again while others commit, open and close,
// handle every event of their path in order and once, though one of them does not read at all.
// None is left behind.
func TestSubscribersOfOnePathThroughAStorm(t *testing.T) {
	e := mixedHall(t)
	before := countSubscribers(e)
	const buf, each, writers = 4, 3000, 4
	paths := []string{"p0", "p1", "p2", "p3", "p4", "p5", "p6", "p7"}
	stuck, unread := e.SubscribeUnder("p0", buf)
	first := e.Seq()

	var readers, churn, commits sync.WaitGroup
	drops := make([]int, len(paths))
	got := make([][]uint64, len(paths))
	for i, p := range paths {
		id, ch := e.SubscribeUnder(p, buf)
		readers.Add(1)
		go func() {
			defer readers.Done()
			defer func() { e.Unsubscribe(id) }()
			for last := first; ; {
				ev, ok := <-ch
				if !ok {
					var lost bool
					if id, ch, lost = e.ResubscribeUnder(p, "test", last, buf); lost {
						t.Errorf("%s: events lost that are all in the window", p)
						return
					}
					drops[i]++
					continue
				}
				if last = ev.Seq; ev.Message == "end" {
					return
				}
				got[i] = append(got[i], ev.Seq)
			}
		}()
	}
	stop := make(chan struct{})
	for range 4 {
		churn.Add(1)
		go func() {
			defer churn.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				id, ch := e.SubscribeUnder("p1", buf)
				select {
				case ev, ok := <-ch:
					if ok && ev.Path != "p1" {
						t.Errorf("a subscriber of p1 got an event at %s", ev.Path)
					}
				default:
				}
				e.Unsubscribe(id)
			}
		}()
	}
	for w := range writers {
		commits.Add(1)
		go func() {
			defer commits.Done()
			for i := range each {
				e.Commit(schema.Event{Kind: "observe", Path: paths[(i+w)%len(paths)]})
			}
		}()
	}
	commits.Wait()
	for _, p := range paths {
		e.Commit(schema.Event{Kind: "observe", Path: p, Message: "end"})
	}
	readers.Wait()
	close(stop)
	churn.Wait()

	for i, p := range paths {
		var want []uint64
		for _, ev := range e.Events(first, func(ev schema.Event) bool { return ev.Path == p && ev.Message != "end" }) {
			want = append(want, ev.Seq)
		}
		if !slices.Equal(got[i], want) {
			t.Errorf("%s: handled %d events, want the log's %d, in order", p, len(got[i]), len(want))
		}
	}
	if slices.Max(drops) == 0 {
		t.Error("no subscriber was ever dropped, so this did not test carrying on")
	}
	n := 0
	for range unread { // ends: it was dropped, holding what fitted
		n++
	}
	if n != buf {
		t.Errorf("the subscriber that did not read holds %d events, want %d", n, buf)
	}
	e.Unsubscribe(stuck)
	if n := countSubscribers(e); n != before {
		t.Errorf("%d subscribers are left, want %d", n, before)
	}
}

// Whether an event that has left the window was the subscriber's cannot be told, so it is said
// to be lost. Events of others that are still there are not a loss, however many.
func TestResubscribeUnderSaysWhatMayBeLost(t *testing.T) {
	e := mixedHall(t)
	e.retain = 1000
	mine := e.Commit(schema.Event{Kind: "observe", Path: "mine"})
	for range 400 {
		e.Commit(schema.Event{Kind: "observe", Path: "other"})
	}
	next := e.Commit(schema.Event{Kind: "observe", Path: "mine"})
	id, ch, lost := e.ResubscribeUnder("mine", "test", mine, 4)
	if lost || len(ch) != 1 || (<-ch).Seq != next {
		t.Errorf("lost: %v; want just event %d, and no loss", lost, next)
	}
	e.Unsubscribe(id)
	for range 2000 {
		e.Commit(schema.Event{Kind: "observe", Path: "other"})
	}
	before := len(e.Incidents())
	if _, _, lost = e.ResubscribeUnder("mine", "test", next, 4); !lost {
		t.Error("not told that events may be lost")
	}
	if inc := e.Incidents(); len(inc) != before+1 || !strings.Contains(inc[before].Message, "no longer in memory") {
		t.Errorf("incidents %+v, want one more", inc[before:])
	}
}

func countSubscribers(e *Engine) (n int) {
	e.subMu.Lock()
	defer e.subMu.Unlock()
	for _, subs := range e.subs.under {
		n += len(subs)
	}
	return n
}

// Commit, which goes up an event's path, and a catch-up, which goes over the events, agree on what
// is under a path, and nobody gets an event twice.
func TestUpwardIsUnder(t *testing.T) {
	e := mixedHall(t)
	paths := []string{"", "/", ":", "a", "a/", "a/b", "a:b", "ab", "a/b:c", "a//b", "/a"}
	for _, d := range e.M.Devices[:60] {
		paths = append(paths, d.Path)
		for _, c := range d.Components {
			paths = append(paths, c.Path)
		}
		for _, p := range d.Ports {
			paths = append(paths, p.Ref)
		}
	}
	for _, p := range paths {
		by := map[string]int{}
		for top := range upward(p) {
			by[top]++
		}
		for _, top := range paths {
			if want := under(p, top); by[top] > 1 || (by[top] == 1) != want {
				t.Fatalf("going up %q comes by %q %d times; is it under it: %v", p, top, by[top], want)
			}
		}
	}
}

// Those who subscribe to everything get every event, whatever its path, in the log's order, and one
// that does not read holds the first that fitted and is dropped at the next.
func TestSubscribersOfEverythingGetEverything(t *testing.T) {
	e := mixedHall(t)
	since := e.Seq()
	const buf = 1000
	var all []<-chan schema.Event
	for range 5 {
		_, ch := e.Subscribe(20000)
		all = append(all, ch)
	}
	_, slow := e.Subscribe(buf)
	for i, d := range e.M.Devices {
		for _, p := range []string{d.Path, d.Path + "/part", d.Path + ":port", d.Path + "/", "", "/", "elsewhere"} {
			e.Commit(schema.Event{Kind: "observe", Path: p})
			if i%50 == 0 {
				e.LogRead(Request{Path: p, Canonical: "inventory.read", Source: user}, 200)
			}
		}
	}
	if err := e.SetFeed("A", false, user); err != nil {
		t.Fatal(err)
	}
	log := e.Events(since, nil)
	for n, ch := range all {
		if len(ch) != len(log) {
			t.Fatalf("subscriber %d was handed %d events of %d", n, len(ch), len(log))
		}
		for _, want := range log {
			if ev := <-ch; ev.Seq != want.Seq || ev.Path != want.Path {
				t.Fatalf("subscriber %d got event %d at %s, want %d at %s", n, ev.Seq, ev.Path, want.Seq, want.Path)
			}
		}
	}
	n := 0
	for i := range len(log) {
		ev, open := <-slow
		if !open {
			break
		}
		if ev.Seq != log[i].Seq {
			t.Fatalf("the slow subscriber got event %d, want %d", ev.Seq, log[i].Seq)
		}
		n++
	}
	if len(log) <= buf || n != buf {
		t.Errorf("the slow subscriber holds %d of %d events, want the first %d", n, len(log), buf)
	}
}

// The check that runs in every test (subscribers.check) sees a subscriber that is missed, and one
// that is handed another's event.
func TestTheCheckSeesAMissedSubscriber(t *testing.T) {
	s := newSubscribers()
	s.add("a/b", 1, make(chan schema.Event, 1))
	at, other := &schema.Event{Path: "a/b:c"}, &schema.Event{Path: "a/bc"}
	if w := s.check(at) + s.check(other); w != "" {
		t.Fatalf("nothing is wrong yet, and it says %s", w)
	}
	s.under["a/bc"] = s.under["a/b"]
	delete(s.under, "a/b")
	if s.check(at) == "" || s.check(other) == "" {
		t.Error("the subscriber is where it does not belong, and the check does not say so")
	}
}
