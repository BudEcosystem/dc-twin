package engine

import (
	"encoding/json"
	"sync"
	"testing"
)

// What the engine hands out is the caller's: the control API encodes it after the lock is let go,
// while the model goes on changing (with -race a data race on what is shared, and without it a
// "concurrent map" crash).
func TestWhatIsHandedOutIsNotTheModels(t *testing.T) {
	isolate := func(e *Engine) error { return e.Isolate(e.M.DeviceBy[tray7].RackOf().Path, "liquid", true, user) }
	const host1, host2 = "nqn.2014-08.org.nvmexpress:uuid:host-1", "nqn.2014-08.org.nvmexpress:uuid:host-2"
	r := Request{Path: labFS, Canonical: "storage.create", Source: stack, Protocol: "http"}
	mapped := func(t *testing.T) *Engine {
		e := storageLab(t)
		if _, err := e.CreateStorageVolume(r, VolumeCreate{Name: "db-1", CapacityBytes: 1 << 30}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.MapVolume(r, "db-1", host1, false); err != nil {
			t.Fatal(err)
		}
		return e
	}
	for _, c := range []struct {
		name   string
		lab    func(*testing.T) *Engine
		view   func(*Engine) (any, error)
		change func(*Engine) error
	}{
		{"the status, as a rack is isolated", virtualNVL, func(e *Engine) (any, error) { return e.Status(), nil }, isolate},
		{"the facility, as a rack is isolated", virtualNVL, func(e *Engine) (any, error) { return e.Facility(), nil }, isolate},
		{"a device, as a GPU counts an error", virtualNVL, func(e *Engine) (any, error) { return e.Select(tray7) },
			func(e *Engine) error {
				_, err := e.Inject(tray7+"/gpu-2", "nvidia/xid/xid-94", nil, "", user)
				return err
			}},
		{"a mapped volume, as a host is unmapped", mapped, func(e *Engine) (any, error) { return e.MapVolume(r, "db-1", host2, false) },
			func(e *Engine) error {
				_, err := e.MapVolume(r, "db-1", host1, true)
				return err
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := c.lab(t)
			v, err := c.view(e)
			if err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(v)
			var wg sync.WaitGroup
			wg.Go(func() {
				if err := c.change(e); err != nil {
					t.Error(err)
				}
			})
			_, _ = json.Marshal(v) // as the control API does, with the change under way
			wg.Wait()
			if after, _ := json.Marshal(v); string(after) != string(before) {
				t.Error("what was handed out changed with the model")
			}
		})
	}
}
