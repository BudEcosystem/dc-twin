package critic

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/expr"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/selector"
	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/interpreter"
)

// StandardAliases are the aliases policies and the scenario library read a stack through
// (17 — Standard aliases).
var StandardAliases = []string{"machine", "alerts", "allocation", "allocatable", "node", "workload"}

// modelFuncs are the member functions a condition may call besides the aliases.
var modelFuncs = []string{"device", "affected", "openFaults", "bySerial", "count", "state", "holders", "selects"}

// world is what a condition reads: the run as of one event (history) or the twin now (live).
type world interface {
	device(path string) map[string]any
	affected(path string) bool
	openFaults(filter map[string]any) []any
	bySerial(serial string) map[string]any
	count(filter map[string]any) int
	state(path, field string) any
	holders(field string, value any) []any
	accessor(alias string, args map[string]any) (any, bool)
}

// evaluator compiles each condition once; its functions read whichever world is current, so
// evaluations are serialised.
type evaluator struct {
	mu      sync.Mutex
	env     *cel.Env
	progs   map[string]*program
	reads   map[string]bool // the functions that read the world
	cur     world
	aliases []string
}

type program struct {
	run cel.Program
	err error
	// field is the request's field the condition reads when it reads nothing else, so that one
	// answer serves every request with the same value of it (answers); empty otherwise
	field   string
	answers map[string]bool
}

func newEvaluator(extra []string) (*evaluator, error) {
	x := &evaluator{progs: map[string]*program{}, reads: map[string]bool{}}
	seen := map[string]bool{}
	for _, a := range append(append([]string{}, StandardAliases...), extra...) {
		if !seen[a] && a != "" {
			seen[a] = true
			x.aliases = append(x.aliases, a)
		}
	}
	sort.Strings(x.aliases)
	var opts []cel.EnvOption
	for _, v := range expr.CriticVars {
		opts = append(opts, cel.Variable(v, cel.DynType))
	}
	bind := func(name string, fn func(arg any) any) cel.EnvOption {
		x.reads[name] = true
		return cel.Function(name, cel.MemberOverload("member_"+name, []*cel.Type{cel.DynType, cel.DynType}, cel.DynType,
			cel.BinaryBinding(func(_ ref.Val, arg ref.Val) ref.Val {
				if x.cur == nil {
					return types.NewErr("no world")
				}
				return types.DefaultTypeAdapter.NativeToValue(fn(expr.Arg(arg)))
			})))
	}
	opts = append(opts,
		bind("device", func(a any) any { return x.cur.device(str(a)) }),
		bind("affected", func(a any) any { return x.cur.affected(str(a)) }),
		bind("openFaults", func(a any) any { return x.cur.openFaults(mapOf(a)) }),
		bind("bySerial", func(a any) any { return x.cur.bySerial(str(a)) }),
		bind("count", func(a any) any { return x.cur.count(mapOf(a)) }),
		bind("state", func(a any) any { m := mapOf(a); return x.cur.state(str(m["path"]), str(m["field"])) }),
		bind("holders", func(a any) any { m := mapOf(a); return x.cur.holders(str(m["field"]), m["value"]) }),
		bind("selects", func(a any) any { m := mapOf(a); return selectorMatch(str(m["selector"]), str(m["path"])) }),
	)
	for _, al := range x.aliases {
		al := al
		opts = append(opts, bind(al, func(a any) any {
			args, ok := a.(map[string]any)
			if !ok {
				args = map[string]any{"id": a}
			}
			v, ok := x.cur.accessor(al, args)
			if !ok || v == nil {
				return map[string]any{}
			}
			return v
		}))
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, err
	}
	x.env = env
	return x, nil
}

// program compiles a condition the first time it is asked for. What does not compile is kept too:
// a playbook's selector may be a literal, tried as CEL on every request it is compared with.
func (x *evaluator) program(src string) *program {
	p := x.progs[src]
	if p == nil {
		p = &program{answers: map[string]bool{}}
		p.run, p.err = x.compile(src, p)
		x.progs[src] = p
	}
	return p
}

