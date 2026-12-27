// Package engine is the single writer of the model (docs/spec/02-architecture.md — The engine):
// the clock, the committed event log, behaviours, the fault engine and derived state. Adapters
// translate protocol requests into engine requests and project committed state; they never
// change state themselves.
package engine

import (
	"container/heap"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/pack"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// Engine owns the model. Every mutation holds mu for writing; adapters read under Read.
type Engine struct {
	mu        stateLock
	quiet     bool // the last tick's derivation changed nothing, and time alone changes nothing (clockStep)
	recheck   bool // in tests: what a tick skips is derived all the same, and must change nothing (recheckTick)
	M         *model.Model
	Reg       *pack.Registry
	virtual   bool
	now       time.Time // virtual time; wall time when not virtual
	scale     float64
	timers    timerHeap
	timerSeq  uint64
	cancelled map[uint64]bool

	seq    uint64
	events []schema.Event // retained window
	retain int
	log    *eventLog // the committed log on disk, within its retention (eventlog.go)
	subs   subscribers
	subSeq int
	subMu  sync.Mutex

	faults   []*ActiveFault
	faultSeq int
	health   map[string]string // committed health per device and component path
	sensorSt map[string]string // committed threshold state per sensor
	anchors  map[string]anchor // first-order lag anchors (derived, never logged)
	domains  map[string]string
	flowLost map[string]time.Time
	stale    stale // what the next roll-up looks at (stale.go)
	// rolling, set by tests, runs before each roll-up takes its marks
	rolling func()
	// chainLoad is the load each UPS on battery was carrying when its drain was last set
	chainLoad map[string]float64

	rng        *rand.Rand
	chaosRate  float64
	chaosFault []string
	incidents  []schema.Event
	// nvram is where BMCs' kept state is saved once KeepNVRAM has run (nvram.go, D96)
	nvram      *nvramStore
	hooks      Hooks
	stop       chan struct{}
	started    time.Time
	transition map[string]uint64 // pending power transition timer per device
	// substrates carry out power requests for devices whose power is observed (D19).
	substrates map[string]Substrate
	// pendingHooks run after the write lock is released (adapter callbacks must not re-enter).
	pendingHooks []func()
	// fwTasks are the firmware update tasks each device's BMC is running; a BMC that goes down
	// aborts them (abortFirmwareTasks, D53).
	fwTasks map[string][]fwTask
	// storageDown is when each storage system node went down (storagesys.go).
	storageDown map[string]*storageNodeDown
	// console is what the console's polls are answered from (console.go).
	console consoleState
}

// Hooks let adapters react to behaviour without the engine knowing protocols.
type Hooks struct {
	// OnBoot is called (outside the lock) when a model host completes power-on with a boot
	// override or a network boot first in its order: the boot walker runs.
	OnBoot []func(d *model.Device, target string)
	// OnBMCUp is called when a BMC comes up (after AC returns or a BMC reset): DHCP restarts.
	OnBMCUp []func(d *model.Device)
}

type anchor struct {
	v0, target float64
	t0         time.Time
}

// New creates an engine over a compiled model. logPath may be empty.
func New(m *model.Model, reg *pack.Registry, logPath string) (*Engine, error) {
	e := &Engine{M: m, Reg: reg, virtual: m.Clock == "virtual", scale: m.Estate.Spec.TimeScale,
		cancelled: map[uint64]bool{}, retain: 200000, subs: newSubscribers(),
		health: map[string]string{}, sensorSt: map[string]string{}, anchors: map[string]anchor{},
		domains: map[string]string{}, flowLost: map[string]time.Time{}, rng: rand.New(rand.NewSource(m.Seed)),
		stop: make(chan struct{}), transition: map[string]uint64{}, fwTasks: map[string][]fwTask{},
		storageDown: map[string]*storageNodeDown{}, stale: newStale(m), recheck: testing.Testing()}
	if e.scale <= 0 {
		e.scale = 1
	}
	if e.virtual {
		e.now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	} else {
		e.now = time.Now().UTC()
	}
	e.started = e.now
	if logPath != "" {
		l, err := openEventLog(logPath, DefaultLogRetention)
		if err != nil {
			return nil, err
		}
		e.log = l
	}
	e.mu.Lock()
	e.commit(schema.Event{Kind: "twin", Source: schema.EventSource{Class: "twin", Principal: "engine"}, Path: m.Site,
		Message: fmt.Sprintf("estate %s up: %d devices, %d links, clock %s", m.Name, len(m.Devices), len(m.Links), m.Clock)})
	e.recomputePower(0)
	for _, d := range m.Devices {
		e.health[d.Path] = model.OK
		for _, c := range d.Components {
			e.health[c.Path] = model.OK
		}
	}
	e.stale.everything() // the healths above were set, not rolled up
	e.evalDomains(0)
	e.mu.Unlock()
	return e, nil
}

// Start runs the wall clock loop. Virtual estates advance only by Advance.
func (e *Engine) Start() {
	go e.nvramLoop()
	if e.virtual {
		return
	}
	go func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		lastTick := time.Now()
		for {
			select {
			case <-e.stop:
				return
			case now := <-t.C:
				var tick time.Duration
				if now.Sub(lastTick) >= 500*time.Millisecond {
					tick, lastTick = 500*time.Millisecond, now
				}
				for _, h := range e.clockStep(now, tick) {
					go h()
				}
			}
		}
	}()
}

