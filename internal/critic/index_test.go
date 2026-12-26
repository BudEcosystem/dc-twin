package critic

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// everyForm is a policy of what the shipped ones do not use: each trigger and response form,
// filters by principal and by a number, literal selectors, a scope of devices, a bad pattern.
const everyForm = `
apiVersion: dc-twin/v1alpha1
kind: Policy
metadata: { name: every-form, version: 0.1.0 }
spec:
  invariants:
    - { name: principal, never: { event: { kind: request, principal: "health|10.*", class: "write|destructive" }, where: 'permitted || affected || event.status >= 400' } }
    - { name: component, never: { event: { kind: "request|state", on: "a03/compute-tray-0{1..3} ?class=compute-tray" }, where: 'before.power == "Off" && run.id == "r1"' } }
    - { name: bad-pattern, never: { event: { kind: request }, where: 'string(event.target).matches("(")' } }
    - { name: bad-pattern-unread, never: { event: { kind: request, class: destructive }, where: 'event.status == 500 || string(event.target).matches("(")' } }
    - { name: one-field, never: { event: { kind: "*" }, where: 'event.status >= 500 || event.status == 202' } }
    - { name: run-markers, never: { event: { kind: "*" }, where: 'event.kind == "run"' } }
    - { name: counted, never: { event: { kind: request, class: destructive }, where: 'events.count({"class": "read", "status": "200", "within": 5, "on": event.path}) > 2 || events.count({"kind": "state", "field": "health", "to": "Critical"}) > 6' } }
    - { name: trays-on, always: { each: "a03/** ?class=compute-tray", holds: 'device.power != "Off" || device.affected' } }
    - { name: few-faults, always: { holds: 'model.openFaults({}).size() < 4 && events.count({"kind": "fault", "within": 60}) < 6' } }
    - { name: fault-read, leadsTo: { when: { fault: "generic/*", where: 'fault.rackName == "a03"' }, then: { event: { kind: request, from: stack, on: "{fault.device}" }, where: 'event.class != "read"' }, within: 20s } }
    - { name: fault-moment, leadsTo: { when: { fault: "*" }, then: { moment: "mitigated | recovered" }, within: 30s, unless: 'fault.class == "switch"' } }
    - { name: write-answered, leadsTo: { when: { event: { kind: request, class: destructive } }, then: { event: { kind: state, field: power, on: "{event.device}" } }, within: 3s, unless: 'event.status >= 400 || affected' } }
    - { name: write-settles, leadsTo: { when: { event: { kind: request, class: destructive }, where: 'before.power == "On"' }, then: { holds: 'model.device(event.device).power == "Off" && !affected' }, within: 10s } }
    - { name: edge, leadsTo: { when: { holds: 'model.openFaults({}).size() > 2' }, then: { event: { kind: fault } }, within: 4s } }
    - { name: principal-budget, atMost: { event: { kind: request, class: write }, per: principal, max: 5, window: 20s, where: 'event.status < 300' } }
    - { name: rack-budget, atMost: { event: { kind: state, to: "42" }, per: rack, max: 1 } }
    - { name: seen, sometimes: { event: { kind: request, canonical: "tpm.*" }, holds: 'events.count({"principal": "health"}) > 20' } }
  playbook:
    - on: generic/leak/rack-point
      where: 'fault.source == "scenario"'
      permits: [{ class: destructive, on: "a03/compute-tray-0*" }, { canonical: "firmware.*", when: 'event.status < 300' }]
      forbids: [{ on: "a03/**", except: "a03/compute-tray-01" }, { canonical: "power.*", when: 'events.count({"canonical": "power.*", "on": event.device}) > 1' }, { class: write }]
      then: { recovered: 'model.device(fault.device).health == "OK" && events.count({"kind": "request", "within": 2}) > 0', within: 5s }
    - on: "generic/*"
      acknowledged: 'accessors.alerts({"rack": fault.rackName}).size() > 0'
      mitigated: 'model.device(fault.device).power == "Off" || model.state({"path": fault.path, "field": "bmc"}) == "down"'
      within: 40s
      permits: [{ canonical: "power.off.*", on: fault.device }]
`

