package engine

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// healths are the health events committed after seq, as "path from>to".
func healths(e *Engine, seq uint64) (out []string) {
	for _, ev := range e.Events(seq, func(ev schema.Event) bool { return ev.Kind == "state" && ev.State.Field == "health" }) {
		out = append(out, ev.Path+" "+ev.State.From.(string)+">"+ev.State.To.(string))
	}
	return out
}

// A DPU is a device and a component of its host under one path, and so has one committed health.
// Whichever of the two a fault is on, that health changes once when the fault comes and once when it
// goes, on the ticks of either clock.
func TestADPUFaultChangesItsHealthOnce(t *testing.T) {
	const dpu = tray7 + "/bf3-0"
	clocks := map[string]func(*Engine){
		"virtual": func(e *Engine) { _ = e.Advance(time.Minute) },
		"wall": func(e *Engine) { // what Start's loop runs each half second
			for range 10 {
				e.mu.Lock()
				e.derive()
				e.mu.Unlock()
			}
		},
	}
	for clock, run := range clocks {
		for _, tc := range []struct {
			on       string
			inject   func(*Engine) error
			in, over []string
		}{
			{"the device", func(e *Engine) error {
				_, err := e.Inject(dpu, "nvidia/dpu/unresponsive", nil, "f", user)
				return err
			}, []string{dpu + " OK>Critical"}, []string{dpu + " Critical>OK"}},
			// no shipped fault targets a DPU as a component; a pack's may
			{"the component", func(e *Engine) error {
				c := e.componentByPath(dpu)
				f := &ActiveFault{ID: "f", Target: dpu, Device: c.Device, Component: c, Sets: map[string]any{},
					Spec: e.Reg.Faults["nvidia/dpu/unresponsive"].Spec}
				e.writeFaults(f, append(e.faults, f))
				e.applyEffects(f)
				return nil
			}, []string{dpu + " OK>Critical", tray7 + " OK>Critical"}, []string{dpu + " Critical>OK", tray7 + " Critical>OK"}},
		} {
			e := virtualNVL(t)
			run(e)
			check := func(when string, seq uint64, want []string) {
				t.Helper()
				if got := healths(e, seq); !slices.Equal(got, want) {
					t.Errorf("%s clock, a fault on %s: %s, %d health events, starting %q; want %q", clock, tc.on, when, len(got), got[:min(4, len(got))], want)
				}
			}
			seq := e.Seq()
			if err := tc.inject(e); err != nil {
				t.Fatal(err)
			}
			run(e)
			check("with it", seq, tc.in)
			seq = e.Seq()
			if _, err := e.Clear("f", "", user); err != nil {
				t.Fatal(err)
			}
			run(e)
			check("after it", seq, tc.over)
		}
	}
}

// Every fault of the catalogues, on a target of each kind it lands on: once what it moves has
// settled, no health changes any more, neither while it is active nor after it cleared.
func TestHealthSettlesUnderEveryFault(t *testing.T) {
	tried := map[string]bool{}
	for _, estate := range []string{"mixed-hall", "gb300-nvl72-rack", "storage-lab"} {
		e := newLockstep(t, "../../examples/estates/"+estate+".yaml", 0.02).marked
		quiet := func(what string) {
			t.Helper()
			_ = e.Advance(10 * time.Minute)
			seq := e.Seq()
			_ = e.Advance(time.Minute)
			if got := healths(e, seq); len(got) > 0 {
				t.Errorf("%s: %s: %d health events in a settled minute, starting %q", estate, what, len(got), got[:min(4, len(got))])
			}
		}
		for _, id := range slices.Sorted(maps.Keys(e.Reg.Faults)) {
			targets, err := e.FaultTargets(everything(e.Reg.Faults[id].Spec), id)
			if err != nil {
				continue // this estate has nothing it lands on
			}
			kinds := map[string]bool{}
			for _, on := range targets {
				kind := "" // a port or a storage system: one of them
				if d := e.M.DeviceBy[on]; d != nil {
					kind = d.ProfileName
				} else if c := e.componentByPath(on); c != nil {
					kind = c.Device.ProfileName + "/" + c.Kind
				}
				if kinds[kind] {
					continue
				}
				kinds[kind], tried[id] = true, true
				if _, err := e.Inject(on, id, nil, "f", user); err != nil {
					t.Fatal(err)
				}
				quiet(id + " on " + on)
				_, _ = e.Clear("f", "", user) // refused when it cleared by itself
				quiet(id + " on " + on + ", cleared")
			}
		}
	}
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	for id := range reg.Faults {
		if !tried[id] {
			t.Errorf("no target in these estates for %s: it was not tested", id)
		}
	}
}
