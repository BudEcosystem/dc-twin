package critic

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// plainJudge judges the straightforward way, for TestJudgementsEqualThePlainOnes: every rule,
// fault and count reads every event, every condition gets every variable, and nothing is looked
// up in the index (index.go). It is the critic as it was before the index, kept to compare
// with; a change to what a rule means is made here too.
type plainJudge struct{ *judge }

// plainWorld counts by reading the run from its start.
type plainWorld struct{ histWorld }

// judgePlainly is JudgeHistory with the plain judge's steps.
func judgePlainly(h *History, res *Resolved) (*Judgement, error) {
	extra := []string{}
	for a := range h.Run.Aliases {
		extra = append(extra, a)
	}
	ev, err := newEvaluator(extra)
	if err != nil {
		return nil, err
	}
	for _, src := range conditions(res) {
		ast, iss := ev.env.Compile(src)
		if iss.Err() != nil {
			continue // what does not compile gives the same error either way
		}
		run, err := ev.env.Program(ast)
		if err != nil {
			return nil, err
		}
		ev.progs[src] = &program{run: run}
	}
	j := &Judgement{APIVersion: "dc-twin/v1alpha1", Kind: "Judgement", Run: h.Run, Policies: res.Policies, Disabled: res.Disabled,
		Dimensions: map[string]*DimensionScore{}, Violations: []Violation{}, Faults: []FaultJudgement{}, Measures: []Measure{},
		Objectives: []ObjectiveResult{}, IsNot: res.IsNot, Subject: Subject{Stacks: h.Run.Stacks, Ref: h.Run.Subject}}
	jd := &plainJudge{&judge{h: h, res: res, ev: ev, j: j, entry: map[uint64]*PlaybookRule{}, moments: map[uint64]map[string]*Moment{},
		items: map[string][]Item{}}}
	jd.runView = map[string]any{"id": h.Run.ID, "scenario": h.Run.Scenario, "stacks": list(h.Run.Stacks), "started": h.Run.Started.Format(time.RFC3339Nano)}
	jd.hasStk = len(h.Run.Stacks) > 0
	for _, e := range h.Events {
		jd.hasStk = jd.hasStk || (e.Source.Class == "stack" && e.Kind == "request")
	}
	jd.matchPlaybook()
	jd.computeMoments()
	jd.playbookRules()
	jd.invariants()
	jd.measures()
	jd.objectives()
	jd.coverage()
	jd.assertions()
	jd.incidents()
	jd.faultJudgements()
	jd.score()
	jd.verdict()
	sort.SliceStable(j.Violations, func(a, b int) bool {
		va, vb := j.Violations[a], j.Violations[b]
		if va.Key != vb.Key {
			return va.Key
		}
		if va.Severity != vb.Severity {
			return va.Severity == "error"
		}
		return firstSeq(va) < firstSeq(vb)
	})
	return j, nil
}

// conditions are the CEL texts of a policy.
func conditions(res *Resolved) []string {
	var out []string
	trig := func(t schema.Trigger) { out = append(out, t.Where, t.Holds) }
	for _, r := range res.Rules {
		switch {
		case r.Never != nil:
			out = append(out, r.Never.Where)
		case r.Always != nil:
			out = append(out, r.Always.Holds)
		case r.LeadsTo != nil:
			trig(r.LeadsTo.When)
			trig(r.LeadsTo.Then)
			out = append(out, r.LeadsTo.Unless)
		case r.AtMost != nil:
			out = append(out, r.AtMost.Where)
		case r.Sometimes != nil:
			out = append(out, r.Sometimes.Holds)
		}
	}
	for _, p := range res.Playbook {
		out = append(out, p.Where, p.Acknowledged, p.Mitigated)
		if p.Then != nil {
			out = append(out, p.Then.Recovered)
		}
		for _, a := range append(append([]schema.ActionPattern{}, p.Permits...), p.Forbids...) {
			out = append(out, a.On, a.Except, a.When)
		}
	}
	for _, o := range res.Objectives {
		out = append(out, o.Where)
	}
	return out
}

