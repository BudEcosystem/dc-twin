package engine

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/pack"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/selector"
)

// ActiveFault is one injected fault and what it contributes to derived state. Faults never
// reach into a protocol: adapters see their effects through the model (08).
type ActiveFault struct {
	ID string
	// Group is the id the fault was injected under when one inject named several targets (each
	// then gets "<group>-<n>"); clearing the group's id clears them all.
	Group     string
	Fault     string
	Title     string
	Target    string
	Device    *model.Device
	Component *model.Component
	Port      *model.Port
	// System is the storage system a storageSystem-target fault is on; Device is then its first
	// node, which anchors it (its fidelity) but takes none of its effects.
	System     *model.StorageSystem
	Params     map[string]any
	Since      time.Time
	Seq        uint64
	Spec       *schema.FaultSpec
	Source     schema.EventSource
	Parent     string // a propagated fault's parent id
	Health     string
	State      string
	Sets       map[string]any
	PortsDown  []*model.Port
	LinksDown  []*model.Link
	NotApplied []string // effects that do not apply at this fidelity (kernelLog, shim at model)
	clearTimer uint64

	// swaps are the cable pairs a generic/cabling cable-swap fault exchanged (link swapWith),
	// undone when it clears.
	swaps []cableSwap
}

// FaultView is what the API and scenarios see of an active fault.
type FaultView struct {
	ID, Fault, Title, Target, Since, Parent string
	NotApplied                              []string
}

func (f *ActiveFault) View() FaultView {
	return FaultView{ID: f.ID, Fault: f.Fault, Title: f.Title, Target: f.Target, Since: f.Since.Format(time.RFC3339), Parent: f.Parent, NotApplied: f.NotApplied}
}

// faultsNear is a part of the active faults, in their order, that holds all those of a device, its
// components and its ports. A derivation asks for every device and component: with many faults
// active, going over all of them each time held the write lock for a third of every tick.
func (e *Engine) faultsNear(d *model.Device) []*ActiveFault {
	if len(e.faults) <= 8 {
		return e.faults // sooner looked at than looked up
	}
	return e.faultsAt[d]
}

func (e *Engine) faultsOn(d *model.Device) []*ActiveFault {
	var out []*ActiveFault
	for _, f := range e.faultsNear(d) {
		if f.Device == d && f.Component == nil && f.Port == nil && f.System == nil {
			out = append(out, f)
		}
	}
	return out
}

func (e *Engine) faultsOnComponent(c *model.Component) []*ActiveFault {
	var out []*ActiveFault
	for _, f := range e.faultsNear(c.Device) {
		if f.Component == c {
			out = append(out, f)
		}
	}
	return out
}

// faultsTouching returns every fault on a device, its components or its ports.
func (e *Engine) faultsTouching(d *model.Device) []*ActiveFault {
	var out []*ActiveFault
	for _, f := range e.faultsNear(d) {
		if f.Device == d && f.System == nil {
			out = append(out, f)
		}
	}
	return out
}

// Inject applies a fault from a catalogue to every target the selector names.
func (e *Engine) Inject(sel, faultID string, params map[string]any, id string, src schema.EventSource) ([]FaultView, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fs, err := e.injectLocked(sel, faultID, params, id, src, 0)
	var out []FaultView
	for _, f := range fs {
		out = append(out, f.View())
	}
	return out, err
}