func (x *evaluator) compile(src string, into *program) (cel.Program, error) {
	ast, iss := x.env.Compile(src)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("CEL %q: %w", src, iss.Err())
	}
	into.field = x.requestFieldOf(ast.NativeRep().Expr())
	// a constant pattern given to matches() is compiled here, not on every evaluation; a bad one
	// stays what it was without this, an error when the condition is evaluated
	if p, err := x.env.Program(ast, cel.OptimizeRegex(interpreter.MatchesRegexOptimization)); err == nil {
		return p, nil
	}
	return x.env.Program(ast)
}

// requestFieldOf is the field of `event` a condition reads, when it is one of a request's own and
// the condition reads nothing else: no other field or variable, and no function that reads the
// run.
func (x *evaluator) requestFieldOf(e celast.Expr) string {
	field, only := "", true
	events := 0 // uses of the variable other than to read the field
	celast.PreOrderVisit(e, celast.NewExprVisitor(func(e celast.Expr) {
		switch e.Kind() {
		case celast.IdentKind:
			events++
			only = only && e.AsIdent() == "event"
		case celast.SelectKind:
			s := e.AsSelect()
			if s.Operand().Kind() != celast.IdentKind {
				return
			}
			events-- // its variable is visited next
			_, known := requestField(&schema.EventRequest{}, s.FieldName())
			only = only && known && !s.IsTestOnly() && (field == "" || field == s.FieldName())
			field = s.FieldName()
		case celast.CallKind:
			only = only && !x.reads[e.AsCall().FunctionName()]
		}
	}))
	if !only || events != 0 {
		return ""
	}
	return field
}

// requestField is a field of a request as EventView gives it, as text.
func requestField(r *schema.EventRequest, name string) (string, bool) {
	switch name {
	case "target":
		return r.Target, true
	case "canonical":
		return r.Canonical, true
	case "protocol":
		return r.Protocol, true
	case "method":
		return r.Method, true
	case "status":
		return strconv.Itoa(r.Status), true
	}
	return "", false
}

// maxAnswers bounds the answers kept per condition: a run may never repeat a URL.
const maxAnswers = 1 << 16

// truthOf is truth for a condition about an event, whose variables are built only if the answer is
// not known from a request alike in all the condition reads.
func (x *evaluator) truthOf(src string, w world, e schema.Event, vars func() map[string]any) bool {
	x.mu.Lock()
	p := x.program(src)
	x.mu.Unlock()
	if p.field == "" || e.Request == nil {
		ok, _ := x.truth(src, w, vars())
		return ok
	}
	value, _ := requestField(e.Request, p.field)
	ok, known := p.answers[value]
	if !known {
		ok, _ = x.truth(src, w, vars())
		if len(p.answers) < maxAnswers {
			p.answers[value] = ok
		}
	}
	return ok
}

// check type-checks a condition.
func (x *evaluator) check(src string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.program(src).err
}

// value evaluates a condition in a world with variables.
func (x *evaluator) value(src string, w world, vars map[string]any) (any, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.program(src)
	if p.err != nil {
		return nil, p.err
	}
	act := map[string]any{"model": map[string]any{}, "accessors": map[string]any{}, "events": map[string]any{}}
	for _, v := range expr.CriticVars {
		if _, ok := act[v]; !ok {
			act[v] = nil
		}
	}
	for k, v := range vars {
		act[k] = v
	}
	x.cur = w
	defer func() { x.cur = nil }()
	out, _, err := p.run.Eval(act)
	if err != nil {
		return nil, err
	}
	return expr.Arg(out), nil
}

