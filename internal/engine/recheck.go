package engine

import (
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"
)

// recheckTick runs in tests only (New): a tick that skipped the derivation derives after all, which
// must change nothing. So every test that brings a twin up on the wall clock also looks for a write
// no tick was told of, whichever way it reached the state, and stops at it with what came of it.
func (e *Engine) recheckTick() {
	type node struct {
		mode  string
		up    bool
		drain float64
	}
	state := func() []any {
		nodes := []node{}
		for _, n := range e.M.Power {
			nodes = append(nodes, node{n.Mode, n.Up, n.DrainPerS})
		}
		down := map[string]storageNodeDown{}
		for path, d := range e.storageDown {
			down[path] = *d
		}
		return []any{"events", e.seq, "timers", e.timerSeq, "health", maps.Clone(e.health), "domains", maps.Clone(e.domains),
			"sensor states", maps.Clone(e.sensorSt), "sensor targets", maps.Clone(e.anchors), "loops without flow", maps.Clone(e.flowLost),
			"UPS loads", maps.Clone(e.chainLoad), "the power chain", nodes, "storage nodes down", down}
	}
	seq, was := e.seq, state()
	e.derive()
	is := state()
	var late []string
	for i := 0; i < len(is); i += 2 {
		if !reflect.DeepEqual(was[i+1], is[i+1]) {
			late = append(late, fmt.Sprint(is[i]))
		}
	}
	if late == nil {
		return
	}
	for _, ev := range e.events[max(0, len(e.events)-int(e.seq-seq)):] {
		late = append(late, fmt.Sprintf("%s %+v", ev.Path, ev.State))
	}
	panic(fmt.Sprintf("engine: at %s a tick was skipped that would have changed: %s. Something wrote the state without the lock for writing (stateLock).",
		e.now.Format(time.RFC3339), strings.Join(late, "; ")))
}
