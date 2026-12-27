package engine

import (
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"io/fs"
	"maps"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// lockstep runs the same acts on two engines over one estate: one rolls up what is marked, as the
// twin does; in the other everything is marked before every roll-up, which is the full scan that
// ran before there were marks. After each act the two must have committed the same events, in the
// same order and with the same causes, and hold the same derived state.
type lockstep struct {
	marked, full *Engine
	seen         uint64
	acts         int
	// how each engine's clock moves, by default Advance, and how much longer than usual each advance is
	advanceMarked, advanceFull func(*Engine, time.Duration) error
	settle                     func() time.Duration
	fields                     map[string]int // the state events seen, by field
}

// newLockstep brings up both engines; a timeScale of 0 is the estate's own.
func newLockstep(t *testing.T, estate string, timeScale float64) *lockstep {
	t.Helper()
	up := func() *Engine {
		reg, err := compile.Registry()
		if err != nil {
			t.Fatal(err)
		}
		est, _, err := compile.LoadEstate(estate)
		if err != nil {
			t.Fatal(err)
		}
		// the virtual clock runs nothing real (D22)
		est.Spec.Clock, est.Spec.Stacks, est.Spec.Fidelity = "virtual", nil, schema.FidelitySpec{Default: "model"}
		if timeScale > 0 {
			est.Spec.TimeScale = timeScale
		}
		for i := range est.Spec.Fabrics {
			est.Spec.Fabrics[i].NOS, est.Spec.Fabrics[i].BringUp, est.Spec.Fabrics[i].Factory = "none", "", nil
		}
		for i := range est.Spec.StorageSystems {
			est.Spec.StorageSystems[i].Fidelity = "model"
		}
		var res *compile.Result
		for _, arch := range []string{"aarch64", "x86_64"} {
			if res, err = compile.Compile(est, reg, compile.Options{HostArch: arch}); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		e, err := New(res.Model, reg, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, dom := range e.M.Domains {
			if dom.Formation != "" {
				// a rule may read the rack's power too, though the shipped ones do not
				dom.Formation += " && rack.power.sourcesOn >= rack.power.minSources"
			}
		}
		e.stale.everything()
		return e
	}
	l := &lockstep{marked: up(), full: up(), fields: map[string]int{}, advanceMarked: (*Engine).Advance, advanceFull: (*Engine).Advance}
	l.full.rolling = l.full.stale.everything
	return l
}

func (l *lockstep) do(t *testing.T, what string, act func(e *Engine) error) {
	t.Helper()
	l.acts++
	a, b := act(l.marked), act(l.full)
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("act %d, %s: %v; with a full scan: %v", l.acts, what, a, b)
	}
	got, want := l.marked.Events(l.seen, nil), l.full.Events(l.seen, nil)
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) {
			t.Fatalf("act %d, %s: %d events; with a full scan %d", l.acts, what, len(got), len(want))
		}
		g, w := got[i], want[i]
		g.Wall, w.Wall = "", ""
		if !reflect.DeepEqual(g, w) {
			t.Fatalf("act %d, %s: event %+v (state %+v); with a full scan %+v (state %+v)", l.acts, what, g, g.State, w, w.State)
		}
		if g.State != nil {
			l.fields[g.State.Field]++
		}
	}
	l.seen = l.marked.Seq()
	if !maps.Equal(l.marked.health, l.full.health) || !maps.Equal(l.marked.domains, l.full.domains) ||
		!maps.Equal(l.marked.sensorSt, l.full.sensorSt) || !maps.Equal(l.marked.anchors, l.full.anchors) {
		t.Fatalf("act %d, %s: the derived state differs from a full scan's", l.acts, what)
	}
	if l.acts%50 == 0 {
		view := func(e *Engine) []any { return []any{e.Snapshot(), e.Domains(), e.Facility(), e.StorageSystems()} }
		if g, w := view(l.marked), view(l.full); !reflect.DeepEqual(g, w) {
			t.Fatalf("act %d, %s: the views differ from a full scan's", l.acts, what)
		}
	}
}