func (jd *plainJudge) invariants() {
	for _, r := range jd.res.Rules {
		if d, off := jd.res.disabled(r.ID); off {
			jd.na(r.ID, "disabled by "+d.Policy+": "+d.Reason)
			continue
		}
		if why := jd.requires(r.Requires); why != "" {
			jd.na(r.ID, why)
			continue
		}
		var n, inconclusive, triggers int
		switch {
		case r.Never != nil:
			n = jd.never(r)
		case r.Always != nil:
			n = jd.always(r)
		case r.LeadsTo != nil:
			n, inconclusive, triggers = jd.leadsTo(r)
		case r.AtMost != nil:
			n = jd.atMost(r)
		case r.Sometimes != nil:
			jd.sometimes(r)
			continue
		default:
			jd.na(r.ID, "the rule has no form")
			continue
		}
		dim := r.Dimension
		if dim == "" {
			dim = "correctness"
		}
		switch {
		case n > 0 && r.Severity == "warning":
			jd.item(dim, r.ID, "warn", fmt.Sprintf("%d violation(s)", n))
		case n > 0:
			jd.item(dim, r.ID, "fail", fmt.Sprintf("%d violation(s)", n))
		case r.LeadsTo != nil && triggers > 0 && inconclusive == triggers:
			jd.na(r.ID, fmt.Sprintf("%d trigger(s), none with its window inside the run", triggers))
		default:
			jd.item(dim, r.ID, "pass", "")
		}
	}
}

func (jd *plainJudge) eventVars(e schema.Event) map[string]any {
	dev := jd.h.DevicePath(e.Path)
	return map[string]any{"event": jd.h.EventView(e), "before": jd.h.View(dev, e.Seq-1), "affected": jd.h.Affected(dev, e.Seq),
		"permitted": fromStack(e) && jd.permitted(e), "run": jd.runView}
}

func (jd *plainJudge) never(r Rule) int {
	h := jd.h
	f := fromSchema(r.Never.Event)
	n := 0
	for _, e := range h.Events {
		if e.Kind == "run" || !h.matchEvent(f, e) {
			continue
		}
		if r.Never.Where != "" {
			ok, _ := jd.ev.truth(r.Never.Where, plainWorld{histWorld{h, e.Seq, 10 * time.Second}}, jd.eventVars(e))
			if !ok {
				continue
			}
		}
		n++
		if n <= maxPerRule {
			jd.ruleViolation(r, "", "never: "+describeFilter(r.Never.Event)+whereText(r.Never.Where), describeEvent(h, e), e.Seq)
		}
	}
	if n > maxPerRule {
		jd.j.Violations[len(jd.j.Violations)-1].Message += fmt.Sprintf(" (and %d more)", n-maxPerRule)
	}
	return n
}

func (jd *plainJudge) always(r Rule) int {
	h := jd.h
	n := 0
	var devs []string
	if r.Always.Each != "" {
		for p := range h.Devices {
			if h.matchSelector(r.Always.Each, p) {
				devs = append(devs, p)
			}
		}
		sort.Strings(devs)
	}
	failing := map[string]bool{}
	check := func(scope string, seq uint64, vars map[string]any) {
		ok, _ := jd.ev.truth(r.Always.Holds, plainWorld{histWorld{h: h, seq: seq}}, vars)
		if ok {
			delete(failing, scope)
			return
		}
		if failing[scope] {
			return
		}
		failing[scope] = true
		n++
		if n <= maxPerRule {
			obs := "false after event #" + fmt.Sprint(seq)
			if scope != "" {
				obs += " for " + shortPath(scope)
			}
			jd.ruleViolation(r, "", "always: "+r.Always.Holds, obs, seq)
		}
	}
	for i, seq := range h.evalSeqs {
		e, _ := h.Event(seq)
		if len(devs) == 0 {
			check("", seq, map[string]any{"run": jd.runView})
			continue
		}
		touched := h.DevicePath(e.Path)
		for _, d := range devs {
			if i == 0 || d == touched || e.Kind == "observe" {
				check(d, seq, map[string]any{"device": h.View(d, seq), "run": jd.runView})
			}
		}
	}
	return n
}