func (e *Engine) injectLocked(selStr, faultID string, params map[string]any, id string, src schema.EventSource, cause uint64) ([]*ActiveFault, error) {
	ref, ok := e.Reg.Faults[faultID]
	if !ok {
		return nil, fmt.Errorf("fault %q is in no pinned catalogue", faultID)
	}
	targets, err := e.faultTargets(selStr, ref)
	if err != nil {
		return nil, err
	}
	catalogue := ref.Catalogue.Metadata.Name
	var out []*ActiveFault
	for i, tg := range targets {
		if tg.s != nil && !slices.Contains(tg.s.Faults, catalogue) {
			return out, fmt.Errorf("fault %s refused on %s: template %s does not list catalogue %s (a strict allow-list)", faultID, tg.path, tg.s.Template, catalogue)
		}
		if tg.s == nil && !allowed(tg.d, catalogue) {
			return out, fmt.Errorf("fault %s refused on %s: profile %s does not list catalogue %s (a strict allow-list)", faultID, tg.path, tg.d.ProfileName, catalogue)
		}
		fid := id
		if fid == "" || len(targets) > 1 {
			e.faultSeq++
			fid = fmt.Sprintf("f%d", e.faultSeq)
			if id != "" {
				fid = fmt.Sprintf("%s-%d", id, i+1)
			}
		}
		group := ""
		if id != "" && len(targets) > 1 {
			group = id
		}
		f := &ActiveFault{ID: fid, Group: group, Fault: faultID, Title: ref.Spec.Title, Target: tg.path, Device: tg.d, Component: tg.c, Port: tg.p, System: tg.s,
			Params: resolveParams(ref.Spec, params), Since: e.now, Spec: ref.Spec, Source: src, Sets: map[string]any{}}
		f.Seq = e.commit(schema.Event{Kind: "fault", Source: src, Path: tg.path, Cause: cause, Severity: "Warning",
			Message: "inject " + faultID + ": " + ref.Spec.Title, Data: map[string]any{"fault": faultID, "id": fid, "params": f.Params}})
		e.writeFaults(f, append(e.faults, f))
		e.applyEffects(f)
		if tg.c == nil && tg.p == nil && tg.s == nil && tg.d.HasBMC() && !e.bmcAvailable(tg.d) {
			// a fault that hangs or resets the BMC (generic/bmc/unreachable, generic/bmc/reset)
			// takes it down as a reset does: the update tasks it was running are lost (D53)
			e.abortFirmwareTasks(tg.d, "the management controller became unavailable ("+faultID+")", f.Seq)
		}
		if ref.Spec.Clears.After != "" {
			if d, err := time.ParseDuration(ref.Spec.Clears.After); err == nil {
				ff := f
				f.clearTimer = e.after(d, "fault-clear", func() { e.clearLocked(ff, "after", behaviourSrc, 0) })
			}
		}
		out = append(out, f)
	}
	e.rollup(out[0].Seq)
	e.evalDomains(out[0].Seq)
	return out, nil
}

func describeTarget(t schema.FaultTarget) string {
	switch {
	case t.Port:
		return "port"
	case t.Component != "":
		return "component of kind " + t.Component
	case t.Device != "":
		return "device of class " + t.Device
	case t.DeviceWith == "breaker":
		return "power-chain node (UPS, busway or panel)"
	case t.DeviceWith == "host":
		return "host (server or compute tray)"
	case t.DeviceWith != "":
		return "device with a " + t.DeviceWith
	}
	return "device"
}

func allowed(d *model.Device, catalogue string) bool {
	for _, c := range d.Profile.Spec.Faults {
		if c == catalogue {
			return true
		}
	}
	return false
}

func hasSensorSource(d *model.Device, src string) bool {
	for _, s := range d.Profile.Spec.Sensors {
		if s.Source == src {
			return true
		}
	}
	return false
}

func resolveParams(f *schema.FaultSpec, given map[string]any) map[string]any {
	out := map[string]any{}
	for k, decl := range f.Params {
		out[k] = decl.Default
	}
	for k, v := range given {
		out[k] = v
	}
	return out
}

var paramRe = regexp.MustCompile(`\{([a-zA-Z]+)\}`)

func (f *ActiveFault) subst(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	out := paramRe.ReplaceAllStringFunc(s, func(m string) string {
		k := m[1 : len(m)-1]
		if pv, ok := f.Params[k]; ok {
			return fmt.Sprint(pv)
		}
		switch k {
		case "component":
			if f.Component != nil {
				return f.Component.Name
			}
		case "index":
			if f.Component != nil {
				return strconv.Itoa(f.Component.Index)
			}
		case "bay":
			if f.Component != nil && f.Component.Drive != nil {
				return strconv.Itoa(f.Component.Drive.Bay)
			}
		case "pci":
			if f.Component != nil {
				return fmt.Sprintf("0000:%02x:00.0", 0x18+f.Component.Index*0x10)
			}
		}
		return m
	})
	if n, err := strconv.ParseFloat(out, 64); err == nil && out != s {
		return n
	}
	return out
}

