package engine

import (
	"math/rand"
	"slices"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/compile"
)

// checkFaultsAt compares what is found for every device and component with a scan of every active
// fault, and returns how many faults are looked at to find it.
func checkFaultsAt(t *testing.T, e *Engine, when string) (looked int) {
	t.Helper()
	scan := func(on func(*ActiveFault) bool) (out []*ActiveFault) {
		for _, f := range e.faults {
			if on(f) {
				out = append(out, f)
			}
		}
		return out
	}
	for _, d := range e.M.Devices {
		looked += len(e.faultsNear(d))
		if got, want := e.faultsOn(d), scan(func(f *ActiveFault) bool {
			return f.Device == d && f.Component == nil && f.Port == nil && f.System == nil
		}); !slices.Equal(got, want) {
			t.Fatalf("%s: %d faults on %s, a scan finds %d", when, len(got), d.Path, len(want))
		}
		if got, want := e.faultsTouching(d), scan(func(f *ActiveFault) bool { return f.Device == d && f.System == nil }); !slices.Equal(got, want) {
			t.Fatalf("%s: %d faults touch %s, a scan finds %d", when, len(got), d.Path, len(want))
		}
		for _, c := range d.Components {
			if got, want := e.faultsOnComponent(c), scan(func(f *ActiveFault) bool { return f.Component == c }); !slices.Equal(got, want) {
				t.Fatalf("%s: %d faults on %s, a scan finds %d", when, len(got), c.Path, len(want))
			}
		}
	}
	return looked
}

// The faults found for a device or a component are those a scan of every active fault finds, in
// the same order, whatever was injected and cleared before, on devices, components, ports and
// storage systems, one at a time, in groups, with the faults a fault propagates, and by triggers.
func TestFaultsAtAreThoseAScanFinds(t *testing.T) {
	for _, estate := range []string{"mixed-hall", "lab-model", "storage-lab"} {
		t.Run(estate, func(t *testing.T) {
			e := exampleEngine(t, estate)
			r := rand.New(rand.NewSource(1))
			var ids []string
			for id := range e.Reg.Faults {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			on := map[string]int{}
			for step := range 400 {
				if len(e.faults) > 0 && r.Intn(5) < 2 {
					f := e.faults[r.Intn(len(e.faults))]
					if r.Intn(3) == 0 && f.Device.HasBMC() {
						_ = e.Power(Request{Path: f.Device.Path, Canonical: "power.cycle", Source: user}) // clears by trigger
					} else {
						_, _ = e.Clear(f.ID, "", user) // refused if it clears only by a trigger
					}
				} else {
					id := ids[r.Intn(len(ids))]
					ts, _ := e.FaultTargets("**", id)
					if e.Reg.Faults[id].Spec.Target.Port {
						ts, _ = e.FaultTargets("**:*", id)
					}
					if len(ts) == 0 {
						continue
					}
					if _, err := e.Inject(ts[r.Intn(len(ts))], id, nil, "", user); err != nil {
						t.Fatal(err)
					}
				}
				if len(e.faults) < 12 || step%10 == 0 {
					checkFaultsAt(t, e, "after some acts")
				}
				for _, f := range e.faults {
					switch {
					case f.System != nil:
						on["a storage system"]++
					case f.Port != nil:
						on["a port"]++
					case f.Component != nil:
						on["a component"]++
					default:
						on["a device"]++
					}
				}
			}
			t.Logf("%d faults are active, seen on %v", len(e.faults), on)
			if len(on) < 2 {
				t.Errorf("faults were seen only on %v", on)
			}
			for _, f := range slices.Clone(e.faults) {
				if len(e.faults) < 12 {
					checkFaultsAt(t, e, "while clearing")
				}
				e.mu.Lock()
				e.clearLocked(f, "test", user, 0)
				e.mu.Unlock()
			}
			if checkFaultsAt(t, e, "with every fault cleared"); len(e.faultsAt) != 0 {
				t.Errorf("faults are still kept for %d devices, all being cleared", len(e.faultsAt))
			}
		})
	}
}

// Work, not time: to find the faults of every device, each fault is looked at once. A scan for
// each looked at devices x faults, twice a second on a running clock.
func TestFindingEveryDevicesFaultsLooksAtEachOnce(t *testing.T) {
	e := exampleEngine(t, "mixed-hall")
	hung, err := e.FaultTargets("**", "generic/bmc/unreachable")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range hung {
		if _, err := e.Inject(p, "generic/bmc/unreachable", nil, "", user); err != nil {
			t.Fatal(err)
		}
	}
	if looked := checkFaultsAt(t, e, "with every BMC hung"); len(hung) < 100 || looked != len(e.faults) {
		t.Errorf("%d faults were looked at with %d active on %d devices, want each once", looked, len(e.faults), len(e.M.Devices))
	}
}

func exampleEngine(t *testing.T, estate string) *Engine {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../examples/estates/" + estate + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: compile.HostArch(), AllowTCG: true})
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	return e
}
