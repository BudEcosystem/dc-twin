package storage

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// guests stands in for the inhost adapter: nodes that are set up and hold the volumes they are
// told to, but for one whose console never answers.
type guests struct {
	adapter.Adapter
	stuck string
	mu    sync.Mutex
	vols  map[string][]string // by node, "NAME NQN"
}

func (g *guests) Exec(ctx context.Context, path, script string) (string, int, error) {
	if path == g.stuck {
		<-ctx.Done()
		return "", 0, ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := ""
	for _, l := range strings.Split(script, "\n") {
		if f := strings.Fields(l); len(f) > 3 && f[1] == "vol" {
			g.vols[path] = append(g.vols[path], f[2]+" "+f[3])
		} else if len(f) > 1 && f[1] == "report" {
			for _, v := range g.vols[path] {
				name, nqn, _ := strings.Cut(v, " ")
				out += "vol " + name + " 0\nnqn " + nqn + "\n"
			}
			out += "up nfs\nup s3\nup nvme-tcp 10.50.0.21\n"
		}
	}
	return out, 0, nil
}

func (g *guests) holds(node string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.vols[node])
}

// A node serves a new volume when it is made, not at the next poll, and one that does not answer
// does not hold up the others.
func TestNodesAreServedApartAndAtOnce(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/storage-vm-system.yaml")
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
	nw, err := netsim.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	sys := res.Model.StorageSystems[0]
	const node = "site-1/hall-a/s01/node-02"
	g := &guests{stuck: "site-1/hall-a/s01/node-01", vols: map[string][]string{}}
	a := New()
	a.rt = &adapter.Runtime{Engine: eng, Net: nw, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Peer: func(string) adapter.Adapter { return g }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	d := newDatapath(&server{a: a, path: sys.Path}, sys)
	go func() { defer close(done); d.run(ctx) }()
	defer func() { cancel(); <-done }()

	want, begin := 0, time.Now()
	for i := range 12 {
		v, err := eng.CreateStorageVolume(engine.Request{Path: sys.Path, Source: schema.EventSource{Class: "user", Principal: "test"}},
			engine.VolumeCreate{Name: fmt.Sprintf("vol%d", i), CapacityBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if v.Home != node {
			continue
		}
		want++
		for g.holds(node) < want {
			if time.Since(begin) > 20*time.Second {
				t.Fatalf("%s holds %d of its %d volumes after %s", node, g.holds(node), want, time.Since(begin))
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if want < 3 {
		t.Fatalf("only %d volumes on %s", want, node)
	}
	// one after another, each would wait for a poll of its own
	if took := time.Since(begin); took > reconcileEvery {
		t.Errorf("%d volumes, one after another, took %s: they waited for the poll", want, took)
	}
}