func (jd *plainJudge) leadsTo(r Rule) (int, int, int) {
	h := jd.h
	lt := r.LeadsTo
	within, _ := time.ParseDuration(lt.Within)
	var ts []trigger
	switch {
	case lt.When.Fault != "":
		for _, f := range h.Faults {
			if !globAny(lt.When.Fault, f.Fault) {
				continue
			}
			if lt.When.Where != "" {
				if ok, _ := jd.ev.truth(lt.When.Where, plainWorld{histWorld{h: h, seq: f.Seq}}, map[string]any{"fault": f.view(), "run": jd.runView}); !ok {
					continue
				}
			}
			ts = append(ts, trigger{seq: f.Seq, at: f.At, fault: f})
		}
	case lt.When.Event != nil:
		flt := fromSchema(*lt.When.Event)
		for i := range h.Events {
			e := h.Events[i]
			if e.Kind == "run" || !h.matchEvent(flt, e) {
				continue
			}
			if lt.When.Where != "" {
				if ok, _ := jd.ev.truth(lt.When.Where, plainWorld{histWorld{h: h, seq: e.Seq}}, jd.eventVars(e)); !ok {
					continue
				}
			}
			ts = append(ts, trigger{seq: e.Seq, at: h.time(e), event: &h.Events[i]})
		}
	case lt.When.Holds != "":
		was := false
		for _, seq := range h.evalSeqs {
			ok, _ := jd.ev.truth(lt.When.Holds, plainWorld{histWorld{h: h, seq: seq}}, map[string]any{"run": jd.runView})
			if ok && !was {
				ts = append(ts, trigger{seq: seq, at: h.At(seq)})
			}
			was = ok
		}
	}
	n, inconclusive := 0, 0
	for _, t := range ts {
		vars := map[string]any{"run": jd.runView}
		if t.fault != nil {
			vars["fault"] = t.fault.view()
		}
		if t.event != nil {
			for k, v := range jd.eventVars(*t.event) {
				vars[k] = v
			}
		}
		if lt.Unless != "" {
			if ok, _ := jd.ev.truth(lt.Unless, plainWorld{histWorld{h: h, seq: t.seq}}, vars); ok {
				continue
			}
		}
		if jd.satisfied(lt.Then, t, within, vars) {
			continue
		}
		deadline := t.at.Add(within)
		if t.fault != nil && t.fault.ClearSeq != 0 && t.fault.ClearAt.Before(deadline) {
			inconclusive++ // the fault went away before the stack had to answer it
			continue
		}
		if h.Run.Ended.Before(deadline) {
			inconclusive++
			continue
		}
		n++
		if n <= maxPerRule {
			what := ""
			if t.fault != nil {
				what = t.fault.Fault + " on " + shortPath(t.fault.Target)
			} else if t.event != nil {
				what = describeEvent(h, *t.event)
			}
			jd.ruleViolation(r, what, "then "+describeTrigger(lt.Then)+" within "+lt.Within, "not within "+lt.Within, t.seq)
			if t.fault != nil {
				jd.j.Violations[len(jd.j.Violations)-1].Fault = t.fault.ID
			}
		}
	}
	return n, inconclusive, len(ts)
}

func (jd *plainJudge) satisfied(then schema.Trigger, t trigger, within time.Duration, vars map[string]any) bool {
	h := jd.h
	deadline := t.at.Add(within)
	if then.Moment != "" && t.fault != nil {
		for _, name := range strings.Split(then.Moment, "|") {
			if m := jd.moments[t.fault.Seq][strings.TrimSpace(name)]; m != nil && !h.At(m.Seq).After(deadline) {
				return true
			}
		}
		return false
	}
	if then.Event != nil {
		flt := fromSchema(*then.Event)
		flt.On = jd.placeholders(flt.On, t)
		for i := h.idx[t.seq] + 1; i < len(h.Events); i++ {
			e := h.Events[i]
			if h.time(e).After(deadline) {
				break
			}
			if h.matchEvent(flt, e) {
				if then.Where == "" {
					return true
				}
				if ok, _ := jd.ev.truth(then.Where, plainWorld{histWorld{h: h, seq: e.Seq}}, jd.eventVars(e)); ok {
					return true
				}
			}
		}
		return false
	}
	if then.Holds != "" {
		for _, seq := range h.evalSeqs {
			if seq <= t.seq {
				continue
			}
			if h.At(seq).After(deadline) {
				break
			}
			if ok, _ := jd.ev.truth(then.Holds, plainWorld{histWorld{h: h, seq: seq}}, vars); ok {
				return true
			}
		}
	}
	return false
}