// truth evaluates a boolean condition; an error (a missing field, an accessor not answered) is
// false, with the error.
func (x *evaluator) truth(src string, w world, vars map[string]any) (bool, error) {
	if strings.TrimSpace(src) == "" {
		return true, nil
	}
	v, err := x.value(src, w, vars)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("CEL %q: want bool, got %T", src, v)
	}
	return b, nil
}

// text evaluates an expression that gives a selector or a name; one that does not compile as
// CEL is taken literally (`on: "a03/**"`).
func (x *evaluator) text(src string, w world, vars map[string]any) string {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	v, err := x.value(src, w, vars)
	if err != nil {
		return src
	}
	return str(v)
}

// usesAccessors reports whether a condition reads the stack.
func usesAccessors(src string) bool { return strings.Contains(src, "accessors.") }

// ---------------------------------------------------------------- the history world

type histWorld struct {
	h     *History
	seq   uint64
	ahead time.Duration // how far after the event an accessor answer still counts
}

func (w histWorld) device(p string) map[string]any { return w.h.View(p, w.seq) }
func (w histWorld) affected(p string) bool         { return w.h.Affected(p, w.seq) }

func (w histWorld) openFaults(f map[string]any) []any {
	out := []any{}
	for _, x := range w.h.Faults {
		if !x.openAt(w.seq) {
			continue
		}
		if g := str(f["fault"]); g != "" && !globAny(g, x.Fault) {
			continue
		}
		if r := str(f["rack"]); r != "" && r != x.Rack && r != x.RackName {
			continue
		}
		if d := str(f["device"]); d != "" && d != x.Device {
			continue
		}
		out = append(out, x.view())
	}
	return out
}

func (w histWorld) bySerial(s string) map[string]any {
	if p, ok := w.h.bySerial[s]; ok {
		return w.h.View(p, w.seq)
	}
	return map[string]any{}
}

func (w histWorld) state(p, field string) any {
	v, _ := w.h.State(p, field, w.seq)
	return v
}

// holders are the devices whose state field holds value as of this event, in path order: the
// switches that report a hostname, say, so a rule can ask whether another already holds it
// (policies/day0/fabric.yaml, 18 — Judging). Values compare as text.
func (w histWorld) holders(field string, value any) []any {
	want := fmt.Sprint(value)
	seen := map[string]bool{}
	check := func(p string) {
		if v, ok := w.h.State(p, field, w.seq); ok && v != nil && fmt.Sprint(v) == want {
			seen[w.h.DevicePath(p)] = true
		}
	}
	for p := range w.h.timeline {
		check(p)
	}
	for p := range w.h.init {
		check(p)
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]any, 0, len(paths))
	for _, p := range paths {
		out = append(out, p)
	}
	return out
}

// count counts the run's events before this one that match: kind, canonical, class, from, on
// (a selector), status ("2xx", "4xx", or a code), within (seconds back).
func (w histWorld) count(f map[string]any) int {
	before := span(w.h.matching(filterOf(f)), 0, w.h.seqFrom(0, w.seq))
	within := num(f["within"])
	if within <= 0 {
		return len(before)
	}
	at, back := w.h.At(w.seq), time.Duration(within*float64(time.Second))
	recent := func(k int) bool { return at.Sub(w.h.times[before[k]]) <= back }
	if w.h.steady {
		return len(before) - sort.Search(len(before), recent)
	}
	n := 0
	for k := range before {
		if recent(k) {
			n++
		}
	}
	return n
}

func (w histWorld) accessor(alias string, args map[string]any) (any, bool) {
	target := w.h.Run.Aliases[alias]
	if target == "" {
		return nil, false
	}
	v, ok := w.h.Accessor(target, args, w.seq, w.ahead)
	return w.h.standardise(alias, v), ok
}

