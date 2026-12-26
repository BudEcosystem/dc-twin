package engine

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/expr"
	"github.com/BudEcosystem/dc-twin/internal/model"
)

// uncommittedHealth and uncommittedDomains are what a scan of the whole estate would commit: every
// device (or component of it) and domain whose state now differs from the committed one. They are
// the simple computation the roll-up's marks (stale.go) are held against, so they use none of them.
func uncommittedHealth(e *Engine) map[*model.Device]string {
	devices := map[*model.Device]string{}
	differs := func(path, now string) bool {
		prev := e.health[path]
		return prev != now && !(prev == "" && now == model.OK)
	}
	for _, d := range e.M.Devices {
		for _, c := range d.Components {
			h := model.OK
			for _, f := range e.faultsOnComponent(c) {
				h = model.WorstHealth(h, f.Health)
			}
			if differs(c.Path, h) {
				devices[d] = c.Path + " is " + h
			}
		}
		if h := e.deviceHealth(d); differs(d.Path, h) {
			devices[d] = d.Path + " is " + h
		}
	}
	return devices
}

func uncommittedDomains(e *Engine) map[*model.Domain]string {
	domains := map[*model.Domain]string{}
	for _, dom := range e.M.Domains {
		st := "formed"
		if dom.Formation != "" {
			env := e.rackEnv(dom.Racks[0])
			if len(dom.Racks) > 1 {
				devs := []any{}
				for _, r := range dom.Racks {
					for _, d := range r.Devices {
						devs = append(devs, e.deviceMini(d))
					}
				}
				env["devices"] = devs
			}
			if ok, err := expr.Bool(expr.EnvRack, dom.Formation, map[string]any{"rack": env}, nil); err != nil || !ok {
				st = "unformed"
			}
		}
		if st == "formed" {
			for _, m := range dom.Members {
				if c := e.componentByPath(m); c != nil && (e.componentHealth(c) == model.Critical || c.Device.State.Power != model.On) {
					st = "degraded"
					break
				}
			}
		}
		if e.domains[dom.Path] != st {
			domains[dom] = dom.Path + " is " + st
		}
	}
	return domains
}