// clockStep moves the wall clock to now and runs the timers that are due; when a tick is due too, it
// is one of tick (0: none is). It returns the hooks to run.
//
// Nearly every tick of an estate nothing happens to changes nothing, so a tick derives again only
// when it could: when anything took the lock for writing since the last derivation (stateLock), a
// timer fired, a chaos fault was drawn, or the last derivation changed something or left something
// moving with the clock (settled, as in Advance). Chaos draws at every tick, as if each derived.
func (e *Engine) clockStep(now time.Time, tick time.Duration) (hooks []func()) {
	e.mu.LockQuietly()
	defer e.mu.Unlock()
	e.now = now.UTC()
	if e.runDue() {
		e.mu.written = true
	}
	if tick > 0 {
		if e.mu.written || !e.quiet {
			seq := e.seq
			e.derive()
			e.quiet, e.mu.written = e.seq == seq && e.settled(), false
		} else if e.recheck {
			e.recheckTick()
		}
		if e.chaos(tick) {
			e.mu.written = true
		}
	}
	hooks, e.pendingHooks = e.pendingHooks, nil
	return hooks
}

// Stop ends the loop and flushes the log.
func (e *Engine) Stop() {
	select {
	case <-e.stop:
	default:
		close(e.stop)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.foldNVRAM() // the one file then holds everything, for an older dctwin too (D96)
	if e.log != nil {
		e.log.close()
		e.log = nil
	}
}

// SetLogRetention bounds the committed log on disk (D27), and applies the bounds at once to what
// an earlier run left in the state directory.
func (e *Engine) SetLogRetention(r LogRetention) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.log == nil {
		return
	}
	e.log.ret = r.withDefaults()
	e.logRemoved(e.log.prune())
}

// logRemoved commits the removal of log segments, so the log says what it no longer holds.
func (e *Engine) logRemoved(segs []string) {
	if len(segs) == 0 {
		return
	}
	r := e.log.ret
	e.commit(schema.Event{Kind: "twin", Source: schema.EventSource{Class: "twin", Principal: "engine"}, Path: e.M.Site,
		Message: fmt.Sprintf("event log retention: removed %d segment(s) (%s); the log keeps %d MiB and %s", len(segs), strings.Join(segs, ", "), r.MaxBytes>>20, r.MaxAge),
		Data:    map[string]any{"removed": segs}})
}

// AddHooks registers adapter hooks.
func (e *Engine) AddHooks(h Hooks) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hooks.OnBoot = append(e.hooks.OnBoot, h.OnBoot...)
	e.hooks.OnBMCUp = append(e.hooks.OnBMCUp, h.OnBMCUp...)
}

// Read runs f under the read lock.
func (e *Engine) Read(f func(m *model.Model)) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	f(e.M)
}

// Now is the engine clock.
func (e *Engine) Now() time.Time {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.now
}

func (e *Engine) nowLocked() time.Time { return e.now }

// Virtual reports whether the estate runs on the virtual clock.
func (e *Engine) Virtual() bool { return e.virtual }

// Scale is the behaviour time scale (spec.timeScale).
func (e *Engine) Scale() float64 { return e.scale }

// Started is when the engine came up.
func (e *Engine) Started() time.Time { return e.started }