func (e *Engine) applyEffects(f *ActiveFault) {
	level := f.Device.Fidelity
	for _, eff := range f.Spec.Effects {
		for verb, body := range eff {
			m, _ := body.(map[string]any)
			if at, ok := m["appliesAt"].([]any); ok && !containsAny(at, level) {
				f.NotApplied = append(f.NotApplied, fmt.Sprintf("%s (applies at %v; device is %s)", verb, at, level))
				continue
			}
			switch verb {
			case "set":
				for k, v := range m {
					v = f.subst(v)
					switch k {
					case "health":
						f.Health = fmt.Sprint(v)
					case "state":
						f.State = fmt.Sprint(v)
					default:
						k2 := fmt.Sprint(f.subst(k))
						if strings.HasPrefix(k2, "firmware.") && k2 != "firmware.failNext" {
							comp := strings.TrimPrefix(k2, "firmware.")
							if fw := f.Device.State.Firmware[comp]; fw != nil {
								old := fw.Version
								fw.Version = fmt.Sprint(v)
								e.stateEvent(f.Device.Path, "firmware."+comp, old, fw.Version, schema.EventSource{Class: "twin", Principal: "fault"}, f.Seq, "Warning")
							}
							continue
						}
						if k2 == "account.passwordChangeRequired" {
							for i := range f.Device.State.Accounts {
								if f.Device.State.Accounts[i].User == f.Device.Identity.BMCUser {
									f.Device.State.Accounts[i].PasswordChangeRequired = true
								}
							}
							e.stateEvent(f.Device.Path, "account.passwordChangeRequired", false, true, schema.EventSource{Class: "twin", Principal: "fault"}, f.Seq, "Warning")
							e.nvramChanged(f.Device)
							continue
						}
						if k2 == "account.rotate" {
							for i := range f.Device.State.Accounts {
								if f.Device.State.Accounts[i].User == f.Device.Identity.BMCUser {
									f.Device.State.Accounts[i].Password = fmt.Sprintf("oob-%d-%s", f.Seq, f.Device.Identity.BMCPassword[:6])
								}
							}
							e.stateEvent(f.Device.Path, "account.password", nil, "[rotated out of band]", schema.EventSource{Class: "twin", Principal: "fault"}, f.Seq, "Warning")
							e.nvramChanged(f.Device)
							continue
						}
						if strings.HasPrefix(k2, "loop.") {
							if lp := e.loopOf(f.Device); lp != nil {
								if k2 == "loop.flow" {
									lp.Flow = v == true || fmt.Sprint(v) == "true"
									if !lp.Flow {
										e.flowLost[lp.Name] = e.now
									}
								}
							}
						}
						f.Sets[k2] = v
					}
				}
			case "counter":
				for k, v := range m {
					n := 1.0
					if s, ok := f.subst(v).(string); ok {
						n, _ = strconv.ParseFloat(strings.TrimPrefix(s, "+"), 64)
					} else if x, ok := f.subst(v).(float64); ok {
						n = x
					}
					if f.Component != nil {
						f.Component.State.Counters[k] += n
					} else {
						f.Device.State.Counters[k] += n
					}
				}
			case "ports":
				owner, _ := m["owner"].(string)
				kind, _ := m["kind"].(string)
				var cands []*model.Port
				if owner == "self" && f.Component != nil {
					cands = f.Component.Ports
				} else {
					cands = f.Device.Ports
				}
				idx := -1
				if iv, ok := m["index"]; ok {
					if n, err := strconv.Atoi(fmt.Sprint(f.subst(iv))); err == nil {
						idx = n
					}
				}
				for i, p := range cands {
					if kind != "" && p.Kind != kind {
						continue
					}
					if idx >= 0 && i != idx {
						continue
					}
					f.PortsDown = append(f.PortsDown, p)
				}
				e.stateEvent(f.Target, "ports", nil, fmt.Sprintf("%d ports down", len(f.PortsDown)), schema.EventSource{Class: "twin", Principal: "fault"}, f.Seq, "Warning")
			case "link":
				if w, ok := m["swapWith"]; ok {
					e.swapLinks(f, fmt.Sprint(f.subst(w)))
					break
				}
				if f.Port != nil && f.Port.Link != nil && fmt.Sprint(m["state"]) == "down" {
					l := f.Port.Link
					if l.Up {
						l.Up = false
						f.LinksDown = append(f.LinksDown, l)
						e.stateEvent(l.ID, "link", "up", "down", schema.EventSource{Class: "twin", Principal: "fault"}, f.Seq, "Warning")
					}
				}
			case "kernelLog", "shim":
				// applies only inside a vm host (appliesAt): there the in-host agent delivers a
				// kernelLog line into the guest's kernel log (internal/inhost); at model it is
				// recorded on the model only
				if f.Device != nil && f.Device.Fidelity == "vm" && verb == "kernelLog" {
					break
				}
				f.NotApplied = append(f.NotApplied, verb+" (recorded on the model only)")
			case "redfish.logEntry":
				msg := fmt.Sprint(f.subst(m["message"]))
				e.addLog(f.Device, fmt.Sprint(m["severity"]), msg, fmt.Sprint(m["messageId"]), "SEL", f.Seq)
			case "redfish.property":
				f.Sets["redfish:"+fmt.Sprint(m["path"])+"#"+fmt.Sprint(m["property"])] = f.subst(m["value"])
			case "bms":
				point := fmt.Sprint(m["point"])
				if bm := f.Device.Profile.Spec.BMS; bm != nil {
					for _, p := range bm.Points {
						if p.Name == point {
							v := f.subst(m["value"])
							if v == true {
								v = 1.0
							} else if v == false {
								v = 0.0
							}
							f.Sets["sensor."+p.Sensor] = v
						}
					}
				}
			case "power.loss":
				defer e.recomputePower(f.Seq)
			case "propagate":
				e.propagate(f, fmt.Sprint(body))
			case "attestation":
				f.Sets["attestation"] = m["result"]
			case "storage":
				// on a storage system (storagesys.go reads them): usedPercent, offline, nodeDown,
				// alert and severity
				for k, v := range m {
					f.Sets["storage."+k] = f.subst(v)
				}
			default:
				f.NotApplied = append(f.NotApplied, "unknown effect "+verb)
			}
			// after each effect: a later one may roll up (propagate) before this inject does
			e.touch(f.Device)
		}
	}
}