func (l *lockstep) advance(t *testing.T, d time.Duration) {
	t.Helper()
	if l.settle != nil {
		d += l.settle()
	}
	l.do(t, "the clock by "+d.String(), func(e *Engine) error {
		if e == l.full {
			return l.advanceFull(e, d)
		}
		return l.advanceMarked(e, d)
	})
}

// everything is a selector for whatever a fault lands on.
func everything(f *schema.FaultSpec) string {
	if f.Target.Port {
		return "**:*"
	}
	return "**"
}

// everyFault injects each fault of the catalogues on one target of each kind it lands on, and
// clears it.
func (l *lockstep) everyFault(t *testing.T) (injected map[string]bool) {
	t.Helper()
	injected = map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(l.marked.Reg.Faults)) {
		ref := l.marked.Reg.Faults[id]
		targets, err := l.marked.faultTargets(everything(ref.Spec), ref)
		if err != nil {
			continue // this estate has nothing it lands on
		}
		var params map[string]any
		if id == "generic/cabling/cable-swap" {
			params = map[string]any{"with": l.marked.M.Links[len(l.marked.M.Links)-1].ID}
		}
		kinds := map[string]bool{}
		for _, tg := range targets {
			kind := tg.d.ProfileName
			if tg.c != nil {
				kind += "/" + tg.c.Kind
			}
			if tg.p != nil {
				kind = "port/" + tg.p.Role
			}
			if kinds[kind] {
				continue
			}
			kinds[kind] = true
			l.do(t, "inject "+id+" on "+tg.path, func(e *Engine) error {
				_, err := e.Inject(tg.path, id, params, "one", user)
				if err == nil {
					injected[id] = true
				}
				return err
			})
			l.advance(t, 3*time.Second)
			l.do(t, "clear "+id+" on "+tg.path, func(e *Engine) error {
				_, err := e.Clear("one", "", schema.EventSource{Class: "twin", Principal: "test"})
				return err
			})
			l.advance(t, time.Second)
		}
	}
	return injected
}

