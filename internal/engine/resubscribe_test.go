package engine

import (
	"strings"
	"testing"
)

// A subscriber dropped for falling behind, time and again and while others commit, handles every
// event in order and once.
func TestResubscribeCarriesOnWhereTheSubscriberWas(t *testing.T) {
	e := mixedHall(t)
	const buf, total = 16, 20000
	first := e.Seq() + 1
	id, ch := e.Subscribe(buf)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < total; i++ {
			numbered(e, i)
		}
	}()
	<-done // the first subscription is dropped for certain
	go func() {
		for i := 0; i < total; i++ {
			numbered(e, i)
		}
	}()
	next, drops := first, 0
	for next < first+2*total {
		ev, ok := <-ch
		if !ok {
			var lost bool
			if id, ch, lost = e.Resubscribe("test", next-1, buf); lost {
				t.Fatal("events lost that are all in the window")
			}
			drops++
			continue
		}
		if ev.Seq != next {
			t.Fatalf("event %d after %d (%d drops)", ev.Seq, next-1, drops)
		}
		next++
	}
	if drops == 0 {
		t.Fatal("the subscriber was never dropped, so this tested nothing")
	}
	e.Unsubscribe(id)
	if _, open := <-ch; open {
		t.Error("the subscription outlives Unsubscribe")
	}
}

// Events that left the window before the subscriber could handle them are an incident, and it is
// told; it still gets every event that is left.
func TestResubscribeSaysWhatIsLost(t *testing.T) {
	e := mixedHall(t)
	e.retain = 100
	_, ch := e.Subscribe(4)
	for i := 0; i < 500; i++ {
		numbered(e, i)
	}
	last := uint64(0)
	for ev := range ch { // ends: dropped
		last = ev.Seq
	}
	oldest, before := e.OldestRetained(), len(e.Incidents())
	_, ch, lost := e.Resubscribe("test", last, 4)
	if !lost {
		t.Error("not told that events are lost")
	}
	inc := e.Incidents()
	if len(inc) != before+1 || inc[before].Source.Principal != "test" || !strings.Contains(inc[before].Message, "no longer in memory") {
		t.Errorf("incidents %+v, want one more, of the subscriber's", inc)
	}
	for next := oldest; next <= e.Seq(); {
		ev, ok := <-ch
		if !ok {
			if _, ch, lost = e.Resubscribe("test", next-1, 4); lost {
				t.Fatal("told of a loss twice")
			}
			continue
		}
		if ev.Seq != next {
			t.Fatalf("event %d, want %d", ev.Seq, next)
		}
		next++
	}
}