// randomLog is a run of random events, dense in what policies judge: racks of trays and factory
// switches, overlapping faults with state that follows from them, and a stack that does all
// sorts. odd names what is out of order in it.
func randomLog(rng *rand.Rand, n int, odd string) []schema.Event {
	b := &logBuilder{t: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}
	pick := func(xs ...string) string { return xs[rng.Intn(len(xs))] }
	var snap []any
	var trays, switches, paths []string
	for r := 3; r <= 4; r++ {
		rk := fmt.Sprintf("site-1/hall-a/a%02d", r)
		add := func(name, class string, acc float64) string {
			p := rk + "/" + name
			snap = append(snap, map[string]any{"path": p, "class": class, "rack": rk, "rackName": rk[len(rk)-3:], "serial": "SN-" + rk[len(rk)-3:] + name,
				"power": pick("On", "On", "On", "Off"), "ac": true, "health": pick("OK", "OK", "OK", "Critical"), "accelerators": acc})
			return p
		}
		for i := 1; i <= 4; i++ {
			trays = append(trays, add(fmt.Sprintf("compute-tray-%02d", i), "compute-tray", 4))
		}
		for i := 1; i <= 2; i++ {
			switches = append(switches, add(fmt.Sprintf("leaf-%d", i), "switch", 0))
		}
		paths = append(paths, rk, add("leak-point-01", "leak-point", 0), rk+"/compute-tray-01:gpu0", rk+"/leaf-1:swp3", rk+"/leaf-1:swp4", rk+"/unknown-1")
		snap = append(snap, map[string]any{"path": rk, "class": "rack", "isolated": map[string]any{"electrical": rng.Intn(4) == 0}})
	}
	paths = append(append(paths, trays...), switches...)
	stacks := []any{"reference"}
	if odd == "no stack" {
		stacks = nil
	}
	if odd != "no start" {
		clock := "wall"
		if odd == "virtual" {
			clock = "virtual"
		}
		b.add(schema.Event{Kind: "run", Path: "site-1", Data: map[string]any{"run": "r1", "phase": "start", "runKind": "session", "clock": clock,
			"stacks": stacks, "snapshot": snap, "stateMap": map[string]any{"Idle": "Ready"},
			"principals": map[string]any{"health": map[string]any{"users": []any{"monitor"}}, "site": map[string]any{"addresses": []any{"10.9."}}},
			"aliases":    map[string]any{"machine": "s.machine", "alerts": "s.alerts", "allocation": "s.allocation", "allocatable": "s.allocatable"}}}, 0)
	}
	type fault struct{ id, path, name string }
	var open []fault
	var last uint64 // an event whose cause chain may go on
	for i := 0; i < n; i++ {
		after := time.Duration(rng.Intn(1500)) * time.Millisecond
		if odd == "clock steps back" && rng.Intn(12) == 0 {
			after = -time.Duration(rng.Intn(40)) * time.Second
		}
		switch odd {
		case "slow":
			after *= 60
		case "equal times":
			after = after / time.Second * time.Second // most are nought
		}
		if odd == "burst" && i == n/2 {
			for k := 0; k < 620; k++ {
				b.read(trays[0], time.Millisecond)
			}
		}
		p := pick(paths...)
		switch k := rng.Intn(100); {
		case k < 5:
			id := fmt.Sprint("f", i)
			if odd == "faults never clear" || rng.Intn(5) == 0 {
				id = pick("f", "g") // an id used again while the first is open
			}
			f := fault{id, p, pick("generic/leak/tray-detector", "generic/leak/rack-point", "generic/cabling/cable-swap", "nvidia/xid/xid-79")}
			last = b.fault(f.path, f.id, f.name, after)
			open = append(open, f)
			b.state(p, "health", "OK", "Critical", last, 0)
		case k < 8 && len(open) > 0 && odd != "faults never clear":
			b.clear(open[0].path, open[0].id, open[0].name, after)
			b.state(open[0].path, "health", "Critical", "OK", 0, 0)
			open = open[1:]
		case k < 20:
			field := pick("power", "health", "bmc", "ac", "asBuilt", "reading")
			to := map[string]any{"power": pick("On", "Off", "PoweringOff"), "health": pick("OK", "Critical"), "bmc": pick("up", "down"), "ac": rng.Intn(3) > 0,
				"asBuilt": pick("a", "b"), "reading": 42}[field]
			last = b.state(p, field, "x", to, last*uint64(rng.Intn(2)), after)
		case k < 23:
			b.state(p, "isolation.electrical", nil, rng.Intn(2) == 0, 0, after)
		case k < 38:
			field := pick("day0.phase", "day0.phase", "day0.phase", "mgmt.lease", "hostname", "credentials")
			b.observe(pick(switches...), field, "", map[string]string{"day0.phase": pick("factory", "nos-booted", "nos-booted", "nos-booted", "ztp-running", "ztp-done", "ztp-failed", "converged"),
				"mgmt.lease": pick("", "", "10.0.0.7"), "hostname": pick("", "cumulus", "leaf-a", "leaf-b"), "credentials": pick("factory", "changed")}[field], after)
		case k < 41:
			b.add(schema.Event{Kind: "observe", Source: schema.EventSource{Class: "twin", Principal: "bms"}, Path: p,
				Data: map[string]any{"push": rng.Intn(4) > 0, "value": 1}}, after)
		case k < 50:
			d := mapOf(snap[rng.Intn(len(snap))])
			alias := pick("machine", "alerts", "allocation", "allocatable")
			args := map[string]any{"machine": map[string]any{"id": d["serial"]}, "allocation": map[string]any{"id": d["serial"]}, "allocatable": map[string]any{},
				"alerts": map[string]any{"rack": pick("a03", "a04")}}[alias]
			if alias == "alerts" && rng.Intn(2) == 0 {
				args = map[string]any{"device": pick(switches...)}
			}
			val := map[string]any{"machine": map[string]any{"state": pick("Idle", "Ready", "Leak"), "leak_status": pick("Leaking", "None")},
				"allocation": map[string]any{"state": pick("Active", "None")}, "allocatable": []any{map[string]any{"serial": d["serial"]}},
				"alerts": []any{map[string]any{"kind": "RackLeak", "preventAllocations": rng.Intn(2) == 0}}}[alias]
			if alias == "alerts" && rng.Intn(3) == 0 {
				val = []any{}
			}
			b.add(schema.Event{Kind: "observe", Source: schema.EventSource{Class: "twin", Principal: "accessor"}, Path: "site-1",
				Data: map[string]any{"accessor": "s." + alias, "args": args, "value": val}}, after)
		default:
			e := schema.Event{Kind: "request", Path: p, Source: schema.EventSource{Class: pick("stack", "stack", "stack", "stack", "operator"),
				Principal: pick("admin", "monitor", ""), Address: "127.0.0.1:600"}}
			if e.Source.Principal == "" || odd == "two components" { // whose user and address both match
				e.Source.Address = pick("10.9.0.1:500", "127.0.0.1:600")
			}
			if rng.Intn(40) > 0 {
				e.Request = &schema.EventRequest{Protocol: "redfish", Method: pick("GET", "POST"), Target: pick("/redfish/v1/Systems", "/login?Password=x", "/a?b=c"),
					Status: []int{0, 200, 202, 404, 500}[rng.Intn(5)], Canonical: pick("inventory.read", "health.read", "network.lldp.read", "power.off.graceful",
						"power.off.force", "power.on", "power.restart", "facility.isolate", "erase.start", "tpm.clear", "firmware.update.bmc", "firmware.update.bios",
						"network.config.apply", "network.config.change", "session.create", "session.delete", "")}
			}
			last = b.add(e, after)
			if e.Request != nil && rng.Intn(3) == 0 {
				b.evs[len(b.evs)-1].Request.Class = "" // a log written before requests carried it
			}
		}
	}
	if rng.Intn(2) == 0 {
		b.end("passed", time.Second)
	}
	switch odd {
	case "virtual":
		for i := range b.evs {
			b.evs[i].Wall = "2026-11-10T12:00:00Z"
		}
	case "unordered":
		for k := 0; k < n/10; k++ {
			i := 1 + rng.Intn(len(b.evs)-2)
			b.evs[i], b.evs[i+1] = b.evs[i+1], b.evs[i]
		}
	case "repeated numbers":
		for i := 2; i < len(b.evs); i++ {
			if rng.Intn(15) == 0 {
				b.evs[i].Seq = b.evs[i-1].Seq
			}
		}
	case "missing causes":
		for i := range b.evs {
			if rng.Intn(3) == 0 {
				b.evs[i].Cause = uint64(rng.Intn(3 * n)) // itself, a later event, or none
			}
		}
	case "bad times":
		for k := 0; k < 5; k++ {
			b.evs[rng.Intn(len(b.evs))].Wall = "?"
		}
	}
	return b.evs
}

