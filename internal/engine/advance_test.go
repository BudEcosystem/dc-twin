package engine

import (
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"maps"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// advanceEveryStep is Advance as it was when every step ran the whole tick: what Advance must equal.
func advanceEveryStep(e *Engine, d time.Duration) error {
	e.mu.Lock()
	target := e.now.Add(d)
	step := time.Second
	if d > 10*time.Minute {
		step = 5 * time.Second
	}
	for e.now.Before(target) {
		next := e.now.Add(step)
		if e.timers.Len() > 0 && e.timers[0].at.Before(next) {
			next = e.timers[0].at
		}
		if next.After(target) {
			next = target
		}
		if !next.After(e.now) {
			next = e.now.Add(time.Nanosecond)
		}
		dt := next.Sub(e.now)
		e.now = next
		e.runDue()
		e.tick(dt)
	}
	hooks := e.pendingHooks
	e.pendingHooks = nil
	e.mu.Unlock()
	for _, h := range hooks {
		h()
	}
	return nil
}

// newAdvanceLockstep runs an engine that advances as the twin does beside one that ticks at every
// step, and counts the roll-ups of each. Adapters act on what they see: a BMC coming up changes its
// host's load.
func newAdvanceLockstep(t *testing.T, estate string, timeScale float64) (l *lockstep, marked, full *int) {
	t.Helper()
	l, marked, full = newLockstep(t, estate, timeScale), new(int), new(int)
	l.advanceFull = advanceEveryStep
	l.marked.rolling = func() { *marked++ }
	l.full.rolling = func() { *full++; l.full.stale.everything() }
	for _, e := range []*Engine{l.marked, l.full} {
		e.AddHooks(Hooks{OnBMCUp: []func(*model.Device){func(d *model.Device) {
			_ = e.SetUtilisation(d.Path, float64(len(d.Path)%10)/10, schema.EventSource{Class: "adapter", Principal: "test"})
		}}})
	}
	return l, marked, full
}

// sameMachinery compares what lockstep.do does not: the generator, the timers, the batteries, the
// storage nodes' failovers, and every sensor's reading.
func (l *lockstep) sameMachinery(t *testing.T) {
	t.Helper()
	inside := func(e *Engine) []any {
		out := []any{e.now, e.rng, e.timerSeq, e.faultSeq, e.cancelled, e.storageDown, e.flowLost, e.chainLoad}
		for _, x := range e.timers {
			out = append(out, x.at, x.id, x.tag)
		}
		for _, n := range e.M.Power {
			out = append(out, n.Mode, n.Up, n.Charge, n.ChargeAt, n.DrainPerS)
		}
		for _, d := range e.M.Devices {
			out = append(out, e.sensorsLocked(d))
		}
		return out
	}
	if g, w := inside(l.marked), inside(l.full); !reflect.DeepEqual(g, w) {
		for i := range min(len(g), len(w)) {
			if !reflect.DeepEqual(g[i], w[i]) {
				t.Fatalf("after act %d, item %d is %v; ticking at every step %v", l.acts, i, g[i], w[i])
			}
		}
		t.Fatalf("after act %d: %d items; ticking at every step %d", l.acts, len(g), len(w))
	}
}

// wallClock is the loop of Start for a test: the clock moves by its 100 ms, with a tick at every
// fifth step. Between steps a stack polls, on both engines alike, which must hide no change.
type wallClock struct {
	at    time.Time
	steps int
	step  func(e *Engine, now time.Time, tick time.Duration) []func()
}

func (w *wallClock) run(e *Engine, d time.Duration) error {
	if w.at.IsZero() {
		w.at = e.now
	}
	for end := w.at.Add(d); w.at.Before(end); {
		w.at = w.at.Add(100 * time.Millisecond)
		w.steps++
		tick := time.Duration(0)
		if w.steps%5 == 0 {
			tick = 500 * time.Millisecond
		}
		for _, h := range w.step(e, w.at, tick) {
			h()
		}
		if w.steps%7 == 0 {
			d := e.M.Devices[w.steps%len(e.M.Devices)]
			e.LogRead(Request{Path: d.Path, Canonical: "health.read", Protocol: "redfish", Method: "GET"}, 200)
		}
	}
	return nil
}

// deriveEveryTick is clockStep as it was when every tick derived: what clockStep must equal.
func deriveEveryTick(e *Engine, now time.Time, tick time.Duration) []func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = now.UTC()
	e.runDue()
	if tick > 0 {
		e.tick(tick)
	}
	hooks := e.pendingHooks
	e.pendingHooks = nil
	return hooks
}

