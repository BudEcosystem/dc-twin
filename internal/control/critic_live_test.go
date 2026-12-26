package control

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/critic"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// TestLiveJudgementsEqualOfflineOnes: a session judged again and again while requests and faults
// arrive gives, each time, the judgement of the log on disk up to the same event.
func TestLiveJudgementsEqualOfflineOnes(t *testing.T) {
	tw := upMixedHall(t)
	res, err := critic.Resolve("reference")
	if err != nil {
		t.Fatal(err)
	}
	eng := tw.Engine
	sess := critic.StartSession(tw, res, "live")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			src := schema.EventSource{Class: "stack", Principal: "admin", Address: "127.0.0.1:9"}
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
				tray := fmt.Sprintf("a01/compute-tray-%02d", 1+rng.Intn(9))
				ds, _ := eng.SelectDevices(tray)
				if len(ds) == 0 {
					t.Errorf("no %s", tray)
					return
				}
				id := fmt.Sprintf("w%d-%d", w, i)
				switch {
				case i%40 == 10:
					if _, err := eng.Inject(tray, "generic/bmc/unreachable", nil, id, src); err != nil {
						t.Error(err)
					}
				case i%40 == 30:
					eng.Clear(fmt.Sprintf("w%d-%d", w, i-20), "", src)
				default:
					c := []string{"inventory.read", "inventory.read", "power.off.force", "firmware.update.bmc", "session.create"}[rng.Intn(5)]
					eng.LogRead(engine.Request{Path: ds[0].Path, Canonical: c, Source: src, Protocol: "redfish", Method: "GET", Target: "/redfish/v1/" + c}, 200)
				}
			}
		}()
	}
	var live []*critic.Judgement
	for i := 0; i < 20; i++ {
		time.Sleep(20 * time.Millisecond)
		j, err := sess.Current()
		if err != nil {
			t.Fatal(err)
		}
		live = append(live, j)
	}
	close(stop)
	wg.Wait()
	last, err := sess.Stop()
	if err != nil {
		t.Fatal(err)
	}
	live = append(live, last)
	eng.FlushLog()
	log, err := critic.ReadLog(critic.StateDir(tw))
	if err != nil {
		t.Fatal(err)
	}
	evs := critic.EventsOfRun(log, sess.ID)
	for i, j := range live {
		n := 0
		for n < len(evs) && evs[n].Seq <= j.Run.EndSeq {
			n++
		}
		off, err := critic.Judge(evs[:n], res, critic.Options{Subject: "live"})
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(j)
		b, _ := json.Marshal(off)
		if string(a) != string(b) {
			t.Fatalf("judgement %d, of %d events: live\n%s\noffline\n%s", i, n, a, b)
		}
	}
	if len(last.Faults) == 0 || len(last.Violations) == 0 || live[0].Run.EndSeq == last.Run.EndSeq {
		t.Errorf("the session saw too little: %d faults, %d violations", len(last.Faults), len(last.Violations))
	}
	t.Logf("%d events, %d faults, %d violations", len(evs), len(last.Faults), len(last.Violations))
}