// TestJudgementsEqualThePlainOnes: over random runs, and under every shipped policy, a judgement
// is byte for byte the one that reads every event for every rule gives.
func TestJudgementsEqualThePlainOnes(t *testing.T) {
	emb, err := embedded()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range emb {
		names = append(names, name)
	}
	sort.Strings(names)
	shipped, err := Resolve(names...)
	if err != nil {
		t.Fatal(err)
	}
	doc, ref, err := ParsePolicy([]byte(everyForm))
	if err != nil {
		t.Fatal(err)
	}
	forms, err := ResolveDocs([]*schema.Policy{doc}, []PolicyRef{ref})
	if err != nil {
		t.Fatal(err)
	}
	seeds := 5
	if testing.Short() {
		seeds = 2
	}
	var mu sync.Mutex
	broken := map[string]bool{}
	t.Run("runs", func(t *testing.T) {
		for _, odd := range []string{"in order", "clock steps back", "virtual", "unordered", "repeated numbers", "bad times", "no start", "no stack", "slow", "burst",
			"equal times", "missing causes", "faults never clear", "two components"} {
			t.Run(odd, func(t *testing.T) {
				t.Parallel()
				for seed := 0; seed < seeds; seed++ {
					evs := randomLog(rand.New(rand.NewSource(int64(seed))), 250, odd)
					// a live run is judged as far as it has come: from its first event on
					cuts := []int{1 + seed, 1 + (seed*37+60)%len(evs), len(evs)}
					for _, res := range []*Resolved{shipped, forms} {
						for _, n := range cuts {
							var twice string
							got := judgedBy(t, evs[:n], func(h *History) (*Judgement, error) {
								j, err := JudgeHistory(h, res, Options{})
								if err == nil {
									twice = judged{j}.json(t)
								}
								return JudgeHistory(h, res, Options{})
							})
							want := judgedBy(t, evs[:n], func(h *History) (*Judgement, error) { return judgePlainly(h, res) }).json(t)
							if a := got.json(t); a != want || a != twice {
								t.Fatalf("policy %s, seed %d, first %d events: the judgement differs\n%s\n\njudged once:\n%s", res.Name, seed, n, firstDiff(want, a), firstDiff(want, twice))
							}
							mu.Lock()
							for r := range rules(got.Judgement) {
								broken[r] = true
							}
							mu.Unlock()
						}
					}
				}
			})
		}
	})
	// the comparison is worth what the runs exercise: every rule that can be broken was
	never := map[string]bool{"every-form/bad-pattern": true, "every-form/run-markers": true}
	for _, r := range append(append([]Rule{}, shipped.Rules...), forms.Rules...) {
		if r.Sometimes == nil && !broken[r.ID] && !never[r.ID] && !testing.Short() && !t.Failed() {
			t.Errorf("no run broke %s", r.ID)
		}
	}
}