// The wall clock's ticks commit exactly what deriving at every one commits, at the same tick, and
// leave the same state: on every example estate, with each fault of the catalogues left active
// until everything has settled and then cleared, and with random acts, faults piling up, chaos on
// (seed 0) and off (seed 1), and reads logged all the while.
func TestTheWallClockEqualsDerivingAtEveryTick(t *testing.T) {
	estates, _ := filepath.Glob("../../examples/estates/*.yaml")
	if len(estates) == 0 {
		t.Fatal("no example estates")
	}
	for _, estate := range estates {
		t.Run(strings.TrimSuffix(filepath.Base(estate), ".yaml"), func(t *testing.T) {
			t.Parallel()
			l, marked, full := newAdvanceLockstep(t, estate, 0.02)
			l.marked.recheck = false // the other engine is the check
			l.advanceMarked = (&wallClock{step: (*Engine).clockStep}).run
			l.advanceFull = (&wallClock{step: deriveEveryTick}).run
			rng := rand.New(rand.NewSource(1))
			l.settle = func() time.Duration { return 6 * time.Second }
			l.everyFault(t)
			l.sameMachinery(t)
			l.settle = func() time.Duration { return time.Duration(rng.Intn(20000)) * time.Millisecond }
			for seed := range int64(2) {
				l.randomActs(t, seed, 40)
				l.sameMachinery(t)
			}
			// a drawn fault that moves sensors, which nothing but the next tick follows
			l.do(t, "chaos of every fault", func(e *Engine) error { e.SetChaos(1, slices.Sorted(maps.Keys(e.Reg.Faults))); return nil })
			for range 10 {
				l.advance(t, time.Minute)
				l.sameMachinery(t)
			}
			if *marked >= *full {
				t.Errorf("%d roll-ups, and %d deriving at every tick: nothing was skipped, so nothing was tested", *marked, *full)
			}
			t.Logf("%d acts, %d roll-ups, %d deriving at every tick", l.acts, *marked, *full)
		})
	}
}

// Work, not time: a quiet hour on the wall clock derives nothing, whoever reads, and anything that
// takes the lock for writing derives at the next tick. Before, each of an hour's 7,200 ticks did.
func TestAQuietWallClockDerivesNothing(t *testing.T) {
	e := mixedHall(t)
	e.recheck = false
	derived := 0
	e.rolling = func() { derived++ }
	clock := &wallClock{step: (*Engine).clockStep}
	hour := func() int {
		derived = 0
		_ = clock.run(e, time.Hour)
		return derived / 2 // a derive rolls up the devices, then the domains
	}
	hour() // the estate settles
	if n := hour(); n != 0 {
		t.Errorf("a quiet hour derived %d times", n)
	}
	e.SetChaos(1e-9, []string{"generic/bmc/reset"})
	if n := hour(); n != 1 {
		t.Errorf("an hour of chaos that hit nothing derived %d times, want once for asking for it", n)
	}
	e.Seed(e.M.Devices[0].Path, "test", func(*model.Device) {})
	derived = 0
	if _ = clock.run(e, 500*time.Millisecond); derived != 2 {
		t.Errorf("the first tick after a write rolled up %d times, want a derive's 2", derived)
	}
}

// In a test, a write the lock was not taken for stops at the first tick that would have missed it,
// here through a pointer to a plain field.
func TestASkippedTickIsRechecked(t *testing.T) {
	e := mixedHall(t)
	clock := &wallClock{step: (*Engine).clockStep}
	for range 60 {
		if _ = clock.run(e, time.Minute); e.quiet {
			break
		}
	}
	if !e.quiet {
		t.Fatal("the hall has not settled in an hour")
	}
	for _, d := range e.M.Devices {
		if d.IsHost() && d.State.Power == model.On {
			load := &d.State.Utilisation
			*load = 0.9 - *load/2
			break
		}
	}
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "sensor targets") {
			t.Errorf("the tick after an unmarked change of a host's load: %v", r)
		}
	}()
	_ = clock.run(e, time.Second)
}

// Advance commits exactly what ticking at every step commits, and leaves the same state, on every
// example estate: with each fault of the catalogues left active until everything has settled and
// then cleared, and with random acts between advances from a millisecond to half an hour, faults piling
// up, chaos on (seed 0) and off (seed 1). Behaviours run at a fiftieth of their time, so that some
// seconds settle most of them.
func TestAdvanceEqualsTickingAtEveryStep(t *testing.T) {
	estates, _ := filepath.Glob("../../examples/estates/*.yaml")
	if len(estates) == 0 {
		t.Fatal("no example estates")
	}
	for _, estate := range estates {
		t.Run(strings.TrimSuffix(filepath.Base(estate), ".yaml"), func(t *testing.T) {
			t.Parallel()
			l, marked, full := newAdvanceLockstep(t, estate, 0.02)
			rng := rand.New(rand.NewSource(1))
			l.settle = func() time.Duration { return 6 * time.Second }
			l.everyFault(t)
			l.sameMachinery(t)
			l.settle = func() time.Duration {
				switch rng.Intn(15) {
				case 0:
					return time.Duration(rng.Intn(1800)) * time.Second
				case 1, 2, 3, 4:
					return time.Duration(rng.Intn(60)) * time.Second
				}
				return 0
			}
			for seed := range int64(2) {
				l.randomActs(t, seed, 40)
				l.sameMachinery(t)
			}
			if *marked >= *full {
				t.Errorf("%d roll-ups, and %d ticking at every step: nothing was skipped, so nothing was tested", *marked, *full)
			}
			t.Logf("%d acts, %d roll-ups, %d ticking at every step", l.acts, *marked, *full)
		})
	}
}

