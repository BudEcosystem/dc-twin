package critic

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// The index over a run's events. Every rule, fault and count asks which events match a filter,
// and a run holds a million events of a few thousand shapes, so a filter is tried once per shape
// and its answer is kept as positions in History.Events, in order.

// shapeKey is everything matchEvent reads of an event except who made it and what a state changed
// to, which take too many values: events with one key pass the same filters.
type shapeKey struct {
	path, kind, from, canonical, class, field string
	status                                    int
	request, state                            bool
}

type shape struct {
	first int32  // an event of this shape
	dev   string // the device its path belongs to
}

type matched struct {
	shapes []int32
	at     []int32 // positions in History.Events
}

// filterKey is a filter as a map key: To may hold a value that is not comparable, and is
// compared as text by matchEvent anyway.
type filterKey struct {
	eventFilter
	hasTo bool
	to    string
}

// indexEvents reads every event once: its time, its shape, and whether sequence numbers and
// times only go forward (a wall clock may step back; positions then cannot be searched for).
func (h *History) indexEvents() {
	n := len(h.Events)
	h.times, h.shape = make([]time.Time, n), make([]int32, n)
	h.ordered, h.steady = true, true
	h.all.at = make([]int32, n)
	byKey := map[shapeKey]int32{}
	for i := range h.Events {
		e := &h.Events[i]
		h.times[i] = h.time(*e)
		if i > 0 {
			h.ordered = h.ordered && e.Seq > h.Events[i-1].Seq
			h.steady = h.steady && !h.times[i].Before(h.times[i-1])
		}
		k := shapeKey{path: e.Path, kind: e.Kind, from: e.Source.Class}
		if r := e.Request; r != nil {
			k.request, k.canonical, k.class, k.status = true, r.Canonical, r.Class, r.Status
		}
		if s := e.State; s != nil {
			k.state, k.field = true, s.Field
		}
		s, ok := byKey[k]
		if !ok {
			s = int32(len(h.shapes))
			byKey[k] = s
			h.shapes = append(h.shapes, shape{int32(i), h.DevicePath(e.Path)})
			h.all.shapes = append(h.all.shapes, s)
		}
		h.shape[i], h.all.at[i] = s, int32(i)
		if e.Kind == "observe" && e.Data["push"] == true {
			h.pushes = append(h.pushes, int32(i))
		}
	}
}

// matching is the positions of the events that pass a filter.
func (h *History) matching(f eventFilter) []int32 { return h.match(f).at }

func (h *History) match(f eventFilter) matched {
	k := filterKey{eventFilter: f, hasTo: f.To != nil}
	if k.hasTo {
		k.To, k.to = nil, fmt.Sprint(f.To)
	}
	if m, ok := h.matches[k]; ok {
		return m
	}
	from := h.all
	byShape, byEvent := f, eventFilter{Principal: f.Principal, To: f.To}
	byShape.Principal, byShape.To = "", nil
	if f.On != "" { // counts ask the same of one device after another: narrow what all of them share
		g := f
		g.On = ""
		from, byShape, byEvent = h.match(g), eventFilter{On: f.On}, eventFilter{}
	}
	var m matched
	yes := make([]bool, len(h.shapes))
	for _, s := range from.shapes {
		if h.matchEvent(byShape, h.Events[h.shapes[s].first]) {
			yes[s] = true
			m.shapes = append(m.shapes, s)
		}
	}
	each := byEvent != (eventFilter{})
	for _, i := range from.at {
		if yes[h.shape[i]] && (!each || h.matchEvent(byEvent, h.Events[i])) {
			m.at = append(m.at, i)
		}
	}
	h.matches[k] = m
	return m
}

// stackRequests are the requests fromStack accepts, of the classes given ("*" for any).
func (h *History) stackRequests(class string) []int32 {
	return h.matching(eventFilter{Kind: "request", From: "stack", Class: class})
}

// deviceAt is the device the event at a position is about.
func (h *History) deviceAt(i int32) string { return h.shapes[h.shape[i]].dev }

// seqFrom is the first position from start on whose event has at least this sequence number.
func (h *History) seqFrom(start int, seq uint64) int {
	return h.first(start, h.ordered, func(i int) bool { return h.Events[i].Seq >= seq })
}

// timeAfter is the first position from start on whose event is later than t.
func (h *History) timeAfter(start int, t time.Time) int {
	return h.first(start, h.steady, func(i int) bool { return h.times[i].After(t) })
}

// first is the first position from start on where is holds: searched for when is, once true,
// stays true, else walked to.
func (h *History) first(start int, stays bool, is func(i int) bool) int {
	if stays {
		return start + sort.Search(len(h.Events)-start, func(k int) bool { return is(start + k) })
	}
	for i := start; i < len(h.Events); i++ {
		if is(i) {
			return i
		}
	}
	return len(h.Events)
}

// span is the part of a list of positions in [from, to).
func span(at []int32, from, to int) []int32 {
	a, _ := slices.BinarySearch(at, int32(from))
	b, _ := slices.BinarySearch(at, int32(to))
	return at[a:max(a, b)]
}

// actions are the stack's requests in [from, to) that one of the patterns may match, by
// canonical and class alone.
func (h *History) actions(ps []schema.ActionPattern, from, to int) []int32 {
	var out []int32
	for _, a := range ps {
		f := eventFilter{Kind: "request", From: "stack", Canonical: a.Canonical, Class: a.Class}
		if f.Class == "" {
			f.Class = "*"
		}
		out = append(out, span(h.matching(f), from, to)...)
	}
	if len(ps) > 1 {
		slices.Sort(out)
		out = slices.Compact(out)
	}
	return out
}