// ---------------------------------------------------------------- timers

type timer struct {
	at  time.Time
	id  uint64
	fn  func()
	tag string
}

type timerHeap []*timer

func (h timerHeap) Len() int { return len(h) }
func (h timerHeap) Less(i, j int) bool {
	if h[i].at.Equal(h[j].at) {
		return h[i].id < h[j].id
	}
	return h[i].at.Before(h[j].at)
}
func (h timerHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *timerHeap) Push(x any)   { *h = append(*h, x.(*timer)) }
func (h *timerHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// after schedules fn (run under the write lock) after a behaviour duration, scaled.
func (e *Engine) after(d time.Duration, tag string, fn func()) uint64 {
	e.timerSeq++
	scaled := time.Duration(float64(d) * e.scale)
	heap.Push(&e.timers, &timer{at: e.now.Add(scaled), id: e.timerSeq, fn: fn, tag: tag})
	return e.timerSeq
}

func (e *Engine) cancel(id uint64) {
	if id != 0 {
		e.cancelled[id] = true
	}
}

// runDue runs the timers that are due, and reports whether any ran.
func (e *Engine) runDue() (ran bool) {
	for e.timers.Len() > 0 && !e.timers[0].at.After(e.now) {
		t := heap.Pop(&e.timers).(*timer)
		if e.cancelled[t.id] {
			delete(e.cancelled, t.id)
			continue
		}
		t.fn()
		ran = true
	}
	return ran
}

// Advance moves the virtual clock forward, running behaviours as they fall due. On a wall
// clock estate it is refused (D22).
//
// Nearly every step of a long advance changes nothing, so a step derives again only when it could.
// The write lock is held from the first step to the last: between two steps, only a timer that
// fired, a chaos fault, the derivation itself or the clock can have changed what is derived. The
// first step always derives, whatever happened before the lock was taken. Chaos draws at every
// step, for the time the step took, so the generator's sequence does not depend on which steps
// derive.
func (e *Engine) Advance(d time.Duration) error {
	if !e.virtual {
		return fmt.Errorf("clock advance: the estate runs on the wall clock (D22)")
	}
	e.mu.Lock()
	target := e.now.Add(d)
	step := time.Second
	if d > 10*time.Minute {
		step = 5 * time.Second
	}
	quiet := false // whether deriving again would change nothing (settled)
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
		if e.runDue() {
			quiet = false
		}
		if !quiet {
			seq := e.seq
			e.derive()
			quiet = e.seq == seq && next.Before(target) && e.settled()
		}
		if e.chaos(dt) {
			quiet = false
		}
	}
	hooks := e.pendingHooks
	e.pendingHooks = nil
	e.mu.Unlock()
	for _, h := range hooks {
		h()
	}
	return nil
}

// ---------------------------------------------------------------- events

// commit appends an event to the committed log; callers hold the write lock.
func (e *Engine) commit(ev schema.Event) uint64 {
	e.seq++
	ev.Seq = e.seq
	ev.T = e.now.Format(time.RFC3339Nano)
	ev.Wall = time.Now().UTC().Format(time.RFC3339Nano)
	ev.Data = redact(ev.Data)
	if ev.Request != nil && ev.Request.Class == "" {
		ev.Request.Class = schema.RequestClass(ev.Request.Canonical)
	}
	// LastEvents reads the window without the lock: never write to an event already in it
	e.events = append(e.events, ev)
	if len(e.events) > e.retain {
		e.events = append([]schema.Event{}, e.events[len(e.events)-e.retain/2:]...)
	}
	if e.log != nil {
		b, _ := json.Marshal(ev)
		if removed := e.log.write(b, ev.Seq, ev.Kind != "request"); len(removed) > 0 {
			defer e.logRemoved(removed)
		}
	}
	if ev.Kind == "twin" && ev.Severity == "incident" {
		e.incidents = append(e.incidents, ev)
	}
	e.subMu.Lock()
	e.subs.send(&e.events[len(e.events)-1])
	e.subMu.Unlock()
	return ev.Seq
}

var secretKeys = []string{"password", "token", "secret", "credential", "key"}