// randomActs mixes every kind of act that can reach a device's health or a domain's state, with
// faults piling up and timers left running across acts.
func (l *lockstep) randomActs(t *testing.T, seed int64, n int) {
	t.Helper()
	m := l.marked.M
	rng := rand.New(rand.NewSource(seed))
	pick := func(s []string) string {
		if len(s) == 0 {
			return "none"
		}
		return s[rng.Intn(len(s))]
	}
	var hosts, powered, sources, comps, drives, links []string
	for _, d := range m.Devices {
		if d.IsHost() {
			hosts = append(hosts, d.Path)
		}
		if d.HasBMC() || l.marked.isSource(d) {
			powered = append(powered, d.Path)
		}
		if l.marked.isSource(d) {
			sources = append(sources, d.Path)
		}
		for _, c := range d.Components {
			comps = append(comps, c.Path)
			if c.Kind == "drive" {
				drives = append(drives, c.Path)
			}
		}
	}
	for _, x := range m.Links {
		links = append(links, x.ID)
	}
	feeds := slices.Sorted(maps.Keys(m.Feeds))
	targets := map[string][]string{}
	for id := range l.marked.Reg.Faults {
		if ts, err := l.marked.FaultTargets(everything(l.marked.Reg.Faults[id].Spec), id); err == nil && len(ts) > 0 {
			targets[id] = ts
		}
	}
	faults := slices.Sorted(maps.Keys(targets))
	observed := ""
	if len(hosts) > 1 {
		observed = hosts[1] // one host's power is observed, not owned
		l.do(t, "attach a substrate", func(e *Engine) error { return e.AttachSubstrate(observed, "test", &fakeSubstrate{}) })
	}
	observe := func(to string) {
		l.do(t, "observe "+to, func(e *Engine) error {
			return e.Observe(Observation{Path: observed, Observer: "test", Field: "power", To: to, Data: map[string]any{"reset": to == model.On}})
		})
	}
	for _, to := range []string{model.On, model.Off, model.On} {
		observe(to)
	}
	power := []string{"power.off.force", "power.on", "power.off.graceful", "power.restart", "power.restart.graceful", "power.cycle", "ac.cycle"}
	if seed%2 == 0 {
		l.do(t, "chaos", func(e *Engine) error {
			e.SetChaos(0.5, []string{"generic/bmc/reset", "generic/bmc/slow", "nvidia/dpu/unresponsive"})
			return nil
		})
	}
	for i := range n {
		req := func(path, canonical string) Request { return Request{Path: path, Canonical: canonical, Source: user} }
		switch k := rng.Intn(24); {
		case k < 7 && len(faults) > 0:
			id := pick(faults)
			on := pick(targets[id])
			if rng.Intn(4) == 0 {
				on += " " + pick(targets[id]) + " " + pick(targets[id])
			}
			l.do(t, "inject "+id+" on "+on, func(e *Engine) error {
				_, err := e.Inject(on, id, nil, fmt.Sprintf("i%d", i), user)
				return err
			})
		case k < 10 && len(l.marked.faults) > 0:
			n := rng.Intn(len(l.marked.faults))
			l.do(t, "clear "+l.marked.faults[n].Fault, func(e *Engine) error {
				_, err := e.Clear(e.faults[n].ID, "", user)
				return err
			})
		case k < 13:
			r := req(pick(powered), pick(power))
			l.do(t, r.Canonical+" "+r.Path, func(e *Engine) error { return e.Power(r) })
		case k == 13:
			r := req(pick(sources), pick(power))
			l.do(t, r.Canonical+" "+r.Path, func(e *Engine) error { return e.Power(r) })
		case k == 14:
			feed, up := pick(feeds), rng.Intn(3) > 0
			l.do(t, fmt.Sprint("feed ", feed, up), func(e *Engine) error { return e.SetFeed(feed, up, user) })
		case k == 15:
			rack, kind, on := m.Racks[rng.Intn(len(m.Racks))].Path, pick([]string{"electrical", "liquid"}), rng.Intn(2) > 0
			l.do(t, fmt.Sprint("isolate ", rack, kind, on), func(e *Engine) error { return e.Isolate(rack, kind, on, user) })
		case k == 16:
			observe(pick([]string{model.On, model.Off}))
		case k == 17:
			c := pick(comps)
			l.do(t, "replace "+c, func(e *Engine) error { return e.ReplaceComponent(c, user) })
			l.do(t, "reset "+c, func(e *Engine) error {
				return e.ResetComponent(req(c[:max(strings.LastIndex(c, "/"), 0)], "component.reset"), c)
			})
		case k == 18:
			c, act := pick(drives), pick([]string{"pull", "insert", "replace", "erase"})
			l.do(t, act+" "+c, func(e *Engine) error { _, err := e.DriveAct(c, act, user); return err })
		case k == 19:
			id, up := pick(links), rng.Intn(2) > 0
			l.do(t, fmt.Sprint("link ", id, up), func(e *Engine) error { return e.SetLink(id, up, user) })
		case k == 20:
			h := pick(hosts)
			l.do(t, "reseat "+h, func(e *Engine) error { return e.Reseat(h, user) })
		case k == 21:
			s, outlet, on := pick(sources), 1+rng.Intn(4), rng.Intn(2) > 0
			l.do(t, fmt.Sprint("outlet ", s, outlet, on), func(e *Engine) error {
				if d := e.M.DeviceBy[s]; d == nil || d.State.Outlets == nil {
					return nil
				}
				return e.SetOutlet(req(s, "outlet.set"), outlet, on)
			})
		case k == 22:
			b, u := pick(powered), rng.Float64()
			l.do(t, "bmc reset "+b, func(e *Engine) error { return e.ResetBMC(req(b, "bmc.reset")) })
			h := pick(hosts)
			l.do(t, "utilisation "+h, func(e *Engine) error { return e.SetUtilisation(h, u, user) })
		default:
			// firmware applies on a reset or a power-on, and clears faults when it does
			d := pick(powered)
			// (one component: several apply in map order, on the full scan too)
			comps := []string{pick(slices.Sorted(maps.Keys(m.DeviceBy[d].State.Firmware)))}
			l.do(t, "firmware "+d, func(e *Engine) error {
				_, err := e.UpdateFirmware(req(d, "firmware.update"), comps, "9.9.9")
				return err
			})
		}
		l.advance(t, time.Duration(rng.Intn(20000))*time.Millisecond)
	}
	l.advance(t, 15*time.Minute)
}

