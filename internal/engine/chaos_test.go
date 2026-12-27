package engine

import (
	"math"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// Random faults arrive at the asked rate however the clock moves: in the wall clock's ticks, in an
// advance's steps of a second and of five, and in steps cut short by timers (each reset sets some).
func TestChaosHitsItsRateAtEveryStep(t *testing.T) {
	const fault, rate, hours = "generic/bmc/reset", 0.5, 12
	for _, tc := range []struct {
		step string
		run  func(*Engine) error
	}{
		{"500ms", func(e *Engine) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			for range hours * 7200 {
				e.now = e.now.Add(500 * time.Millisecond)
				e.runDue()
				e.chaos(500 * time.Millisecond)
			}
			return nil
		}},
		{"1s", func(e *Engine) error {
			for range hours * 6 {
				if err := e.Advance(10 * time.Minute); err != nil {
					return err
				}
			}
			return nil
		}},
		{"5s", func(e *Engine) error { return e.Advance(hours * time.Hour) }},
	} {
		t.Run(tc.step, func(t *testing.T) {
			t.Parallel()
			e := mixedHall(t)
			on, err := e.FaultTargets("**", fault)
			if err != nil {
				t.Fatal(err)
			}
			e.SetChaos(rate, []string{fault})
			if err := tc.run(e); err != nil {
				t.Fatal(err)
			}
			got := len(e.Events(0, func(ev schema.Event) bool { return ev.Kind == "fault" && ev.Source.Principal == "chaos" }))
			want := rate * hours * float64(len(on))
			if math.Abs(float64(got)-want) > 4*math.Sqrt(want) {
				t.Errorf("%d faults in %d h at %g per device-hour on %d devices, want about %.0f", got, hours, rate, len(on), want)
			}
			t.Logf("%d faults, asked for %.0f", got, want)
		})
	}
}

// One long step holds as many faults of each device as its time asks for, not one at most.
func TestALongStepHoldsSeveralFaultsOfADevice(t *testing.T) {
	const fault, rate, hours = "generic/bmc/reset", 1, 10
	e := virtualNVL(t)
	on, err := e.FaultTargets("**", fault)
	if err != nil {
		t.Fatal(err)
	}
	e.SetChaos(rate, []string{fault})
	e.mu.Lock()
	e.chaos(hours * time.Hour)
	e.mu.Unlock()
	per, all := map[string]int{}, 0
	for _, ev := range e.Events(0, func(ev schema.Event) bool { return ev.Kind == "fault" && ev.Source.Principal == "chaos" }) {
		per[ev.Path]++
		all++
	}
	if want := float64(rate * hours * len(on)); math.Abs(float64(all)-want) > 4*math.Sqrt(want) {
		t.Errorf("%d faults, want about %.0f", all, want)
	}
	for _, d := range on { // ten each on average: none at all has a chance of 1 in 20,000, over 30 less
		if per[d] == 0 || per[d] > 30 {
			t.Errorf("%s had %d faults, want about %d", d, per[d], rate*hours)
		}
	}
}

// However high a rate is asked for, a tick of the wall clock draws about one fault per device, the
// most it did before the rate held at every step: a tick ends, and the twin goes on.
func TestAnAbsurdChaosRateDoesNotStopTheTwin(t *testing.T) {
	const fault = "generic/bmc/reset"
	e := virtualNVL(t)
	on, err := e.FaultTargets("**", fault)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.SetChaos(1e300, []string{fault}); got != maxChaosRate {
		t.Errorf("rate %g in force, want %d", got, maxChaosRate)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.chaos(500 * time.Millisecond)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a tick has not ended after 30 s")
	}
	got := len(e.Events(0, func(ev schema.Event) bool { return ev.Kind == "fault" && ev.Source.Principal == "chaos" }))
	if want := float64(len(on)); math.Abs(float64(got)-want) > 5*math.Sqrt(want) {
		t.Errorf("%d faults in a tick on %d devices, want about one each", got, len(on))
	}
}