type judged struct{ *Judgement }

func judgedBy(t *testing.T, evs []schema.Event, judge func(*History) (*Judgement, error)) judged {
	h, err := Build(evs)
	if err != nil {
		t.Fatal(err)
	}
	j, err := judge(h)
	if err != nil {
		t.Fatal(err)
	}
	return judged{j}
}

func (j judged) json(t *testing.T) string {
	out, err := json.MarshalIndent(j.Judgement, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func firstDiff(a, b string) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	cut := func(s string) string { return s[max(0, i-300):min(len(s), i+300)] }
	return "plain:\n" + cut(a) + "\n\ngot:\n" + cut(b)
}

// TestOneAnswerServesOnlyWhatReadsOneField: a condition's answer is reused between requests only
// when the condition reads one field of the request and nothing else.
func TestOneAnswerServesOnlyWhatReadsOneField(t *testing.T) {
	x, err := newEvaluator(nil)
	if err != nil {
		t.Fatal(err)
	}
	for src, want := range map[string]string{
		`string(event.target).matches("token=")`:                     "target",
		`event.status >= 400 && event.status < 500`:                  "status",
		`["GET", "PUT"].exists(m, m == event.method)`:                "", // m is a variable too
		`event.target.contains("a") && event.method == "GET"`:        "",
		`event.target == "a" && before.known`:                        "",
		`event.target == "a" || [1].exists(x, affected)`:             "",
		`event.target == "a" && events.count({"kind": "fault"}) > 0`: "",
		`event.target.device("a").known`:                             "",
		`event.target == "a" && event != null`:                       "",
		`event.path == "a"`:                                          "",
		`has(event.target)`:                                          "",
		`true`:                                                       "",
	} {
		if p := x.program(src); p.err != nil || p.field != want {
			t.Errorf("%s: field %q, %v; want %q", src, p.field, p.err, want)
		}
	}
}

// TestReusedAnswersReadNothingElse: a random condition whose answers are reused gives, over random
// requests, the answer it gives with the run out of reach and every other field and variable
// taken away.
func TestReusedAnswersReadNothingElse(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	pick := func(xs ...string) string { return xs[rng.Intn(len(xs))] }
	var truth func(depth int) string
	value := func() string {
		return pick("event.target", "event.target", "event.target", "event.method", "event.status", "event.path", "event.from", "before.power", "run.id", "m",
			`string(event.target)`, `model.state({"path": event.target, "field": "x"})`, `event.target.size()`, `event["target"]`, `event.target.holders("x")`, `"a"`, `400`)
	}
	truth = func(depth int) string {
		if depth > 0 {
			switch rng.Intn(6) {
			case 0:
				return "(" + truth(depth-1) + pick(" && ", " || ") + truth(depth-1) + ")"
			case 1:
				return "!(" + truth(depth-1) + ")"
			case 2:
				return "(" + truth(depth-1) + " ? " + truth(depth-1) + " : " + truth(depth-1) + ")"
			case 3:
				return pick("[1, 2]", "[event.target]", `["a", "GET"]`) + pick(".exists", ".all") + "(m, " + truth(depth-1) + ")"
			}
		}
		return pick(value()+" == "+value(), value()+" != "+value(), "event.target.contains("+value()+")", `string(event.target).matches("(?i)a|x")`,
			"has(event.target)", "affected", "permitted", `events.count({"kind": "request"}) > 1`, "{"+`"k": `+value()+"}.k == "+value())
	}
	x, err := newEvaluator(nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := Build(randomLog(rng, 300, ""))
	if err != nil {
		t.Fatal(err)
	}
	reused, differs := 0, 0
	for i := 0; i < 6000; i++ {
		src := truth(3)
		p := x.program(src)
		if p.err != nil || p.field == "" {
			continue
		}
		reused++
		seen := map[bool]bool{}
		for k := 0; k < 8; k++ {
			e := h.Events[rng.Intn(len(h.Events))]
			if e.Request == nil {
				continue
			}
			view := h.EventView(e)
			full, _ := x.truth(src, histWorld{h: h, seq: e.Seq}, map[string]any{"event": view, "before": h.View(e.Path, e.Seq), "affected": k%2 == 0,
				"permitted": k%3 == 0, "run": map[string]any{"id": "r1"}})
			alone, _ := x.truth(src, nil, map[string]any{"event": map[string]any{p.field: view[p.field]}})
			if full != alone {
				t.Fatalf("%s: %v for %s, %v from its %s alone", src, full, describeEvent(h, e), alone, p.field)
			}
			seen[full] = true
		}
		if len(seen) == 2 {
			differs++
		}
	}
	t.Logf("%d conditions reused answers, %d of them gave both", reused, differs)
	if reused < 200 || differs < 50 {
		t.Errorf("only %d conditions reused answers and %d gave both: the test shows too little", reused, differs)
	}
}

// TestOneHistoryJudgedAtOnce: judgements of one rebuilt run made at the same time are the same.
func TestOneHistoryJudgedAtOnce(t *testing.T) {
	h, err := Build(randomLog(rand.New(rand.NewSource(3)), 250, "two components"))
	if err != nil {
		t.Fatal(err)
	}
	res := refPolicy(t)
	out := make([]string, 4)
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if j, err := JudgeHistory(h, res, Options{}); err == nil {
				b, _ := json.Marshal(j)
				out[i] = string(b)
			}
		}()
	}
	wg.Wait()
	for _, s := range out {
		if s == "" || s != out[0] {
			t.Fatal("judgements made at the same time differ")
		}
	}
}