func containsAny(list []any, s string) bool {
	for _, x := range list {
		if fmt.Sprint(x) == s {
			return true
		}
	}
	return false
}

func (e *Engine) loopOf(d *model.Device) *model.Loop {
	if lp, ok := e.M.Loops[d.Name]; ok {
		return lp
	}
	if r := d.RackOf(); r != nil {
		return r.Loop
	}
	return nil
}

// propagate applies the rack format's propagation rule for a facility fault.
func (e *Engine) propagate(f *ActiveFault, kind string) {
	r := f.Device.RackOf()
	if r == nil {
		return
	}
	for _, rule := range r.Format.Spec.Propagation[kind] {
		if rule.To == "" || rule.Effect == "" || !selector.Glob(rule.From, f.Device.Name) {
			continue
		}
		var parts []string
		for _, p := range strings.Fields(rule.To) {
			parts = append(parts, r.Path+"/"+p)
		}
		children, err := e.injectLocked(strings.Join(parts, " "), rule.Effect, nil, f.ID+"-prop", schema.EventSource{Class: "twin", Principal: "propagation"}, f.Seq)
		if err != nil {
			e.commit(schema.Event{Kind: "twin", Source: behaviourSrc, Path: f.Target, Message: "propagation: " + err.Error()})
		}
		for _, c := range children {
			c.Parent = f.ID
		}
	}
}