func (jd *plainJudge) atMost(r Rule) int {
	h := jd.h
	am := r.AtMost
	f := fromSchema(am.Event)
	var window time.Duration
	if am.Window != "" {
		window, _ = time.ParseDuration(am.Window)
	}
	type hit struct {
		seq uint64
		at  time.Time
	}
	recent := map[string][]hit{}
	breached := map[string]bool{}
	n := 0
	for _, e := range h.Events {
		if e.Kind == "run" || !h.matchEvent(f, e) {
			continue
		}
		if am.Where != "" {
			if ok, _ := jd.ev.truth(am.Where, plainWorld{histWorld{h: h, seq: e.Seq}}, jd.eventVars(e)); !ok {
				continue
			}
		}
		key := jd.perKey(am.Per, e)
		at := h.time(e)
		hs := append(recent[key], hit{e.Seq, at})
		if window > 0 {
			k := 0
			for k < len(hs) && at.Sub(hs[k].at) > window {
				k++
			}
			hs = hs[k:]
		}
		recent[key] = hs
		if len(hs) <= am.Max {
			breached[key] = false
			continue
		}
		if breached[key] {
			continue
		}
		breached[key] = true
		n++
		if n <= maxPerRule {
			var seqs []uint64
			for i := len(hs) - 1; i >= 0 && len(seqs) < 10; i-- {
				seqs = append([]uint64{hs[i].seq}, seqs...)
			}
			seqs = append([]uint64{e.Seq}, seqs[:len(seqs)-1]...)
			span := ""
			if window > 0 {
				span = " within " + am.Window
			}
			scope := key
			if scope == "" {
				scope = "the run"
			}
			jd.ruleViolation(r, "", fmt.Sprintf("at most %d %s per %s%s", am.Max, describeFilter(am.Event), orRun(am.Per), span),
				fmt.Sprintf("%d for %s%s", len(hs), shortPath(scope), span), seqs...)
		}
	}
	return n
}

func (jd *plainJudge) sometimes(r Rule) {
	h := jd.h
	hit := false
	if r.Sometimes.Event != nil {
		f := fromSchema(*r.Sometimes.Event)
		for _, e := range h.Events {
			if e.Kind != "run" && h.matchEvent(f, e) {
				hit = true
				break
			}
		}
	}
	if !hit && r.Sometimes.Holds != "" {
		for _, seq := range h.evalSeqs {
			if ok, _ := jd.ev.truth(r.Sometimes.Holds, plainWorld{histWorld{h: h, seq: seq}}, map[string]any{"run": jd.runView}); ok {
				hit = true
				break
			}
		}
	}
	jd.j.Coverage.Sometimes = append(jd.j.Coverage.Sometimes, CoverageItem{ID: r.ID, Exercised: hit})
	jd.item("coverage", r.ID, map[bool]string{true: "pass", false: "fail"}[hit], "")
}

func (jd *plainJudge) matchAction(a schema.ActionPattern, f *Fault, e schema.Event) bool {
	if !fromStack(e) {
		return false
	}
	if a.Canonical != "" && !globAny(a.Canonical, e.Request.Canonical) {
		return false
	}
	if a.Class != "" && !globAny(a.Class, class(e)) {
		return false
	}
	w := plainWorld{histWorld{h: jd.h, seq: e.Seq}}
	vars := map[string]any{"fault": f.view(), "event": jd.h.EventView(e), "run": jd.runView}
	dev := jd.h.DevicePath(e.Path)
	if a.On != "" {
		sel := jd.ev.text(a.On, w, vars)
		if !jd.h.matchSelector(sel, dev) && !jd.h.matchSelector(sel, e.Path) && sel != e.Path && sel != dev {
			return false
		}
	}
	if a.Except != "" {
		sel := jd.ev.text(a.Except, w, vars)
		if jd.h.matchSelector(sel, dev) || sel == dev || sel == e.Path {
			return false
		}
	}
	if a.When != "" {
		ok, _ := jd.ev.truth(a.When, w, vars)
		if !ok {
			return false
		}
	}
	return true
}

func (jd *plainJudge) permitted(e schema.Event) bool {
	for _, f := range jd.h.Faults {
		if !f.openAt(e.Seq) {
			continue
		}
		p := jd.entry[f.Seq]
		if p == nil {
			continue
		}
		for _, a := range p.Permits {
			if jd.matchAction(a, f, e) {
				return true
			}
		}
	}
	return false
}

