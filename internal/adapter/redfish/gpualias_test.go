package redfish

import (
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
)

// The first request to show a host's GPUs reads them from the model under its lock: the firmware
// among it changes when an update is activated (with -race a data race).
func TestTheGPUsAreReadUnderTheLock(t *testing.T) {
	tw := upLab(t, "redfish")
	a := tw.Adapter("redfish").(*Adapter)
	for _, d := range tw.Engine.M.Devices {
		b := a.bmcs[d.Path]
		if b == nil || d.State.Firmware["gpu"] == nil || b.generated() {
			continue
		}
		tw.Engine.Seed(d.Path, "stage a GPU firmware", func(d *model.Device) { d.State.Firmware["gpu"].Staged = "99.00" })
		n := 0
		var wg sync.WaitGroup
		wg.Go(func() { n = len(b.modelGPUs()) })
		time.Sleep(200 * time.Millisecond) // no lock is between the two but the engine's own
		tw.Engine.ActivateFirmware(d.Path, 0)
		wg.Wait()
		if n > 0 {
			return
		}
	}
	t.Skip("no BMC whose GPUs are the model's")
}