// Clear removes faults by id, or every fault on the targets a selector names.
func (e *Engine) Clear(idOrSelector string, faultID string, src schema.EventSource) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var hit []*ActiveFault
	for _, f := range e.faults {
		// an id names one fault, or the group one inject made across several targets (their
		// propagated children go with them, below). A prefix match cleared an unrelated fault
		// whose id began with this one's (found by compat/metal3).
		if f.ID == idOrSelector || (f.Group != "" && f.Group == idOrSelector) {
			hit = append(hit, f)
		}
	}
	if len(hit) == 0 {
		sel, err := selector.Parse(idOrSelector)
		if err != nil {
			return 0, err
		}
		for _, f := range e.faults {
			if (faultID == "" || f.Fault == faultID) && (sel.MatchPath(f.Target) || sel.MatchPort(f.Target)) {
				hit = append(hit, f)
			}
		}
	}
	if len(hit) == 0 {
		return 0, fmt.Errorf("no active fault matches %q", idOrSelector)
	}
	for _, f := range hit {
		if f.Spec.Clears.Manual || src.Class == "twin" {
			e.clearLocked(f, "manual", src, 0)
		} else {
			return 0, fmt.Errorf("fault %s does not clear manually; it clears on %v", f.Fault, f.Spec.Clears.Triggers())
		}
	}
	return len(hit), nil
}

func (e *Engine) clearLocked(f *ActiveFault, why string, src schema.EventSource, cause uint64) {
	idx := -1
	for i, x := range e.faults {
		if x == f {
			idx = i
		}
	}
	if idx < 0 {
		return
	}
	e.writeFaults(f, append(e.faults[:idx], e.faults[idx+1:]...))
	e.cancel(f.clearTimer)
	c := e.commit(schema.Event{Kind: "fault", Source: src, Path: f.Target, Cause: cause,
		Message: "clear " + f.Fault + " (" + why + ")", Data: map[string]any{"fault": f.Fault, "id": f.ID, "cleared": why}})
	for _, l := range f.LinksDown {
		l.Up = true
		e.stateEvent(l.ID, "link", "down", "up", behaviourSrc, c, "")
	}
	e.unswapLinks(f, c)
	if lp := e.loopOf(f.Device); lp != nil {
		if _, ok := f.Sets["loop.flow"]; ok {
			lp.Flow = true
			delete(e.flowLost, lp.Name)
		}
	}
	// propagated children go with their parent
	for _, x := range append([]*ActiveFault{}, e.faults...) {
		if x.Parent == f.ID {
			e.clearLocked(x, "parent cleared", src, c)
		}
	}
	_, out := f.Sets["output"]
	_, brk := f.Sets["breaker"]
	if out || brk {
		e.recomputePower(c)
	}
	for k := range f.Sets {
		if strings.HasPrefix(k, "outlet.") {
			e.recomputePower(c)
			break
		}
	}
	e.rollup(c)
	e.evalDomains(c)
}

// fireTrigger clears faults whose catalogue entry clears on the trigger.
func (e *Engine) fireTrigger(d *model.Device, trigger string, cause uint64) {
	for _, f := range append([]*ActiveFault{}, e.faults...) {
		if f.Device != d {
			continue
		}
		for _, t := range f.Spec.Clears.Triggers() {
			if t == trigger {
				e.clearLocked(f, trigger, behaviourSrc, cause)
			}
		}
	}
}

// Faults lists active faults whose target matches the selector (all when empty).
func (e *Engine) Faults(sel string) []FaultView {
	e.mu.RLock()
	defer e.mu.RUnlock()
	s, _ := selector.Parse(sel)
	var out []FaultView
	for _, f := range e.faults {
		if sel == "" || s.MatchPath(f.Target) || s.MatchPort(f.Target) || (f.System == nil && s.MatchPath(f.Device.Path)) {
			out = append(out, f.View())
		}
	}
	return out
}

// Catalogue returns the fault reference for an id.
func (e *Engine) Catalogue(id string) *pack.FaultRef { return e.Reg.Faults[id] }

// BMCBehaviour reports what faults do to a BMC's answers: availability, added latency and
// the share of requests answered with 500.
func (e *Engine) BMCBehaviour(d *model.Device) (up bool, latency time.Duration, errorPercent int) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.bmcAvailable(d), e.bmcLatency(d), e.bmcErrors(d)
}

