package vm

import (
	"context"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A drive that changes in a burst larger than the subscription's buffer is looked at all the same.
func TestABurstHidesNoDrive(t *testing.T) {
	x, eng := splicedMachine(t)
	defer x.closeNICs()
	a := x.a
	const other = "site-1/hall-a/r02/server-01"
	y := &machine{a: a, path: other, run: t.TempDir(), dir: t.TempDir(), inst: x.inst}
	a.machines[other] = y
	a.order = append(a.order, other)
	for _, m := range []*machine{x, y} {
		if err := m.planDrives(eng.M.DeviceBy[m.path]); err != nil {
			t.Fatal(err)
		}
		if len(m.drives) == 0 {
			t.Fatalf("%s has no drives", m.path)
		}
	}
	src := schema.EventSource{Class: "test", Principal: "test"}
	holds := func(m *machine) string {
		m.driveMu.Lock()
		defer m.driveMu.Unlock()
		return m.drives[0].contents
	}
	set := func(m *machine, contents string) {
		if err := eng.SetDriveContents(m.drives[0].comp.Path, contents, src); err != nil {
			t.Fatal(err)
		}
	}
	seen := func(what string, m *machine, contents string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); holds(m) != contents; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the drive holds %q, want %q", what, holds(m), contents)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.wg.Add(1)
	go a.followDrives(ctx)
	defer func() { cancel(); a.wg.Wait() }()
	time.Sleep(200 * time.Millisecond) // until it has subscribed
	set(x, engine.ContentsData)
	seen("before the burst", x, engine.ContentsData)
	x.driveMu.Lock() // the follower waits on x's change for as long as this is held
	set(x, engine.ContentsErased)
	for i := 0; i < 1500; i++ {
		eng.Commit(schema.Event{Kind: "observe", Path: "elsewhere", Message: "burst"})
	}
	set(y, engine.ContentsErased)
	x.driveMu.Unlock()
	seen("in the burst", y, engine.ContentsErased)
}