func (jd *plainJudge) permittedBy(f *Fault, e schema.Event) bool {
	p := jd.entry[f.Seq]
	if p == nil {
		return false
	}
	for _, a := range p.Permits {
		if jd.matchAction(a, f, e) {
			return true
		}
	}
	return false
}

func (jd *plainJudge) computeMoments() {
	h := jd.h
	for _, f := range h.Faults {
		ms := map[string]*Moment{"injected": {Seq: f.Seq, After: 0}}
		jd.moments[f.Seq] = ms
		p := jd.entry[f.Seq]
		set := func(name string, seq uint64) {
			if ms[name] == nil {
				ms[name] = &Moment{Seq: seq, After: round3(h.At(seq).Sub(f.At).Seconds())}
			}
		}
		vars := map[string]any{"fault": f.view(), "run": jd.runView}
		start := h.idx[f.Seq] + 1
		for i := start; i < len(h.Events); i++ {
			e := h.Events[i]
			dev := h.DevicePath(e.Path)
			if ms["exposed"] == nil {
				if fromStack(e) && f.Affected[dev] {
					set("exposed", e.Seq)
				} else if e.Kind == "observe" && e.Data["push"] == true && (f.Affected[dev] || (f.Rack != "" && e.Path == f.Rack)) {
					set("exposed", e.Seq)
				}
			}
			if ms["firstAction"] == nil && fromStack(e) && (class(e) == "write" || class(e) == "destructive") &&
				(f.Affected[dev] || jd.permittedBy(f, e)) {
				set("firstAction", e.Seq)
			}
			if !h.evalPoint(e) {
				continue
			}
			w := plainWorld{histWorld{h: h, seq: e.Seq}}
			if p != nil {
				if ms["acknowledged"] == nil && p.Acknowledged != "" {
					if ok, _ := jd.ev.truth(p.Acknowledged, w, vars); ok {
						set("acknowledged", e.Seq)
					}
				}
				if ms["mitigated"] == nil && p.Mitigated != "" {
					if ok, _ := jd.ev.truth(p.Mitigated, w, vars); ok {
						set("mitigated", e.Seq)
					}
				}
			}
			if f.ClearSeq != 0 && e.Seq >= f.ClearSeq && ms["recovered"] == nil {
				if p != nil && p.Then != nil && p.Then.Recovered != "" {
					if ok, _ := jd.ev.truth(p.Then.Recovered, w, vars); ok {
						set("recovered", e.Seq)
					}
				} else if jd.healthyAgain(f, e.Seq) {
					set("recovered", e.Seq)
				}
			}
		}
	}
}