func (e *Engine) bmcAvailable(d *model.Device) bool {
	if !d.State.AC || !d.State.BMCUp {
		return false
	}
	for _, f := range e.faultsOn(d) {
		if v, ok := f.Sets["bmc"]; ok && (v == "unavailable" || v == "resetting") {
			return false
		}
	}
	return true
}

func (e *Engine) bmcLatency(d *model.Device) time.Duration {
	for _, f := range e.faultsOn(d) {
		if v, ok := f.Sets["bmc.latencyMs"]; ok {
			n, _ := strconv.ParseFloat(fmt.Sprint(v), 64)
			return time.Duration(n) * time.Millisecond
		}
	}
	return 0
}

func (e *Engine) bmcErrors(d *model.Device) int {
	for _, f := range e.faultsOn(d) {
		if v, ok := f.Sets["bmc.errorPercent"]; ok {
			n, _ := strconv.Atoi(fmt.Sprint(v))
			return n
		}
	}
	return 0
}

// PortUp reports a port's operational state: admin up, cabled link up, not forced down by a
// fault, and its device powered (management ports need only standby power).
func (e *Engine) PortUp(p *model.Port) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.portUp(p)
}

// LinkUp is whether a port has its cable as its own end sees it: cabled, the cable in, and the
// port up by admin and by every fault. Unlike PortUp it does not count the port's own device's
// power: a running machine's NIC is powered by the machine running.
func (e *Engine) LinkUp(p *model.Port) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return p.Link != nil && e.cableUp(p)
}

// cableUp is the port's admin state, its cable and its faults.
func (e *Engine) cableUp(p *model.Port) bool {
	if !p.AdminUp {
		return false
	}
	if p.Link != nil && !p.Link.Up {
		return false
	}
	for _, f := range e.faults {
		for _, x := range f.PortsDown {
			if x == p {
				return false
			}
		}
	}
	return true
}

func (e *Engine) portUp(p *model.Port) bool {
	if !e.cableUp(p) {
		return false
	}
	d := p.Device
	if !d.State.AC {
		return false
	}
	if p.Role != "management" && d.State.Power != model.On && d.BaseClass != "switch" {
		return false
	}
	return true
}

// FaultSets returns the effect values on a device's active faults (for adapters' overlays).
func (e *Engine) FaultSets(d *model.Device) map[string]any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := map[string]any{}
	for _, f := range e.faultsTouching(d) {
		for k, v := range f.Sets {
			out[k] = v
		}
	}
	return out
}

// target is one thing a fault lands on: a device, a component, a port or a storage system.
type target struct {
	d    *model.Device
	c    *model.Component
	p    *model.Port
	s    *model.StorageSystem
	path string
}

// faultTargets resolves a selector to the targets a fault would land on, in path order.
func (e *Engine) faultTargets(selStr string, ref *pack.FaultRef) ([]target, error) {
	sel, err := selector.Parse(selStr)
	if err != nil {
		return nil, err
	}
	t := ref.Spec.Target
	var targets []target
	switch {
	case t.StorageSystem:
		for _, s := range e.M.StorageSystems {
			if sel.MatchPath(s.Path) || selStr == s.Name || selStr == "storage/"+s.Name {
				targets = append(targets, target{d: s.Nodes[0], s: s, path: s.Path})
			}
		}
	case t.Port:
		for r, p := range e.M.Ports {
			if sel.MatchPort(r) {
				targets = append(targets, target{d: p.Device, p: p, path: r})
			}
		}
	case t.Component != "":
		for _, d := range e.M.Devices {
			for _, c := range d.Components {
				if c.Kind != t.Component || (t.Vendor != "" && c.Vendor != t.Vendor) {
					continue
				}
				if sel.MatchPath(c.Path) {
					targets = append(targets, target{d: d, c: c, path: c.Path})
				}
			}
		}
	default:
		for _, d := range e.M.Devices {
			if !sel.MatchPath(d.Path) || !sel.MatchAttrs(d.Attr) {
				continue
			}
			if t.Device != "" && d.BaseClass != t.Device {
				continue
			}
			switch t.DeviceWith {
			case "bmc":
				if !d.HasBMC() {
					continue
				}
			case "firmware":
				if len(d.Profile.Spec.Firmware) == 0 {
					continue
				}
			case "leak-detector":
				if !hasSensorSource(d, "tray-leak-detector") {
					continue
				}
			case "breaker":
				if e.M.PowerBy[d.Path] == nil {
					continue
				}
			case "host":
				if !d.IsHost() {
					continue
				}
			}
			targets = append(targets, target{d: d, path: d.Path})
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].path < targets[j].path })
	if len(targets) == 0 {
		return nil, fmt.Errorf("fault %s: selector %q matches no %s", ref.ID, selStr, describeTarget(t))
	}
	return targets, nil
}