func redact(d map[string]any) map[string]any {
	if d == nil {
		return nil
	}
	out := make(map[string]any, len(d))
	for k, v := range d {
		lk := strings.ToLower(k)
		red := false
		for _, s := range secretKeys {
			if strings.Contains(lk, s) {
				red = true
			}
		}
		if red {
			out[k] = "[redacted]"
			continue
		}
		if m, ok := v.(map[string]any); ok {
			v = redact(m)
		}
		out[k] = v
	}
	return out
}

// Commit is the adapters' way to log an event they observed (a request, a lease); it runs
// under the write lock.
func (e *Engine) Commit(ev schema.Event) uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.commit(ev)
}

// Subscribe returns a channel of committed events from now on.
func (e *Engine) Subscribe(buf int) (int, <-chan schema.Event) {
	return e.SubscribeUnder("", buf)
}

// SubscribeUnder is Subscribe for the events at a path and under it: a device's, its components',
// its ports' and those of a device in it. It is for subscribers there are many of: a commit wakes
// everyone it hands an event to while it holds the engine's lock, and does not look at the others.
func (e *Engine) SubscribeUnder(path string, buf int) (int, <-chan schema.Event) {
	e.subMu.Lock()
	defer e.subMu.Unlock()
	ch := make(chan schema.Event, buf)
	return e.subscribe(path, ch), ch
}

// subscribe adds a subscriber; the caller holds subMu.
func (e *Engine) subscribe(path string, ch chan schema.Event) int {
	e.subSeq++
	e.subs.add(path, e.subSeq, ch)
	return e.subSeq
}

func (e *Engine) Unsubscribe(id int) {
	e.subMu.Lock()
	defer e.subMu.Unlock()
	e.subs.remove(id)
}

// Resubscribe is Subscribe for a subscriber the engine dropped for falling behind (its channel
// closed), last being the last event it handled: the channel holds what was committed since, and
// then carries on, so it handles every event in order and once. One further behind than buf gets
// the next buf events and is dropped again after them, so what waits for a slow one stays small.
// The events come from the retained window; if some have left it already, that is an incident in
// source's name and lost is true: the subscriber must look at the state as it is instead.
func (e *Engine) Resubscribe(source string, last uint64, buf int) (id int, events <-chan schema.Event, lost bool) {
	return e.ResubscribeUnder("", source, last, buf)
}

// ResubscribeUnder is Resubscribe for a subscriber of SubscribeUnder. It cannot tell whether an
// event that has left the window was under the path, and says that it was.
func (e *Engine) ResubscribeUnder(path, source string, last uint64, buf int) (id int, events <-chan schema.Event, lost bool) {
	e.mu.RLock() // no commit falls between the window and the subscription
	missed := e.events[sort.Search(len(e.events), func(i int) bool { return e.events[i].Seq > last }):]
	ch := make(chan schema.Event, 2*buf)
	more := false // whether it is further behind than buf
	for i := range missed {
		if !under(missed[i].Path, path) {
			continue
		}
		if more = len(ch) == buf; more {
			break
		}
		ch <- missed[i]
	}
	if more {
		close(ch)
	} else {
		e.subMu.Lock()
		id = e.subscribe(path, ch)
		e.subMu.Unlock()
	}
	e.mu.RUnlock()
	if len(missed) > 0 && missed[0].Seq > last+1 {
		lost = true
		e.Incident(source, fmt.Sprintf("fell behind the log: %d events it had not handled are no longer in memory", missed[0].Seq-last-1))
	}
	return id, ch, lost
}

// Events returns retained events with seq > since that pass the filter.
func (e *Engine) Events(since uint64, filter func(schema.Event) bool) []schema.Event {
	return e.LastEvents(since, 0, filter)
}

// LastEvents returns the newest limit (0: all) of the events Events returns, oldest first. It
// looks from the newest back and stops at the limit.
//
// The lock is held only to take the window, not while the filter runs over it, so a query does
// not hold up commits. That is safe because a committed event is never changed: commit writes
// only past the end of the window taken here, and trims by moving to a new array. The result is
// a copy, so the window taken is let go when the scan ends, however long the caller keeps it.
func (e *Engine) LastEvents(since uint64, limit int, filter func(schema.Event) bool) []schema.Event {
	e.mu.RLock()
	evs := e.events
	e.mu.RUnlock()
	evs = evs[sort.Search(len(evs), func(i int) bool { return evs[i].Seq > since }):]
	var out []schema.Event
	for i := len(evs) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		if filter == nil || filter(evs[i]) {
			out = append(out, evs[i])
		}
	}
	slices.Reverse(out)
	return out
}

