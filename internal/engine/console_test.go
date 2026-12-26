package engine

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// consoleClient is a client that keeps what the console's polls return, as live.js does.
type consoleClient struct {
	version, linkVersion string
	devices              map[string]map[string]any
	table                ConsoleLinks
	up                   []bool
	fulls                int
}

func (c *consoleClient) poll(t *testing.T, e *Engine) {
	t.Helper()
	d := e.ConsoleDevices(c.version)
	if d.Full {
		c.devices = map[string]map[string]any{}
		c.fulls++
	}
	for _, b := range d.Devices {
		var v map[string]any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		if d.Full {
			c.devices[v["path"].(string)] = v
		}
		for k, x := range v {
			c.devices[v["path"].(string)][k] = x
		}
	}
	c.version = d.Version
	l := e.ConsoleLinks(c.linkVersion)
	if l.Full {
		c.table, c.up = l, make([]bool, len(l.Links))
		for i := range c.up {
			c.up[i] = true
		}
		c.fulls++
	}
	for _, i := range l.Down {
		c.up[i] = false
	}
	for _, i := range l.Up {
		c.up[i] = true
	}
	c.linkVersion = l.Version
}

func plain(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// missing says where like, which holds a part of what v does, differs from v ("" when nowhere).
func missing(like, v any, at string) string {
	switch l := like.(type) {
	case map[string]any:
		m, _ := v.(map[string]any)
		for k, x := range l {
			if d := missing(x, m[k], at+"."+k); d != "" {
				return d
			}
		}
	case []any:
		s, _ := v.([]any)
		if len(l) != len(s) {
			return fmt.Sprintf("%s: %d, the full list has %d", at, len(l), len(s))
		}
		for i := range l {
			if d := missing(l[i], s[i], fmt.Sprintf("%s[%d]", at, i)); d != "" {
				return d
			}
		}
	default:
		if !reflect.DeepEqual(like, v) {
			return fmt.Sprintf("%s: %v, the full list has %v", at, like, v)
		}
	}
	return ""
}

// check holds what the client has against GET /v1/devices?select=** and GET /v1/links as they stand.
func (c *consoleClient) check(t *testing.T, e *Engine, when string) {
	t.Helper()
	full, err := e.Select("**")
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != len(c.devices) {
		t.Fatalf("%s: the client has %d devices, the twin %d", when, len(c.devices), len(full))
	}
	for _, v := range plain(t, full).([]any) {
		f := v.(map[string]any)
		path := f["path"].(string)
		got := c.devices[path]
		if d := missing(got, f, path); d != "" {
			t.Fatalf("%s: %s", when, d)
		}
		// what the client was not sent must be empty in the full list
		for _, k := range []string{"parent", "lease"} {
			if s, _ := f[k].(string); got[k] == nil && s != "" {
				t.Fatalf("%s: %s has %s %q, which the client does not", when, path, k, s)
			}
		}
		for _, k := range []string{"firmware", "sensors"} {
			g, _ := got[k].(map[string]any)
			if m, _ := f[k].(map[string]any); len(m) != len(g) {
				t.Fatalf("%s: %s has %d %s, the client %d", when, path, len(m), k, len(g))
			}
		}
		gf, _ := got["faults"].([]any)
		if ff, _ := f["faults"].([]any); len(ff) != len(gf) {
			t.Fatalf("%s: %s has %d faults, the client %d", when, path, len(ff), len(gf))
		}
		gc, _ := got["components"].([]any)
		fc, _ := f["components"].([]any)
		if len(fc) != len(gc) {
			t.Fatalf("%s: %s has %d components, the client %d", when, path, len(fc), len(gc))
		}
		for i := range fc {
			a, b := gc[i].(map[string]any), fc[i].(map[string]any)
			if h := b["health"].(string); a["health"] == nil && h != model.OK {
				t.Fatalf("%s: %s is %s, which the client was not told", when, b["path"], h)
			}
		}
	}
	links, _ := e.Links("")
	if len(links) != len(c.table.Links) {
		t.Fatalf("%s: the client has %d links, the twin %d", when, len(c.table.Links), len(links))
	}
	for i, l := range links {
		x := c.table.Links[i]
		end := func(dev, port int) map[string]any {
			d := c.table.Devices[dev]
			return map[string]any{"device": d[0], "rack": d[1], "class": d[2], "ref": d[0] + c.table.Names[port]}
		}
		a, b := end(x[2], x[3]), end(x[4], x[5])
		refs := []string{a["ref"].(string), b["ref"].(string)}
		sort.Strings(refs)
		if l["id"] != refs[0]+"~"+refs[1] || l["kind"] != c.table.Names[x[0]] || l["fabric"] != c.table.Names[x[1]] || l["up"] != c.up[i] {
			t.Fatalf("%s: link %d is %v up %v for the client, %v for the twin", when, i, refs, c.up[i], l)
		}
		for k, v := range map[string]map[string]any{"a": a, "b": b} {
			w := l[k].(map[string]any)
			for f, x := range v {
				if y, _ := w[f].(string); x != y {
					t.Fatalf("%s: link %s end %s: %s %q, want %q", when, l["id"], k, f, x, y)
				}
			}
		}
	}
}

// TestConsoleDeltasGiveTheFullList: whatever is done to the estate, a client that holds the first
// answer and applies what changed since has exactly what the full lists have, however many versions
// it skipped, and including what moves without an event (temperatures, power draw).
func TestConsoleDeltasGiveTheFullList(t *testing.T) {
	defer func(d time.Duration) { consoleShare = d }(consoleShare)
	consoleShare = time.Millisecond
	for _, seed := range []int64{1, 2} {
		e := mixedHall(t)
		rng := rand.New(rand.NewSource(seed))
		src := schema.EventSource{Class: "user", Principal: "test"}
		var faults []string
		for id := range e.Reg.Faults {
			faults = append(faults, id)
		}
		sort.Strings(faults)
		var feeds []string
		for n := range e.M.Feeds {
			feeds = append(feeds, n)
		}
		sort.Strings(feeds)
		powers := []string{"power.on", "power.off.force", "power.off.graceful", "power.restart", "power.cycle", "ac.cycle"}
		injected, deltas := 0, 0
		clients := make([]consoleClient, 3) // one polls after every act, the others now and then
		for step := 0; step < 40; step++ {
			d := e.M.Devices[rng.Intn(len(e.M.Devices))]
			what := ""
			switch rng.Intn(9) {
			case 0:
				what = "utilisation " + d.Path
				_ = e.SetUtilisation(d.Path, rng.Float64(), src)
			case 1:
				what = powers[rng.Intn(len(powers))] + " " + d.Path
				_ = e.Power(Request{Path: d.Path, Canonical: what[:len(what)-len(d.Path)-1], Source: src})
			case 2:
				f := feeds[rng.Intn(len(feeds))]
				what = "feed " + f
				_ = e.SetFeed(f, rng.Intn(2) == 0, src)
			case 3:
				l := e.M.Links[rng.Intn(len(e.M.Links))]
				what = "cable " + l.ID
				_ = e.SetLink(l.ID, rng.Intn(3) == 0, src)
			case 4, 5:
				// a fault of the catalogue on the device, one of its components or one of its ports
				target := d.Path
				if n := rng.Intn(3); n == 1 && len(d.Components) > 0 {
					target = d.Components[rng.Intn(len(d.Components))].Path
				} else if n == 2 && len(d.Ports) > 0 {
					target = d.Ports[rng.Intn(len(d.Ports))].Ref
				}
				for _, i := range rng.Perm(len(faults)) {
					if _, err := e.Inject(target, faults[i], nil, "", src); err == nil {
						what = "fault " + faults[i] + " on " + target
						injected++
						break
					}
				}
			case 6:
				if fs := e.Faults(""); len(fs) > 0 {
					what = "clear " + fs[0].ID
					_, _ = e.Clear(fs[rng.Intn(len(fs))].ID, "", src)
				}
			case 7:
				what = "reseat " + d.Path
				_ = e.Reseat(d.Path, src)
			case 8:
				what = "time"
				if err := e.Advance(time.Duration(1+rng.Intn(90)) * time.Second); err != nil {
					t.Fatal(err)
				}
			}
			for i := range clients {
				if i == 0 || rng.Intn(6*i) == 0 {
					clients[i].poll(t, e)
					clients[i].check(t, e, fmt.Sprintf("seed %d step %d (%s) client %d", seed, step, what, i))
				}
			}
			deltas += len(e.ConsoleDevices(clients[0].version).Devices)
		}
		for i := range clients {
			if clients[i].fulls != 2 {
				t.Errorf("client %d was sent everything %d times, want once each for the devices and the cabling", i, clients[i].fulls)
			}
		}
		if injected == 0 || deltas != 0 {
			t.Errorf("%d faults injected, %d devices sent again with nothing done", injected, deltas)
		}
	}
}

// TestConsoleSendsOnlyWhatChanged counts the work: nothing for an estate at rest, one device for
// one device, one link for one cable, and one rendering however many consoles ask.
func TestConsoleSendsOnlyWhatChanged(t *testing.T) {
	e := mixedHall(t)
	src := schema.EventSource{Class: "user", Principal: "test"}
	all, links := e.ConsoleDevices(""), e.ConsoleLinks("")
	if !all.Full || len(all.Devices) != len(e.M.Devices) || !links.Full || len(links.Links) != len(e.M.Links) {
		t.Fatalf("first answer: full %v, %d devices; full %v, %d links", all.Full, len(all.Devices), links.Full, len(links.Links))
	}
	if d, l := e.ConsoleDevices(all.Version), e.ConsoleLinks(links.Version); d.Full || len(d.Devices) != 0 || l.Full || l.Links != nil || len(l.Down)+len(l.Up) != 0 {
		t.Fatalf("at rest: %d devices, %d links down, %d up", len(d.Devices), len(l.Down), len(l.Up))
	}
	made := e.console.made
	var bmc *model.Device
	for _, d := range e.M.Devices {
		if d.Class == "server" {
			bmc = d
			break
		}
	}
	if _, err := e.Inject(bmc.Path, "generic/bmc/slow", nil, "", src); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := e.ConsoleDevices(all.Version)
			var v map[string]any
			if len(d.Devices) == 1 {
				_ = json.Unmarshal(d.Devices[0], &v)
			}
			if v["path"] != bmc.Path || v["faults"] == nil || v["components"] != nil || v["identity"] != nil {
				t.Errorf("after a fault on one BMC: %d devices, %s; want the one, and of it only what changed", len(d.Devices), d.Devices)
			}
		}()
	}
	wg.Wait()
	if n := e.console.made - made; n != 1 {
		t.Errorf("8 consoles polling at once: %d renderings, want 1", n)
	}
	l := e.M.Links[len(e.M.Links)/2]
	if err := e.SetLink(l.ID, false, src); err != nil {
		t.Fatal(err)
	}
	down := e.ConsoleLinks(links.Version)
	if down.Full || len(down.Down) != 1 || len(down.Up) != 0 {
		t.Fatalf("after one pulled cable: %+v", down)
	}
	if err := e.SetLink(l.ID, true, src); err != nil {
		t.Fatal(err)
	}
	if up := e.ConsoleLinks(down.Version); up.Full || len(up.Down) != 0 || len(up.Up) != 1 || up.Up[0] != down.Down[0] {
		t.Fatalf("after it was replaced: %+v", up)
	}
}