// FaultTargets lists the targets a fault would land on and that its profile's allow-list
// admits, without injecting it: the critic's generator draws from these (17 — Campaigns).
func (e *Engine) FaultTargets(sel, faultID string) ([]string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	ref, ok := e.Reg.Faults[faultID]
	if !ok {
		return nil, fmt.Errorf("fault %q is in no pinned catalogue", faultID)
	}
	ts, err := e.faultTargets(sel, ref)
	if err != nil {
		return nil, err
	}
	catalogue := ref.Catalogue.Metadata.Name
	var out []string
	for _, tg := range ts {
		if tg.s != nil && !slices.Contains(tg.s.Faults, catalogue) || tg.s == nil && !allowed(tg.d, catalogue) {
			continue
		}
		out = append(out, tg.path)
	}
	return out, nil
}

// ---------------------------------------------------------------- as-built cabling

// cableSwap is one pair of cables a cable-swap fault exchanged. Near ends are the ports the fault
// named (its target and its `with`); the far ends are what moved: as built, a's near end reaches
// b's far end and b's near end reaches a's far end (18 — LLDP and cabling).
type cableSwap struct {
	a, b         *model.Link
	nearA, nearB *model.Port
}

var faultSrc = schema.EventSource{Class: "twin", Principal: "fault"}

// resolvePortOrLink finds what a cable-swap's `with` names: a link id, a port ref, or a selector
// naming exactly one cabled port.
func (e *Engine) resolvePortOrLink(ref string) (*model.Link, *model.Port, error) {
	if l := e.M.LinkBy[ref]; l != nil {
		return l, nil, nil
	}
	if p := e.M.Ports[ref]; p != nil {
		return p.Link, p, nil
	}
	sel, err := selector.Parse(ref)
	if err != nil {
		return nil, nil, err
	}
	var hit []*model.Port
	for r, p := range e.M.Ports {
		if sel.MatchPort(r) {
			hit = append(hit, p)
		}
	}
	if len(hit) != 1 {
		return nil, nil, fmt.Errorf("%q names %d ports, want exactly one", ref, len(hit))
	}
	return hit[0].Link, hit[0], nil
}

// swapLinks applies `link: { swapWith: <port ref or link id> }`: the target port's cable and the
// other's exchange far ends as built, while the design (the links' A, B and ID) stays as it is.
// It is what generic/cabling/cable-swap does, so a day-0 tool validating LLDP against the
// cabling plan has something to find (D78). Each link gets an `asBuilt` state event, and each of
// the four ports one naming its as-built far end, so the critic's reach of the fault covers
// every switch the swap touches. A swap that cannot apply (an uncabled port, the same cable,
// a cable already swapped) is recorded as not applied rather than failing the inject.
func (e *Engine) swapLinks(f *ActiveFault, with string) {
	if f.Port == nil || f.Port.Link == nil {
		f.NotApplied = append(f.NotApplied, "link swapWith (the target is not a cabled port)")
		return
	}
	la, nearA := f.Port.Link, f.Port
	lb, nearB, err := e.resolvePortOrLink(with)
	switch {
	case err != nil:
		f.NotApplied = append(f.NotApplied, "link swapWith: "+err.Error())
		return
	case lb == nil:
		f.NotApplied = append(f.NotApplied, "link swapWith: "+with+" is not cabled")
		return
	case lb == la:
		f.NotApplied = append(f.NotApplied, "link swapWith: "+with+" is the target's own cable")
		return
	case la.SwappedWith != nil || lb.SwappedWith != nil:
		f.NotApplied = append(f.NotApplied, "link swapWith: a cable is already swapped by another fault")
		return
	}
	if nearB == nil {
		// a link id: its near end is the one on the target's device, else its A end
		nearB = lb.A
		if lb.B.Device == nearA.Device {
			nearB = lb.B
		}
	}
	sw := cableSwap{a: la, b: lb, nearA: nearA, nearB: nearB}
	la.SwappedWith, lb.SwappedWith = lb, la
	f.swaps = append(f.swaps, sw)
	e.stateEvent(la.ID, "asBuilt", "as designed", "swapped with "+lb.ID, faultSrc, f.Seq, "Warning")
	e.stateEvent(lb.ID, "asBuilt", "as designed", "swapped with "+la.ID, faultSrc, f.Seq, "Warning")
	for _, p := range []*model.Port{nearA, la.Peer(nearA), nearB, lb.Peer(nearB)} {
		e.stateEvent(p.Ref, "asBuilt", p.Link.Peer(p).Ref, sw.peer(p).Ref, faultSrc, f.Seq, "Warning")
	}
}

