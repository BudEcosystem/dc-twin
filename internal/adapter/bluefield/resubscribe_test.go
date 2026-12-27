package bluefield

import (
	"context"
	"crypto/ecdsa"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// A burst larger than the subscription's buffer does not stop the fronts following their DPUs: a
// power-off and a BMC reboot in it, and after it, take effect.
func TestABurstDoesNotStopTheFronts(t *testing.T) {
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
	a.eng = eng
	f := &front{a: a, dev: eng.M.Devices[0], pendingMode: "NicMode", pendingKey: &ecdsa.PrivateKey{}}
	a.fronts[f.dev.Path] = f
	state := func(path, field, to string) {
		eng.Commit(schema.Event{Kind: "state", Path: path, State: &schema.EventState{Field: field, To: to}})
	}
	id, ch := eng.Subscribe(4096)
	for i := 0; i < 5000; i++ {
		state("elsewhere", "power", model.Off)
	}
	state(f.dev.Path, "power", model.Off)
	state(f.dev.Path, "bmc", "Unavailable")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.watch(ctx, id, ch)
	taken := func(what, mode string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			f.mu.Lock()
			ok := f.mode != nil && *f.mode == mode && f.pendingKey == nil
			f.mu.Unlock()
			if ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the staged mode or the BMC reboot did not take effect", what)
			}
		}
	}
	taken("in the burst", "NicMode")
	f.mu.Lock()
	f.pendingMode, f.pendingKey = "DpuMode", &ecdsa.PrivateKey{}
	f.mu.Unlock()
	state(f.dev.Path, "power", model.Off)
	state(f.dev.Path, "bmc", "Unavailable")
	taken("after the burst", "DpuMode")
}