// Rolling up what is marked commits exactly what the full scan would, on every example estate:
// NVL72 and NVL36x2 racks on liquid loops, HGX and CPU servers of several vendors, UPSes and
// panels, storage systems. Between them every fault of the catalogues is injected.
func TestRollUpEqualsAFullScan(t *testing.T) {
	estates, _ := filepath.Glob("../../examples/estates/*.yaml")
	if len(estates) == 0 {
		t.Fatal("no example estates")
	}
	var mu sync.Mutex
	injected, fields := map[string]bool{}, map[string]int{}
	t.Run("estates", func(t *testing.T) {
		for _, estate := range estates {
			t.Run(strings.TrimSuffix(filepath.Base(estate), ".yaml"), func(t *testing.T) {
				t.Parallel()
				l := newLockstep(t, estate, 0)
				faults := l.everyFault(t)
				for seed := range int64(2) {
					l.randomActs(t, seed, 100)
				}
				mu.Lock()
				defer mu.Unlock()
				maps.Copy(injected, faults)
				for f, n := range l.fields {
					fields[f] += n
				}
			})
		}
	})
	if t.Failed() {
		return
	}
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	for id := range reg.Faults {
		if !injected[id] {
			t.Errorf("no example estate has a target for %s: it was not tested", id)
		}
	}
	for _, f := range []string{"health", "domain", "power", "ac", "mode"} {
		if fields[f] == 0 {
			t.Errorf("no %s event was compared", f)
		}
	}
	t.Logf("%d faults; events by field: %v", len(injected), fields)
}

// The state a roll-up reads is written only where the write marks: everything else goes through
// the write functions. A field written anywhere else fails here, with where.
func TestHealthInputsAreWrittenWhereTheyAreMarked(t *testing.T) {
	// field: the functions that may write it
	allowed := map[string][]string{
		"State.Power": {"writePower"}, "State.AC": {"writeAC"},
		"Mode": {"writeMode"}, "faults": {"writeFaults"},
		"Health": {"applyEffects", "storageView"}, "Sets": {"applyEffects"}, "sensorSt": {"evalThresholds"},
	}
	written := map[string]int{}
	check := func(fset *gotoken.FileSet, inEngine bool, fn string, x ast.Expr) {
		if ix, ok := x.(*ast.IndexExpr); ok {
			x = ix.X // m[k] = v writes m
		}
		sel, ok := x.(*ast.SelectorExpr)
		if !ok {
			return
		}
		field := sel.Sel.Name
		if field == "Power" || field == "AC" {
			on, isSel := sel.X.(*ast.SelectorExpr)
			if !inEngine && (!isSel || on.Sel.Name != "State") {
				return // another package's own Power
			}
			field = "State." + field
		} else if !inEngine {
			return // engine-private, or another package's own field of that name
		}
		fns, ok := allowed[field]
		if !ok {
			return
		}
		written[field]++
		if !slices.Contains(fns, fn) {
			t.Errorf("%s: %s writes %s, which only %v may: a roll-up would not know to look", fset.Position(x.Pos()), fn, field, fns)
		}
	}
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
			// the compiler builds the model before there is an engine
			if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "internal/compile/") {
				return err
			}
			fset := gotoken.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			inEngine := strings.Contains(path, "internal/engine/")
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.AssignStmt:
						for _, x := range n.Lhs {
							check(fset, inEngine, fd.Name.Name, x)
						}
					case *ast.UnaryExpr:
						if n.Op == gotoken.AND {
							check(fset, inEngine, fd.Name.Name, n.X) // a pointer to it could be written through
						}
					case *ast.CallExpr:
						if id, ok := n.Fun.(*ast.Ident); ok && (id.Name == "delete" || id.Name == "clear") && len(n.Args) > 0 {
							check(fset, inEngine, fd.Name.Name, n.Args[0])
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for field := range allowed {
		if written[field] == 0 {
			t.Errorf("no write of %s found: this test no longer looks for the right thing", field)
		}
	}
}