// unswapLinks puts a cleared fault's swapped cables back as designed.
func (e *Engine) unswapLinks(f *ActiveFault, cause uint64) {
	for _, sw := range f.swaps {
		ports := []*model.Port{sw.nearA, sw.a.Peer(sw.nearA), sw.nearB, sw.b.Peer(sw.nearB)}
		was := make([]string, len(ports))
		for i, p := range ports {
			was[i] = sw.peer(p).Ref
		}
		sw.a.SwappedWith, sw.b.SwappedWith = nil, nil
		e.stateEvent(sw.a.ID, "asBuilt", "swapped with "+sw.b.ID, "as designed", behaviourSrc, cause, "")
		e.stateEvent(sw.b.ID, "asBuilt", "swapped with "+sw.a.ID, "as designed", behaviourSrc, cause, "")
		for i, p := range ports {
			e.stateEvent(p.Ref, "asBuilt", was[i], p.Link.Peer(p).Ref, behaviourSrc, cause, "")
		}
	}
	f.swaps = nil
}

// AsBuilt returns the link a cable is swapped with as built (generic/cabling/cable-swap), or nil
// when it is cabled as designed.
func (e *Engine) AsBuilt(l *model.Link) *model.Link {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if l == nil {
		return nil
	}
	return l.SwappedWith
}

// AsBuiltPeer returns the port p's cable reaches as built: its design peer unless a cable swap
// moved it. The substrate wires a port's veth to this, and LLDP reports it (D78).
func (e *Engine) AsBuiltPeer(p *model.Port) *model.Port {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.asBuiltPeer(p)
}

func (e *Engine) asBuiltPeer(p *model.Port) *model.Port {
	if p == nil || p.Link == nil {
		return nil
	}
	l := p.Link
	if l.SwappedWith == nil {
		return l.Peer(p)
	}
	for _, f := range e.faults {
		for _, sw := range f.swaps {
			if sw.a == l || sw.b == l {
				return sw.peer(p)
			}
		}
	}
	// swapped with no fault recording it (set on the model directly): the A ends stay
	return cableSwap{a: l, b: l.SwappedWith, nearA: l.A, nearB: l.SwappedWith.A}.peer(p)
}

// peer is the as-built far end of p, one of the swap's four ports.
func (sw cableSwap) peer(p *model.Port) *model.Port {
	near, o, oNear := sw.nearA, sw.b, sw.nearB
	if p.Link == sw.b {
		near, o, oNear = sw.nearB, sw.a, sw.nearA
	}
	if p == near {
		return o.Peer(oNear)
	}
	return oNear
}

// PortFaultSets is what the open faults that target a port itself set (a cable fault of
// generic/cabling: day0.cableFlap, day0.wrongPort, day0.speedMismatch), for the substrate that
// carries them out on the port's cable.
func (e *Engine) PortFaultSets(p *model.Port) map[string]any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := map[string]any{}
	for _, f := range e.faults {
		if f.Port == p {
			for k, v := range f.Sets {
				out[k] = v
			}
		}
	}
	return out
}