// Everything that moves with the clock alone, one after another in one advance: the hall's battery
// drains, runs out and charges again, a loop without flow warms to its limit, the sensors cross
// their thresholds on the way, and storage nodes fail over. A battery's charge is given a threshold,
// which no shipped profile has; and at fifty times its duration, a loop warms by less in a step than
// what a sensor's target must move by to be followed.
func TestAdvanceFollowsWhatTheClockMoves(t *testing.T) {
	fast, slow := []time.Duration{10 * time.Second, 5 * time.Minute, 20 * time.Minute}, []time.Duration{5 * time.Minute, 12 * time.Hour}
	for _, tc := range []struct {
		estate    string
		timeScale float64
		advances  []time.Duration
	}{
		{"mixed-hall", 0.1, fast}, {"storage-lab", 0.1, fast}, {"gb300-nvl72-rack", 0.1, fast},
		{"gb300-nvl72-rack", 50, slow},
	} {
		t.Run(fmt.Sprint(tc.estate, "x", tc.timeScale), func(t *testing.T) {
			t.Parallel()
			l, marked, full := newAdvanceLockstep(t, "../../examples/estates/"+tc.estate+".yaml", tc.timeScale)
			half := 50.0
			for _, e := range []*Engine{l.marked, l.full} {
				for _, n := range e.M.Power {
					for i, s := range n.Device.Profile.Spec.Sensors {
						if s.Source == "ups-charge" {
							n.Device.Profile.Spec.Sensors[i].Warn = &half
						}
					}
				}
			}
			// the faults first: a sensor still moving from before would keep the steps full
			for _, id := range []string{"generic/thermal/cdu-flow-loss", "generic/storage-system/node-service-failure"} {
				ts, err := l.marked.FaultTargets("**", id)
				if err != nil {
					continue
				}
				var params map[string]any
				if len(l.marked.M.StorageSystems) > 0 {
					params = map[string]any{"node": l.marked.M.StorageSystems[0].Nodes[0].Path}
				}
				for _, d := range tc.advances {
					l.do(t, "inject "+id, func(e *Engine) error { _, err := e.Inject(ts[0], id, params, "f", user); return err })
					l.advance(t, d)
					l.do(t, "clear "+id, func(e *Engine) error { _, err := e.Clear("f", "", schema.EventSource{Class: "twin"}); return err })
					l.advance(t, d)
					l.sameMachinery(t)
				}
			}
			for _, d := range tc.advances {
				for _, up := range []bool{false, true} {
					for _, feed := range slices.Sorted(maps.Keys(l.marked.M.Feeds)) {
						l.do(t, fmt.Sprint("feed ", feed, up), func(e *Engine) error { return e.SetFeed(feed, up, user) })
					}
					l.advance(t, d)
					l.sameMachinery(t)
				}
			}
			t.Logf("%d acts, %d roll-ups, %d ticking at every step; events by field: %v", l.acts, *marked, *full, l.fields)
		})
	}
}

// However an hour is cut into advances, the same happens in it: each piece starts from a full
// step, whatever the one before left.
func TestAdvanceInPieces(t *testing.T) {
	run := func(pieces []time.Duration) *Engine {
		e := mixedHall(t)
		e.SetChaos(0.05, []string{"generic/bmc/reset"})
		if err := e.SetFeed(slices.Sorted(maps.Keys(e.M.Feeds))[0], false, user); err != nil {
			t.Fatal(err)
		}
		for _, d := range pieces {
			if err := e.Advance(d); err != nil {
				t.Fatal(err)
			}
		}
		return e
	}
	even := slices.Repeat([]time.Duration{10 * time.Minute}, 6) // steps of a second, as every piece's
	var uneven []time.Duration
	rng := rand.New(rand.NewSource(1))
	for left := 3600; left > 0; {
		n := min(left, 1+rng.Intn(400))
		uneven, left = append(uneven, time.Duration(n)*time.Second), left-n
	}
	a, b := run(even), run(uneven)
	x, y := a.Events(0, nil), b.Events(0, nil)
	if len(x) != len(y) || !reflect.DeepEqual(a.rng, b.rng) {
		t.Fatalf("%d events in even pieces, %d in uneven ones (or the generators differ)", len(x), len(y))
	}
	for i := range x {
		x[i].Wall, y[i].Wall = "", ""
		if !reflect.DeepEqual(x[i], y[i]) {
			t.Fatalf("event %+v in even pieces, %+v in uneven ones", x[i], y[i])
		}
	}
}

