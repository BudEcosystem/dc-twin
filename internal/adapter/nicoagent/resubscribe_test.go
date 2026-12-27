package nicoagent

import (
	"context"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A burst larger than the subscription's buffer does not stop the stand-ins following their
// machines' power: one that goes off and one that is reset in the burst, and after it, do so. Of
// events that are lost, the machine's power as it is says what to do.
func TestABurstDoesNotStopTheStandIns(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/mixed-hall.yaml")
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: "x86_64"})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	a := New()
	a.rt = &adapter.Runtime{Engine: eng}
	boots := make(chan string, 16)
	add := func(d *model.Device) *machine {
		m := &machine{a: a, dev: d, path: d.Path, run: func(ctx context.Context, why string) { boots <- d.Path + " " + why; <-ctx.Done() }}
		a.machines[d.Path] = m
		return m
	}
	x, y := add(eng.M.Devices[0]), add(eng.M.Devices[1])
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); a.wg.Wait() }()
	booted := func(want string) {
		t.Helper()
		select {
		case got := <-boots:
			if got != want {
				t.Fatalf("booted %q, want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("not booted: %s", want)
		}
	}
	stopped := func(m *machine) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			m.mu.Lock()
			off := m.cancel == nil
			m.mu.Unlock()
			if off {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s runs on after its power-off", m.path)
			}
		}
	}
	state := func(path, field, to string) {
		eng.Commit(schema.Event{Kind: "state", Path: path, State: &schema.EventState{Field: field, To: to}})
	}
	x.boot(ctx, "initialState")
	booted(x.path + " initialState")
	id, ch := eng.Subscribe(8192)
	for i := 0; i < 9000; i++ {
		state("elsewhere", "power", model.Off)
	}
	state(x.path, "power", model.Off)
	state(y.path, "boot", "reset")
	a.wg.Add(1)
	go a.watch(ctx, id, ch)
	stopped(x)
	booted(y.path + " reset")
	state(y.path, "power", model.Off)
	state(x.path, "power", model.On)
	stopped(y)
	booted(x.path + " power on")

	// both are on in the model: x, which runs, is left alone, and y boots
	for _, m := range []*machine{x, y} {
		eng.Seed(m.path, "on", func(d *model.Device) { d.State.Power = model.On })
	}
	a.catchUp(ctx)
	booted(y.path + " power on")
	eng.Seed(x.path, "off", func(d *model.Device) { d.State.Power = model.Off })
	a.catchUp(ctx)
	stopped(x)
	if len(boots) != 0 {
		t.Errorf("booted again: %s", <-boots)
	}
}