// Each write marks what it wrote by itself, whatever else the act around it writes.
func TestEveryWriteMarks(t *testing.T) {
	e := mixedHall(t)
	d := e.M.DeviceBy["site-1/hall-b/a01/compute-tray-01"]
	n := e.M.Power[0]
	f := &ActiveFault{Device: d, Spec: &schema.FaultSpec{Effects: []map[string]any{{"set": map[string]any{"health": "Critical"}}}}, Sets: map[string]any{}}
	for _, w := range []struct {
		what  string
		on    *model.Device
		write func()
	}{
		{"power", d, func() { e.writePower(d, model.Off) }},
		{"input power", d, func() { e.writeAC(d, false) }},
		{"a chain node's mode", n.Device, func() { e.writeMode(n, "fault") }},
		{"the active faults", d, func() { e.writeFaults(f, append(e.faults, f)) }},
		{"a fault's effect", d, func() { e.applyEffects(f) }},
		{"a seed", d, func() { e.Seed(d.Path, "test", func(*model.Device) {}) }},
	} {
		takeStale(&e.stale.devices, e.M.Devices)
		takeStale(&e.stale.domains, e.M.Domains)
		w.write()
		if !slices.Contains(takeStale(&e.stale.devices, e.M.Devices), w.on) {
			t.Errorf("writing %s of %s did not mark it", w.what, w.on.Path)
		}
		doms := takeStale(&e.stale.domains, e.M.Domains)
		if r := w.on.RackOf(); r != nil {
			for _, dom := range r.Domains {
				if !slices.Contains(doms, dom) {
					t.Errorf("writing %s of %s did not mark its rack's %s", w.what, w.on.Path, dom.Path)
				}
			}
		}
	}
}

// Work, not time: what a power event looks at does not grow with the estate. Before, each of a
// site's hosts powering on or off scanned every device and every domain.
func TestAPowerEventRollsUpOnlyItsOwnRack(t *testing.T) {
	e := mixedHall(t)
	_ = e.Advance(time.Second) // the first roll-up looks at everything
	e.rollup(0)
	devices, domains, rollups := 0, 0, 0
	e.rolling = func() {
		devices, domains, rollups = max(devices, len(e.stale.devices.list)), max(domains, len(e.stale.domains.list)), rollups+1
	}
	for _, d := range e.M.Devices {
		if !d.IsHost() || d.Parent != nil {
			continue
		}
		inRack := 0
		for _, dom := range e.M.Domains {
			if slices.Contains(dom.Racks, d.Rack) {
				inRack++
			}
		}
		devices, domains, rollups = 0, 0, 0
		if err := e.Power(Request{Path: d.Path, Canonical: "power.off.force", Source: user}); err != nil {
			t.Fatal(err)
		}
		own := 1 + len(d.Children)
		if rollups == 0 || devices > own || domains > inRack {
			t.Fatalf("%s off: %d roll-ups looked at up to %d devices and %d domains; it has %d devices and its rack %d domains (the estate: %d and %d)",
				d.Path, rollups, devices, domains, own, inRack, len(e.M.Devices), len(e.M.Domains))
		}
	}
}

// The tick rolls up the whole estate, so a change nothing marked is committed late, not lost.
func TestTheTickFindsAnUnmarkedChange(t *testing.T) {
	e := virtualNVL(t)
	if _, err := e.Inject(tray7, "generic/bmc/slow", nil, "f", user); err != nil {
		t.Fatal(err)
	}
	e.faults[0].Health = model.Critical // behind the engine's back
	e.rollup(0)
	if h := e.health[tray7]; h == model.Critical {
		t.Fatal("the change was meant to go unmarked")
	}
	e.Advance(time.Second)
	if h := e.health[tray7]; h != model.Critical {
		t.Fatalf("after a tick the committed health is %s", h)
	}
}