// standardise adds the standard vocabulary's state to a machine's answer (StateMap).
func (h *History) standardise(alias string, v any) any {
	m, ok := v.(map[string]any)
	if !ok || alias != "machine" {
		return v
	}
	st := str(m["state"])
	out := make(map[string]any, len(m)+1)
	for k, x := range m {
		out[k] = x
	}
	if s, ok := h.Run.StateMap[st]; ok {
		out["standardState"] = s
	} else {
		out["standardState"] = st
	}
	return out
}

// ---------------------------------------------------------------- matching

func filterOf(m map[string]any) eventFilter {
	return eventFilter{Kind: str(m["kind"]), Canonical: str(m["canonical"]), Class: str(m["class"]), From: str(m["from"]),
		Principal: str(m["principal"]), On: str(m["on"]), Field: str(m["field"]), To: m["to"], Status: str(m["status"])}
}

type eventFilter struct {
	Kind, Canonical, Class, From, Principal, On, Field, Status string
	To                                                         any
}

// matchEvent reports whether an event passes a filter. Canonical and class take globs with |
// alternatives; On is a selector.
func (h *History) matchEvent(f eventFilter, ev schema.Event) bool {
	if f.Kind != "" && !globAny(f.Kind, ev.Kind) {
		return false
	}
	if f.Canonical != "" && (ev.Request == nil || !globAny(f.Canonical, ev.Request.Canonical)) {
		return false
	}
	if f.Class != "" && (ev.Request == nil || !globAny(f.Class, class(ev))) {
		return false
	}
	if f.From != "" && !globAny(f.From, ev.Source.Class) {
		return false
	}
	if f.Principal != "" && !globAny(f.Principal, h.Principal(ev)) {
		return false
	}
	if f.Field != "" && (ev.State == nil || !globAny(f.Field, ev.State.Field)) {
		return false
	}
	if f.To != nil && (ev.State == nil || fmt.Sprint(ev.State.To) != fmt.Sprint(f.To)) {
		return false
	}
	if f.Status != "" && (ev.Request == nil || !statusMatch(f.Status, ev.Request.Status)) {
		return false
	}
	if f.On != "" && !h.matchSelector(f.On, h.DevicePath(ev.Path)) && !h.matchSelector(f.On, ev.Path) {
		return false
	}
	return true
}

// matchSelector matches a path against a selector, its ?class= filter included.
func (h *History) matchSelector(sel, p string) bool {
	s, ok := h.selectors[sel]
	if !ok {
		s, _ = selector.Parse(sel)
		h.selectors[sel] = s
	}
	if s == nil || !s.MatchPath(p) {
		return false
	}
	if len(s.Filter) == 0 {
		return true
	}
	d := h.Devices[p]
	return s.MatchAttrs(func(k string) []string {
		if d == nil {
			return nil
		}
		switch k {
		case "class":
			return []string{d.Class}
		case "fidelity":
			return []string{d.Fidelity}
		case "rack":
			return []string{d.RackName}
		}
		return nil
	})
}

func selectorMatch(sel, p string) bool {
	s, err := selector.Parse(sel)
	return err == nil && s.MatchPath(p)
}

// globAny matches a value against globs separated by |.
func globAny(pattern, v string) bool {
	for _, alt := range strings.Split(pattern, "|") {
		alt = strings.TrimSpace(alt)
		if alt == v {
			return true
		}
		if ok, _ := path.Match(alt, v); ok {
			return true
		}
		if strings.HasSuffix(alt, "*") && strings.HasPrefix(v, strings.TrimSuffix(alt, "*")) {
			return true
		}
	}
	return false
}

func statusMatch(want string, got int) bool {
	if strings.HasSuffix(want, "xx") && len(want) == 3 {
		return got/100 == int(want[0]-'0')
	}
	return fmt.Sprint(got) == want
}

func fromSchema(f schema.EventFilter) eventFilter {
	return eventFilter{Kind: f.Kind, Canonical: f.Canonical, Class: f.Class, From: f.From, Principal: f.Principal, On: f.On, Field: f.Field, To: f.To}
}
