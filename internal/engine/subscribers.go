package engine

import (
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// subscribers is the channels committed events go to, by the path whose events each gets ("":
// every event). It knows nothing of the engine; its caller holds Engine.subMu.
type subscribers struct {
	under map[string]map[int]chan schema.Event
	// paths is, in tests only, each subscriber's path: what check goes by
	paths map[int]string
}

func newSubscribers() subscribers {
	s := subscribers{under: map[string]map[int]chan schema.Event{}}
	if testing.Testing() {
		s.paths = map[int]string{}
	}
	return s
}

func (s *subscribers) add(path string, id int, ch chan schema.Event) {
	if s.under[path] == nil {
		s.under[path] = map[int]chan schema.Event{}
	}
	s.under[path][id] = ch
	if s.paths != nil {
		s.paths[id] = path
	}
}

// drop closes a subscriber's channel and forgets it.
func (s *subscribers) drop(path string, id int) {
	close(s.under[path][id])
	if delete(s.under[path], id); len(s.under[path]) == 0 {
		delete(s.under, path)
	}
	delete(s.paths, id)
}

func (s *subscribers) remove(id int) {
	for path, subs := range s.under {
		if _, ok := subs[id]; ok {
			s.drop(path, id)
			return
		}
	}
}

// way is the paths whose subscribers get an event at a path.
func (s *subscribers) way(path string) iter.Seq[string] {
	if len(s.under) == 1 && s.under[""] != nil {
		return upward("") // nobody asked for less than everything: nothing to look up on the way
	}
	return upward(path)
}

// send hands an event to the subscribers of its path and of each path that is under.
func (s *subscribers) send(ev *schema.Event) {
	if s.paths != nil {
		if wrong := s.check(ev); wrong != "" {
			// a panic here could be recovered (a server's handler does) and leave the lock held
			go panic(wrong)
			select {}
		}
	}
	for path := range s.way(ev.Path) {
		for id, ch := range s.under[path] {
			select {
			case ch <- *ev:
			default:
				// a subscriber that cannot keep up is dropped rather than slowing the engine
				s.drop(path, id)
			}
		}
	}
}

// check runs in tests only: it asks every subscriber whether an event is its, as each stream did
// for itself before there were paths to look up, and says what is wrong if send would hand the
// event to others, or to one twice; send then stops the test. So every test that commits an event
// also looks for a subscriber that is missed.
func (s *subscribers) check(ev *schema.Event) string {
	var found, want []int
	for path := range s.way(ev.Path) {
		for id := range s.under[path] {
			found = append(found, id)
		}
	}
	for id, p := range s.paths {
		if p == "" || ev.Path == p || strings.HasPrefix(ev.Path, p+"/") || strings.HasPrefix(ev.Path, p+":") {
			want = append(want, id)
		}
	}
	slices.Sort(found)
	slices.Sort(want)
	if slices.Equal(found, want) {
		return ""
	}
	return fmt.Sprintf("engine: event %d at %q goes to the subscribers %v, and is for %v, of %v", ev.Seq, ev.Path, found, want, s.paths)
}

// upward is a path, then each path it is under, and last "", which every path is under.
func upward(path string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i := len(path); i > 0; i-- {
			if (i == len(path) || path[i] == '/' || path[i] == ':') && !yield(path[:i]) {
				return
			}
		}
		yield("")
	}
}

// under is whether upward(path) comes by top.
func under(path, top string) bool {
	rest, ok := strings.CutPrefix(path, top)
	return ok && (top == "" || rest == "" || rest[0] == '/' || rest[0] == ':')
}