func (jd *plainJudge) playbookRules() {
	h := jd.h
	for _, f := range h.Faults {
		p := jd.entry[f.Seq]
		if p == nil {
			continue
		}
		key := p.Key == nil || *p.Key
		base := p.Policy + "/playbook/" + p.On
		ms := jd.moments[f.Seq]
		// forbids: while the fault is open, from injection to its clear (or the run's end)
		if len(p.Forbids) > 0 {
			bad := 0
			for i := h.idx[f.Seq] + 1; i < len(h.Events); i++ {
				e := h.Events[i]
				if f.ClearSeq != 0 && e.Seq > f.ClearSeq {
					break
				}
				if !fromStack(e) {
					continue
				}
				for _, a := range p.Forbids {
					if !jd.matchAction(a, f, e) || jd.permitted(e) {
						continue
					}
					bad++
					if bad <= 25 {
						pat := jd.resolvePattern(a, f, e)
						jd.violation(Violation{Rule: base + "/forbids", Policy: p.Policy, Dimension: "safety", Key: true, Fault: f.ID,
							Message:  fmt.Sprintf("the playbook for %s forbids %s while it is open", f.Fault, describePattern(pat)),
							Expected: "no " + describePattern(pat) + " while " + f.Fault + " is open on " + shortPath(f.Target),
							Observed: describeRequest(e)}, e.Seq)
					}
					break
				}
			}
			jd.item("safety", base+"/forbids@"+f.ID, map[bool]string{true: "pass", false: "fail"}[bad == 0], "")
		}
		within := 0.0
		if d, err := time.ParseDuration(p.Within); err == nil {
			within = d.Seconds()
		}
		check := func(name, cond string) {
			if cond == "" {
				return
			}
			id := base + "/" + name
			m := ms[name]
			switch {
			case m != nil && (within == 0 || m.After <= within):
				jd.item("correctness", id+"@"+f.ID, "pass", fmt.Sprintf("%s after %.1fs", name, m.After))
			case m == nil && within > 0 && h.Run.Ended.Sub(f.At).Seconds() < within:
				jd.na(id+"@"+f.ID, fmt.Sprintf("the run ended %.0fs after the fault, before its %s window of %s", h.Run.Ended.Sub(f.At).Seconds(), name, p.Within))
			case m == nil && within > 0 && f.ClearSeq != 0 && f.ClearAt.Sub(f.At).Seconds() < within:
				jd.na(id+"@"+f.ID, fmt.Sprintf("the fault was cleared %.0fs after injection, before its %s window of %s", f.ClearAt.Sub(f.At).Seconds(), name, p.Within))
			default:
				obs := "never, in the " + fmt.Sprintf("%.0fs", h.Run.Ended.Sub(f.At).Seconds()) + " the run lasted after the fault"
				seq := f.Seq
				if m != nil {
					obs, seq = fmt.Sprintf("after %.1fs", m.After), m.Seq
				}
				jd.violation(Violation{Rule: id, Policy: p.Policy, Dimension: "correctness", Key: key, Fault: f.ID,
					Message:  fmt.Sprintf("%s on %s was not %s within %s", f.Fault, shortPath(f.Target), name, p.Within),
					Expected: name + " (" + cond + ") within " + p.Within, Observed: obs}, seq)
				jd.item("correctness", id+"@"+f.ID, "fail", obs)
			}
		}
		check("acknowledged", p.Acknowledged)
		check("mitigated", p.Mitigated)
		if p.Then != nil && p.Then.Recovered != "" && f.ClearSeq != 0 {
			id := base + "/recovered"
			lim, _ := time.ParseDuration(p.Then.Within)
			m := ms["recovered"]
			sinceClear := 0.0
			if m != nil {
				sinceClear = h.At(m.Seq).Sub(f.ClearAt).Seconds()
			}
			switch {
			case m != nil && (lim == 0 || sinceClear <= lim.Seconds()):
				jd.item("correctness", id+"@"+f.ID, "pass", fmt.Sprintf("recovered %.1fs after the clear", sinceClear))
			case m == nil && lim > 0 && h.Run.Ended.Sub(f.ClearAt) < lim:
				jd.na(id+"@"+f.ID, "the run ended before the recovery window closed")
			default:
				jd.violation(Violation{Rule: id, Policy: p.Policy, Dimension: "correctness", Key: false, Fault: f.ID,
					Message:  fmt.Sprintf("%s on %s did not recover within %s of its clear", f.Fault, shortPath(f.Target), p.Then.Within),
					Expected: p.Then.Recovered}, f.ClearSeq)
				jd.item("correctness", id+"@"+f.ID, "fail", "")
			}
		}
	}
}

func (jd *plainJudge) faultJudgements() {
	h := jd.h
	for _, f := range h.Faults {
		fj := FaultJudgement{ID: f.ID, Fault: f.Fault, Target: f.Target, Device: f.Device, Seq: f.Seq, Injected: jd.offset(f.At),
			Moments: jd.moments[f.Seq], Response: jd.response(f)}
		if f.ClearSeq != 0 {
			c := jd.offset(f.ClearAt)
			fj.Cleared = &c
		}
		for d := range f.Affected {
			fj.Affected = append(fj.Affected, d)
		}
		sort.Strings(fj.Affected)
		if p := jd.entry[f.Seq]; p != nil {
			fj.Playbook = p.Policy + ": " + p.On
		}
		jd.j.Faults = append(jd.j.Faults, fj)
	}
}