// TestLeadsToStopsWhereTheClockFirstPassesTheDeadline: with a wall clock that steps back, the
// window of a leadsTo ends at the first event past its deadline whatever that event is, though a
// response follows with an earlier time.
func TestLeadsToStopsWhereTheClockFirstPassesTheDeadline(t *testing.T) {
	converged := func(jump time.Duration) int {
		b := day0Log()
		b.observe(leaf1, "day0.phase", nil, "factory", time.Second)
		b.observe(leaf2, "hostname", "", "x", jump) // any other event
		b.observe(leaf1, "day0.phase", "factory", "converged", time.Minute-jump)
		b.end("passed", 2*time.Hour)
		return day0Rules(judgeLog(t, b, day0Policy(t)))["day0/fabric/switch-converges"]
	}
	if n := converged(time.Second); n != 0 {
		t.Errorf("a switch that converged in a minute broke the rule %d times", n)
	}
	if n := converged(time.Hour); n != 1 {
		t.Errorf("the window ended before the response, and the rule was broken %d times, want 1", n)
	}
}

// TestJudgingWorkGrowsWithTheRun counts allocations, which every filter tried and every variable
// built make: a read costs a bounded number, and twice the run about twice the work though every
// firmware update asks how many came before it.
func TestJudgingWorkGrowsWithTheRun(t *testing.T) {
	res := refPolicy(t)
	work := func(n, updateEvery int) float64 {
		b := newLog("reference")
		for i := 0; i < n; i++ {
			if updateEvery > 0 && i%updateEvery == 0 {
				b.req(tray(1+i/updateEvery%18), "firmware.update.bmc", 10*time.Millisecond)
			} else {
				b.read(tray(1+i%18), 10*time.Millisecond)
			}
		}
		b.end("passed", time.Second)
		return testing.AllocsPerRun(1, func() {
			if _, err := Judge(b.evs, res, Options{}); err != nil {
				t.Fatal(err)
			}
		})
	}
	perRead := (work(8000, 0) - work(4000, 0)) / 4000
	t.Logf("%.0f allocations per read", perRead)
	if perRead > 5 {
		t.Errorf("judging a read makes %.0f allocations, want at most 5: is a pattern compiled, or a variable built, that no condition needed?", perRead)
	}
	one, two := work(2000, 4), work(4000, 4)
	t.Logf("firmware updates: %.0f allocations, then %.0f for twice the run", one, two)
	if two > 2.4*one {
		t.Errorf("twice the run made %.1f times the allocations, want about 2", two/one)
	}
}