// Every roll-up, including the ones nested inside an act, looks at everything a scan of the whole
// estate would have found changed. The roll-up commits in the estate's order, so its events are
// then the scan's: the same ones, in the same order, with the same causes.
func TestRollUpMissesNothingAFullScanFinds(t *testing.T) {
	for name, up := range map[string]func(*testing.T) *Engine{"nvl72": virtualNVL, "mixed-hall": mixedHall, "storage-lab": storageLab} {
		t.Run(name, func(t *testing.T) {
			e := up(t)
			for _, dom := range e.M.Domains {
				if dom.Formation != "" {
					// a rule may read the rack's power too, though the shipped ones do not
					dom.Formation += " && rack.power.sourcesOn >= rack.power.minSources"
				}
			}
			e.stale.everything()
			_ = e.Advance(time.Second)
			rng := rand.New(rand.NewSource(7))
			act, healths, states := "", 0, 0
			e.rolling = func(devices []*model.Device, domains []*model.Domain) {
				// (a roll-up of everything, the tick's, is the full scan itself)
				if devices != nil && len(devices) < len(e.M.Devices) {
					want := uncommittedHealth(e)
					healths += len(want)
					for _, d := range devices {
						delete(want, d)
					}
					for _, what := range want {
						t.Errorf("%s: a roll-up missed that %s", act, what)
					}
				}
				if domains != nil {
					want := uncommittedDomains(e)
					states += len(want)
					for _, dom := range domains {
						delete(want, dom)
					}
					for _, what := range want {
						t.Errorf("%s: a roll-up missed that %s", act, what)
					}
				}
			}

			var hosts, powered, comps, drives, links []string
			for _, d := range e.M.Devices {
				if d.IsHost() {
					hosts = append(hosts, d.Path)
				}
				if d.HasBMC() || e.isSource(d) {
					powered = append(powered, d.Path)
				}
				for _, c := range d.Components {
					comps = append(comps, c.Path)
					if c.Kind == "drive" {
						drives = append(drives, c.Path)
					}
				}
			}
			for _, l := range e.M.Links {
				links = append(links, l.ID)
			}
			// one host's power is observed, not owned
			observed := hosts[1]
			act = "attach a substrate"
			if err := e.AttachSubstrate(observed, "test", &fakeSubstrate{}); err != nil {
				t.Fatal(err)
			}
			for _, to := range []string{model.On, model.Off, model.On} {
				act = "observe " + observed + " " + to
				if err := e.Observe(Observation{Path: observed, Observer: "test", Field: "power", To: to}); err != nil {
					t.Fatal(err)
				}
			}
			targets := map[string][]string{}
			var faults []string
			for id := range e.Reg.Faults {
				if ts, err := e.FaultTargets("**", id); err == nil && len(ts) > 0 {
					targets[id] = ts
					faults = append(faults, id)
				}
			}
			sort.Strings(faults)
			pick := func(s []string) string { return s[rng.Intn(len(s))] }
			power := []string{"power.off.force", "power.on", "power.off.graceful", "power.restart", "power.cycle", "ac.cycle"}
			for i := range 300 {
				switch k := rng.Intn(20); {
				case k < 7:
					id := pick(faults)
					target := pick(targets[id])
					act = "inject " + id + " on " + target
					_, _ = e.Inject(target, id, nil, fmt.Sprintf("i%d", i), user)
				case k < 10 && len(e.faults) > 0:
					f := e.faults[rng.Intn(len(e.faults))]
					act = "clear " + f.Fault + " on " + f.Target
					_, _ = e.Clear(f.ID, "", user)
				case k < 14:
					r := Request{Path: pick(powered), Canonical: pick(power), Source: user}
					act = r.Canonical + " " + r.Path
					_ = e.Power(r)
				case k == 14:
					feed, up := pick([]string{"A", "B"}), rng.Intn(3) > 0
					act = fmt.Sprintf("feed %s up=%v", feed, up)
					_ = e.SetFeed(feed, up, user)
				case k == 15:
					r, on := e.M.Racks[rng.Intn(len(e.M.Racks))].Path, rng.Intn(2) > 0
					act = fmt.Sprintf("isolate %s %v", r, on)
					_ = e.Isolate(r, "electrical", on, user)
				case k == 16:
					to := pick([]string{model.On, model.Off})
					act = "observe " + observed + " " + to
					_ = e.Observe(Observation{Path: observed, Observer: "test", Field: "power", To: to})
				case k == 17:
					c := pick(comps)
					act = "replace " + c
					_ = e.ReplaceComponent(c, user)
				case k == 18 && len(drives) > 0:
					c := pick(drives)
					act = "pull or insert " + c
					if e.PullDrive(c, user); rng.Intn(2) > 0 {
						_ = e.InsertDrive(c, user)
					}
				default:
					act = "link or reseat"
					_ = e.SetLink(pick(links), rng.Intn(2) > 0, user)
					_ = e.Reseat(pick(hosts), user)
				}
				if e.virtual {
					act += ", then the clock"
					_ = e.Advance(time.Duration(rng.Intn(20)) * time.Second)
				}
				if t.Failed() {
					return
				}
			}
			if healths == 0 || states == 0 {
				t.Fatalf("the acts changed %d healths and %d domain states: nothing was tested", healths, states)
			}
			t.Logf("%d health and %d domain changes", healths, states)
		})
	}
}

// Work, not time: what a power event looks at does not grow with the estate. Before, each of a
// site's hosts powering on or off scanned every device and every domain.
func TestAPowerEventRollsUpOnlyItsOwnRack(t *testing.T) {
	e := mixedHall(t)
	_ = e.Advance(time.Second) // the first roll-up looks at everything
	devices, domains, rollups := 0, 0, 0
	e.rolling = func(ds []*model.Device, doms []*model.Domain) {
		devices, domains, rollups = devices+len(ds), domains+len(doms), rollups+1
	}
	for _, d := range e.M.Devices {
		if !d.IsHost() || d.Parent != nil {
			continue
		}
		inRack := 0
		for _, dom := range e.M.Domains {
			for _, r := range dom.Racks {
				if r == d.Rack {
					inRack++
				}
			}
		}
		devices, domains, rollups = 0, 0, 0
		if err := e.Power(Request{Path: d.Path, Canonical: "power.off.force", Source: user}); err != nil {
			t.Fatal(err)
		}
		own := 1 + len(d.Children)
		if rollups == 0 || devices > rollups*own || domains > rollups*inRack {
			t.Fatalf("%s off: %d roll-ups looked at %d devices and %d domains; it has %d devices and its rack %d domains (the estate: %d and %d)",
				d.Path, rollups, devices, domains, own, inRack, len(e.M.Devices), len(e.M.Domains))
		}
	}
}

// The tick rolls up the whole estate, so a change nothing marked is committed late, not lost.
func TestTheTickFindsAnUnmarkedChange(t *testing.T) {
	e := virtualNVL(t)
	if _, err := e.Inject(tray7, "generic/bmc/slow", nil, "f", user); err != nil {
		t.Fatal(err)
	}
	e.faults[0].Health = model.Critical // behind the engine's back
	e.rollup(0)
	if h := e.health[tray7]; h == model.Critical {
		t.Fatal("the change was meant to go unmarked")
	}
	e.Advance(time.Second)
	if h := e.health[tray7]; h != model.Critical {
		t.Fatalf("after a tick the committed health is %s", h)
	}
}