// Seq is the last committed sequence number.
func (e *Engine) Seq() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.seq
}

// Incidents are the twin incidents committed so far.
func (e *Engine) Incidents() []schema.Event {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return append([]schema.Event{}, e.incidents...)
}

// Incident commits a twin incident (an adapter crash, a lagging projection).
func (e *Engine) Incident(source, msg string) {
	e.Commit(schema.Event{Kind: "twin", Severity: "incident", Source: schema.EventSource{Class: "twin", Principal: source}, Path: e.M.Site, Message: msg})
}

func (e *Engine) stateEvent(path, field string, from, to any, src schema.EventSource, cause uint64, sev string) uint64 {
	return e.commit(schema.Event{Kind: "state", Source: src, Path: path, State: &schema.EventState{Field: field, From: from, To: to}, Cause: cause, Severity: sev})
}

var behaviourSrc = schema.EventSource{Class: "behaviour", Principal: "engine"}

// ---------------------------------------------------------------- tick

// tick is one step of the clock, which took dt.
func (e *Engine) tick(dt time.Duration) {
	e.derive()
	e.chaos(dt)
}

// derive brings what is derived from the committed state and the clock up to now, and commits
// what changed.
func (e *Engine) derive() {
	e.updateAnchors()
	e.evalThresholds()
	e.stale.everything()
	e.rollup(0)
	e.evalDomains(0)
	e.tickChain()
	e.storageTick()
}

// settled reports whether time alone changes nothing that derive looks at: once a derive has
// committed nothing and this holds, it holds, and derive commits nothing, until something else
// changes. Whatever derive reads of the clock must be here
// (TestTheClockIsReadOnlyWhereSettledLooks holds the source to that).
func (e *Engine) settled() bool {
	for _, at := range e.flowLost {
		if e.flowLossC(at) < maxFlowLossC {
			return false // a loop without flow is warming
		}
	}
	for _, n := range e.M.Power {
		if c := e.chargeNow(n); n.DrainPerS > 0 && c > 0 || n.DrainPerS < 0 && c < 1 {
			return false // a battery is draining or charging
		}
	}
	for _, dn := range e.storageDown {
		if !dn.failover {
			return false // a storage node's objects are waiting to fail over
		}
	}
	for _, a := range e.anchors {
		if round(e.valueAt(a)) != round(a.target) {
			return false // a sensor is still on its way to its target
		}
	}
	return true
}

// maxChaosRate is one fault per device in each of the wall clock's half-second ticks. A step does
// all of its faults with the model locked, so without a limit a mistyped rate stops the twin.
const maxChaosRate = 7200

// SetChaos sets the random fault rate per device per hour (seeded, 08), at most maxChaosRate, and
// returns it.
func (e *Engine) SetChaos(rate float64, faults []string) float64 {
	rate = min(rate, maxChaosRate)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.chaosRate, e.chaosFault = rate, faults
	e.commit(schema.Event{Kind: "act", Source: schema.EventSource{Class: "user", Principal: "chaos"}, Path: e.M.Site,
		Message: fmt.Sprintf("chaos rate %.3g per device-hour", rate), Data: map[string]any{"rate": rate, "faults": faults}})
	return rate
}

// chaos injects the random faults of the last dt, and reports whether one was due. They arrive at
// the asked rate whatever the step: the gaps between the estate's faults are drawn from the
// exponential distribution, which has no memory, so each step may start a new gap, and a long one
// can hold several faults, also of one device.
func (e *Engine) chaos(dt time.Duration) (hit bool) {
	if e.chaosRate <= 0 || len(e.chaosFault) == 0 {
		return false
	}
	perHour := e.chaosRate * float64(len(e.M.Devices))
	for at := e.rng.ExpFloat64() / perHour; at < dt.Hours(); at += e.rng.ExpFloat64() / perHour {
		d := e.M.Devices[e.rng.Intn(len(e.M.Devices))]
		f := e.chaosFault[e.rng.Intn(len(e.chaosFault))]
		_, _ = e.injectLocked(d.Path, f, nil, "", schema.EventSource{Class: "twin", Principal: "chaos"}, 0)
		hit = true
	}
	return hit
}
