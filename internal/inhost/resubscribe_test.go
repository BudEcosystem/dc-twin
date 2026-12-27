package inhost

import (
	"context"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A burst larger than the subscription's buffer loses no fault's kernel-log line.
func TestABurstLosesNoKernelLine(t *testing.T) {
	a, g := agentOn(t, func(string) (string, int) { return "", 0 })
	e := a.rt.Engine
	drive := ""
	for _, c := range g.d.Components {
		if c.Kind == "drive" {
			drive = c.Path
		}
	}
	fault := func(id string) {
		e.Commit(schema.Event{Kind: "fault", Path: drive, Data: map[string]any{"fault": "generic/storage/read-only", "id": id}})
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.wg.Add(1)
	go a.watch(ctx)
	defer func() { cancel(); a.wg.Wait() }()
	written := func(want int) {
		t.Helper()
		n := 0
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			g.mu.Lock()
			n = g.written
			g.mu.Unlock()
			if n == want {
				return
			}
		}
		t.Fatalf("%d kernel-log lines written, want %d", n, want)
	}
	for n := 0; n == 0; time.Sleep(10 * time.Millisecond) { // until the watcher has subscribed
		fault("f0")
		g.mu.Lock()
		n = g.written
		g.mu.Unlock()
	}
	time.Sleep(100 * time.Millisecond) // the last of those is written
	g.mu.Lock()
	base := g.written
	// the watcher waits on the first fault for as long as g.mu is held
	fault("f1")
	for i := 0; i < 5000; i++ {
		e.Commit(schema.Event{Kind: "observe", Path: "elsewhere", Message: "burst"})
	}
	fault("f2")
	g.mu.Unlock()
	written(base + 2)
	fault("f3")
	written(base + 3)
}
