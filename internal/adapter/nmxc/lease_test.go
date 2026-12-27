package nmxc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// leaser stands in for a dhcp adapter that started first: it gives every switch tray's BMC its
// first lease as soon as this adapter, starting after it, has started that tray's server.
type leaser struct{ given chan map[string]string }

var testLeaser = &leaser{}

func init() { twin.Register("leaser-test", func() adapter.Adapter { return testLeaser }) }

func (l *leaser) Name() string           { return "leaser-test" }
func (l *leaser) Stop() error            { return nil }
func (l *leaser) Report() adapter.Report { return adapter.Report{Adapter: l.Name()} }

func (l *leaser) Start(ctx context.Context, rt *adapter.Runtime) error {
	l.given = make(chan map[string]string, 1)
	var todo []*model.Device
	rt.Engine.Read(func(m *model.Model) {
		for _, d := range m.Devices {
			if len(twin.NVOSPorts(d)) > 0 {
				todo = append(todo, d)
			}
		}
	})
	go func() {
		given := map[string]string{}
		for len(given) < len(todo) && ctx.Err() == nil {
			routes := rt.Net.Routes()
			for i, d := range todo {
				if given[d.Path] == "" && routes[fmt.Sprintf("%s:%d", hostname(d), Port)] != "" {
					ip := fmt.Sprintf("10.99.0.%d", 1+i)
					rt.Engine.SetLease(d.Path, &model.Lease{IP: ip}, schema.EventSource{Class: "test", Principal: "test"})
					given[d.Path] = ip
				}
			}
		}
		l.given <- given
	}()
	return nil
}

// A switch tray whose BMC is given its address while the adapter starts, after that tray's own
// turn and before the subscription, answers NMX-C there.
func TestALeaseGivenWhileTheTraysStartIsRouted(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	protoOrSkip(t, reg)
	est, _, err := compile.LoadEstate(labEstate)
	if err != nil {
		t.Fatal(err)
	}
	tw, err := twin.UpEstate(est, labEstate, reg, twin.Options{Adapters: []string{"leaser-test", Name}, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer tw.Down()
	var given map[string]string
	select {
	case given = <-testLeaser.given:
	case <-time.After(15 * time.Second):
		t.Fatal("the trays did not start")
	}
	if len(given) == 0 {
		t.Fatal("no switch tray in the lab")
	}
	for p, ip := range given {
		waitFor(t, "NMX-C of "+p+" at "+ip, func() bool {
			return tw.Net.Routes()[fmt.Sprintf("%s:%d", ip, Port)] == tw.Net.Endpoint(p, "nmx-c")
		})
	}
}