// TestConsoleSeesTimePass: on a virtual clock, what moved with the time and no event is in the very
// next answer, however soon it is asked for.
func TestConsoleSeesTimePass(t *testing.T) {
	e := mixedHall(t)
	src := schema.EventSource{Class: "user", Principal: "test"}
	if err := e.SetFeed("A", false, src); err != nil { // its UPS drains
		t.Fatal(err)
	}
	if err := e.Advance(time.Second); err != nil {
		t.Fatal(err)
	}
	c := &consoleClient{}
	c.poll(t, e)
	before, seq := c.version, e.seq
	if err := e.Advance(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	c.poll(t, e)
	c.check(t, e, "two seconds on")
	if c.version == before || e.seq != seq {
		t.Errorf("version %s after %s, %d events: want the UPS drained further and no event of it", c.version, before, e.seq-seq)
	}
}

// TestConsoleVersionIsOneEngines: a version of another engine, the same estate started again
// included, or anything else that is not one of this engine's, is answered with everything.
func TestConsoleVersionIsOneEngines(t *testing.T) {
	a, b := mixedHall(t), mixedHall(t)
	va, la := a.ConsoleDevices("").Version, a.ConsoleLinks("").Version
	vb := b.ConsoleDevices("").Version
	for _, v := range []string{va, "", "none", "7", ".", vb + "0", vb + ".1", b.console.version(0)} {
		if d := b.ConsoleDevices(v); !d.Full || len(d.Devices) != len(b.M.Devices) {
			t.Errorf("devices since %q: full %v, %d devices", v, d.Full, len(d.Devices))
		}
	}
	if l := b.ConsoleLinks(la); !l.Full || len(l.Links) != len(b.M.Links) {
		t.Errorf("links since another engine's version: full %v, %d links", l.Full, len(l.Links))
	}
}