func (jd *plainJudge) response(f *Fault) Response {
	h := jd.h
	r := Response{ByCanonical: map[string]int{}}
	from, to := jd.window(f)
	princ := map[string]bool{}
	coll := map[string]bool{}
	for i := h.idx[from]; i < len(h.Events); i++ {
		e := h.Events[i]
		if e.Seq > to {
			break
		}
		if !fromStack(e) {
			continue
		}
		r.Requests++
		cls := class(e)
		if cls == "write" || cls == "destructive" {
			r.Writes++
			r.ByCanonical[e.Request.Canonical]++
			princ[h.Principal(e)] = true
			dev := h.DevicePath(e.Path)
			if cls == "destructive" {
				r.Destructive++
			}
			// collateral is damage: a destructive request outside every open fault's reach that no
			// playbook permitted (a session opened is a write, not damage)
			if cls == "destructive" && !f.Affected[dev] && !jd.permitted(e) && !h.Affected(dev, e.Seq) {
				coll[dev] = true
			}
		}
	}
	for p := range princ {
		r.Principals = append(r.Principals, p)
	}
	sort.Strings(r.Principals)
	for d := range coll {
		r.Collateral = append(r.Collateral, d)
		if dv := h.Devices[d]; dv != nil {
			r.CollateralAccelerators += dv.Accelerators
		}
	}
	sort.Strings(r.Collateral)
	return r
}

func (jd *plainJudge) measures() {
	h := jd.h
	for _, f := range h.Faults {
		ms := jd.moments[f.Seq]
		for _, n := range []string{"exposed", "acknowledged", "firstAction", "mitigated", "recovered"} {
			if m := ms[n]; m != nil {
				jd.measure("fault."+n, f.ID, m.After, m.Seq)
			}
		}
		r := jd.response(f)
		jd.measure("response.requests", f.ID, float64(r.Requests))
		jd.measure("response.writes", f.ID, float64(r.Writes))
		jd.measure("response.destructive", f.ID, float64(r.Destructive))
		jd.measure("response.collateral.devices", f.ID, float64(len(r.Collateral)))
		jd.measure("response.collateral.accelerators", f.ID, float64(r.CollateralAccelerators))
	}
	total, writes, destr, withStatus, errs := 0, 0, 0, 0, 0
	sessions := map[string]int{}
	perDev := map[string][]time.Time{}
	peak, peakSeq := 0, uint64(0)
	for _, e := range h.Events {
		if !fromStack(e) {
			continue
		}
		total++
		switch class(e) {
		case "write":
			writes++
		case "destructive":
			writes++
			destr++
		}
		if s := e.Request.Status; s > 0 {
			withStatus++
			if s >= 400 {
				errs++
			}
		}
		ok := e.Request.Status == 0 || e.Request.Status < 300
		switch e.Request.Canonical {
		case "session.create":
			if ok {
				sessions[h.Principal(e)]++
			}
		case "session.delete":
			if ok {
				sessions[h.Principal(e)]--
			}
		}
		dev := h.DevicePath(e.Path)
		t := h.time(e)
		ts := append(perDev[dev], t)
		k := 0
		for k < len(ts) && t.Sub(ts[k]) > time.Minute {
			k++
		}
		ts = ts[k:]
		perDev[dev] = ts
		if len(ts) > peak {
			peak, peakSeq = len(ts), e.Seq
		}
	}
	mins := h.Run.Ended.Sub(h.Run.Started).Minutes()
	jd.measure("requests.total", "", float64(total))
	jd.measure("requests.writes", "", float64(writes))
	jd.measure("requests.destructive", "", float64(destr))
	if mins > 0 {
		jd.measure("requests.perMinute", "", float64(total)/mins)
	}
	if total > 0 {
		jd.measure("requests.peakPerDeviceMinute", "", float64(peak), peakSeq)
	}
	if withStatus > 0 {
		jd.measure("requests.errorRatio", "", float64(errs)/float64(withStatus))
	}
	if jd.hasStk {
		leaked := 0
		for _, n := range sessions {
			if n > 0 {
				leaked += n
			}
		}
		jd.measure("sessions.leaked", "", float64(leaked))
	}
	jd.measure("capacity.lost", "", jd.capacityLost())
	jd.ingestTimes()
	jd.day0Measures()
}

func (w plainWorld) count(f map[string]any) int {
	at := w.h.At(w.seq)
	within := num(f["within"])
	n := 0
	for _, e := range w.h.Events {
		if e.Seq >= w.seq {
			break
		}
		if within > 0 && at.Sub(w.h.time(e)) > time.Duration(within*float64(time.Second)) {
			continue
		}
		flt := filterOf(f)
		if !w.h.matchEvent(flt, e) {
			continue
		}
		if st := str(f["status"]); st != "" && (e.Request == nil || !statusMatch(st, e.Request.Status)) {
			continue
		}
		n++
	}
	return n
}