// Work, not time: a quiet day derives once, and one with a fault only while the fault's sensors
// move. Before, each of a day's 17,280 steps did.
func TestAQuietAdvanceDerivesOnce(t *testing.T) {
	e := mixedHall(t)
	derived := 0
	e.rolling = func() { derived++ }
	day := func() int {
		derived = 0
		if err := e.Advance(24 * time.Hour); err != nil {
			t.Fatal(err)
		}
		return derived / 2 // a derive rolls up the devices, then the domains
	}
	day() // the estate settles
	if n := day(); n != 1 {
		t.Errorf("a quiet day derived %d times", n)
	}
	e.SetChaos(1e-9, []string{"generic/bmc/reset"})
	if n := day(); n != 1 {
		t.Errorf("a day of chaos that hit nothing derived %d times", n)
	}
	host := ""
	for _, d := range e.M.Devices {
		if d.IsHost() {
			host = d.Path
		}
	}
	if err := e.SetUtilisation(host, 1, user); err != nil {
		t.Fatal(err)
	}
	if n := day(); n < 2 || n > 120 { // ten time constants of 30 s, in steps of 5 s, and some
		t.Errorf("a day after a load change derived %d times", n)
	}
}

// Nothing outside can change the state between two steps of an advance, which is what lets a step
// be skipped: whatever acts on an event it saw gets in before the first step or after the last.
func TestAnAdvanceIsOneHoldOfTheLock(t *testing.T) {
	e := mixedHall(t)
	e.SetChaos(0.05, []string{"generic/bmc/reset"})
	start := e.Now()
	id, events := e.Subscribe(10000)
	acted := make(chan time.Time, 10000)
	go func() {
		defer close(acted)
		for ev := range events {
			if ev.Kind == "fault" && ev.Source.Principal == "chaos" {
				_ = e.SetUtilisation(ev.Path, 0.5, user)
				acted <- e.Now()
			}
		}
	}()
	if err := e.Advance(6 * time.Hour); err != nil {
		t.Fatal(err)
	}
	end := e.Now()
	e.Unsubscribe(id)
	n := 0
	for at := range acted {
		if n++; !at.Equal(start) && !at.Equal(end) {
			t.Fatalf("an act got in at %s, inside the advance from %s to %s", at, start, end)
		}
	}
	if n == 0 {
		t.Fatal("no chaos fault to act on")
	}
}

// settled must look at everything derive reads of the clock. This walks the source from derive
// through every function of the package it can reach and fails when one that is not
// listed here reads the clock: if what it reads can change what derive does, settled must know.
func TestTheClockIsReadOnlyWhereSettledLooks(t *testing.T) {
	known := map[string]string{
		"valueAt":       "settled: a sensor on its way to its target",
		"flowLossC":     "settled: a loop warming",
		"chargeNow":     "settled: a battery draining or charging",
		"storageTick":   "settled: a node waiting to fail over",
		"updateAnchors": "stamps an anchor it changes",
		"settle":        "stamps a battery rearm changes",
		"after":         "a timer, and one that fires derives",
		"commit":        "stamps an event",
		"driveStatus":   "a drive's power-on hours, which no health depends on",
	}
	reads, calls := map[string]bool{}, map[string][]string{}
	files, _ := filepath.Glob("*.go")
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(gotoken.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			name := fd.Name.Name
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "after" {
						calls[name] = append(calls[name], "after")
						return false // what a timer does is not derive's
					}
					if fn, ok := n.Fun.(*ast.Ident); ok {
						calls[name] = append(calls[name], fn.Name)
					}
				case *ast.SelectorExpr:
					if on, ok := n.X.(*ast.Ident); ok && on.Name == "e" { // every method's name for the engine
						if n.Sel.Name == "now" {
							reads[name] = true
						}
						calls[name] = append(calls[name], n.Sel.Name)
					}
				}
				return true
			})
		}
	}
	reached, todo := map[string]bool{}, []string{"derive"}
	for len(todo) > 0 {
		fn := todo[0]
		todo = todo[1:]
		if !reached[fn] {
			reached[fn] = true
			todo = append(todo, calls[fn]...)
		}
	}
	for fn := range reads {
		if reached[fn] && known[fn] == "" {
			t.Errorf("derive reaches %s, which reads the clock: does settled know when that stops mattering?", fn)
		}
	}
	for fn := range known {
		if !reached[fn] || !reads[fn] {
			t.Errorf("%s is listed, but derive does not reach it or it does not read the clock", fn)
		}
	}
}
