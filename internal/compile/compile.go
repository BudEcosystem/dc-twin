// Package compile turns an estate file and the packs it pins into the runtime model, refusing
// the estate before anything starts if it breaks a rule of docs/spec/03-estate-model.md
// (Validation). Port allocation in every generator is a pure function of endpoint paths.
package compile

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BudEcosystem/dc-twin/internal/expr"
	"github.com/BudEcosystem/dc-twin/internal/identity"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/pack"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/selector"
)

type Options struct {
	HostArch string // aarch64 or x86_64
	AllowTCG bool
}

type Result struct {
	Model    *model.Model
	Lock     *pack.Lock
	Warnings []string
}

// Error carries every problem found, not just the first.
type Error struct{ Problems []string }

func (e *Error) Error() string {
	return fmt.Sprintf("estate refused (%d problems):\n  - %s", len(e.Problems), strings.Join(e.Problems, "\n  - "))
}

var coreTemplates = map[string]string{"clos-2tier": "generic/clos-2tier", "clos-3tier": "generic/clos-3tier", "rail-optimised": "generic/rail-optimised", "oob-flat": "generic/oob-flat"}

type compiler struct {
	est      *schema.Estate
	reg      *pack.Registry
	opt      Options
	m        *model.Model
	id       *identity.Deriver
	enabled  map[string]bool
	errs     []string
	warns    []string
	over     []*override
	reserved map[*model.Rack]int // next free reserved U per rack
}

type override struct {
	sel       *selector.Selector
	level     string
	os        string
	mem, cpus int
}

func (c *compiler) errf(f string, a ...any)  { c.errs = append(c.errs, fmt.Sprintf(f, a...)) }
func (c *compiler) warnf(f string, a ...any) { c.warns = append(c.warns, fmt.Sprintf(f, a...)) }

// Compile builds the model. It returns a *Error listing every problem when the estate is refused.
func Compile(est *schema.Estate, reg *pack.Registry, opt Options) (*Result, error) {
	c := &compiler{est: est, reg: reg, opt: opt, reserved: map[*model.Rack]int{}}
	if err := schema.CheckHeader(schema.Header{APIVersion: est.APIVersion, Kind: est.Kind, Metadata: est.Metadata}, "Estate"); err != nil {
		return nil, &Error{[]string{err.Error()}}
	}
	sp := &est.Spec
	if sp.Clock == "" {
		sp.Clock = "wall"
	}
	if sp.Clock != "wall" && sp.Clock != "virtual" {
		c.errf("spec.clock %q: wall or virtual", sp.Clock)
	}
	if sp.TimeScale == 0 {
		sp.TimeScale = 1
	}
	if sp.TimeScale < 0 {
		c.errf("spec.timeScale %v: must be positive", sp.TimeScale)
	}
	if sp.Fidelity.Default == "" {
		sp.Fidelity.Default = "model"
	}
	if !validLevel(sp.Fidelity.Default) {
		c.errf("spec.fidelity.default %q: model, vm or hardware", sp.Fidelity.Default)
	}
	if sp.InitialState != "" && sp.InitialState != "on" && sp.InitialState != "off" {
		c.errf("spec.initialState %q: on or off", sp.InitialState)
	}
	lock, enabled, err := reg.Resolve(est.Metadata.Name, sp.Packs)
	if err != nil {
		c.errf("%v", err)
	}
	c.enabled = enabled
	if len(sp.Sites) != 1 {
		c.errf("spec.sites: exactly one site in v1alpha1 (D30), got %d", len(sp.Sites))
		return nil, &Error{c.errs}
	}
	site := sp.Sites[0]
	c.m = &model.Model{
		Name: est.Metadata.Name, Seed: sp.Seed, Site: site.Name, Estate: est, Clock: sp.Clock,
		RackBy: map[string]*model.Rack{}, DeviceBy: map[string]*model.Device{}, Ports: map[string]*model.Port{},
		LinkBy: map[string]*model.Link{}, Networks: map[string]*model.Network{}, Fabrics: map[string]*model.Fabric{},
		Feeds: map[string]*model.Feed{}, Loops: map[string]*model.Loop{},
	}
	c.id = identity.New(sp.Seed)
	for _, o := range sp.Fidelity.Overrides {
		sel, err := selector.Parse(o.Select)
		if err != nil {
			c.errf("fidelity.overrides: %v", err)
			continue
		}
		if !validLevel(o.Level) {
			c.errf("fidelity.overrides %q: level %q", o.Select, o.Level)
		}
		if o.OS != "" && o.OS != "twin" && o.OS != "stack" {
			c.errf("fidelity.overrides %q: os %q: twin or stack", o.Select, o.OS)
		}
		if o.MemoryMB < 0 || o.CPUs < 0 {
			c.errf("fidelity.overrides %q: memoryMB and cpus are sizes, not negative", o.Select)
		}
		if (o.MemoryMB > 0 || o.CPUs > 0) && o.Level != "vm" {
			c.errf("fidelity.overrides %q: memoryMB and cpus size vm guests; level is %q", o.Select, o.Level)
		}
		if o.MemoryMB > 0 && o.MemoryMB < 256 {
			c.errf("fidelity.overrides %q: memoryMB %d: at least 256", o.Select, o.MemoryMB)
		}
		c.over = append(c.over, &override{sel: sel, level: o.Level, os: o.OS, mem: o.MemoryMB, cpus: o.CPUs})
	}
	for _, f := range sp.Facility.Power.Feeds {
		c.m.Feeds[f.Name] = &model.Feed{Name: f.Name, Path: site.Name + "/facility/power/" + f.Name, CapacityW: f.CapacityW, Up: true}
	}
	c.halls(site)
	c.facilityDevices(site)
	c.fabrics()
	c.uniqueIdentities()
	c.cabling()
	c.oobIslands()
	c.powerInputs()
	c.powerChain()
	c.networks()
	c.storageSystems()
	c.hbn()
	c.domains()
	c.loops()
	c.validate()
	c.finish()
	if len(c.errs) > 0 {
		sort.Strings(c.errs)
		return &Result{Model: c.m, Lock: lock, Warnings: c.warns}, &Error{c.errs}
	}
	c.m.Warnings = c.warns
	return &Result{Model: c.m, Lock: lock, Warnings: c.warns}, nil
}

func validLevel(l string) bool { return l == "model" || l == "vm" || l == "hardware" }

// use resolves a profile and checks its pack is pinned.
func (c *compiler) profile(name, where string) *schema.DeviceProfile {
	p, ok := c.reg.Profiles[name]
	if !ok {
		c.errf("%s: profile %q not found", where, name)
		return nil
	}
	if !c.enabled[pack.PackOf(name)] {
		c.errf("%s: profile %q is in pack %q, which the estate does not pin", where, name, pack.PackOf(name))
		return nil
	}
	return p
}

// ---------------------------------------------------------------- halls, rows, racks

func (c *compiler) halls(site schema.Site) {
	hallNames := map[string]bool{}
	for _, h := range site.Halls {
		if hallNames[h.Name] {
			c.errf("site %s: two halls named %s", site.Name, h.Name)
		}
		hallNames[h.Name] = true
		rowNames := map[string]bool{}
		for _, r := range h.Rows {
			if rowNames[r.Name] {
				c.errf("hall %s: two rows named %s", h.Name, r.Name)
			}
			rowNames[r.Name] = true
		}
		hall := &model.Hall{Name: h.Name, Path: site.Name + "/" + h.Name}
		c.m.Halls = append(c.m.Halls, hall)
		names := map[string]bool{}
		for ri, r := range h.Rows {
			if r.Positions < 1 {
				c.errf("hall %s row %s: positions must be ≥ 1", h.Name, r.Name)
			}
			if r.Positions > maxPositions {
				// port allocation is a pure function of a rack's row and position (rackOrdinal),
				// which gives each row 16 positions
				c.errf("hall %s row %s: %d positions; a row has at most %d (port allocation is by row and position)", h.Name, r.Name, r.Positions, maxPositions)
			}
			row := &model.Row{Name: r.Name, Index: ri, Positions: r.Positions}
			hall.Rows = append(hall.Rows, row)
			used := map[int]string{}
			for _, rk := range r.Racks {
				if names[rk.Name] {
					c.errf("hall %s: two racks named %s", h.Name, rk.Name)
					continue
				}
				names[rk.Name] = true
				if rk.Position < 1 || rk.Position > r.Positions {
					c.errf("rack %s: position %d out of range 1..%d", rk.Name, rk.Position, r.Positions)
				}
				if prev, dup := used[rk.Position]; dup {
					c.errf("rack %s: position %d already used by %s", rk.Name, rk.Position, prev)
				}
				used[rk.Position] = rk.Name
				c.rack(hall, row, rk)
			}
		}
	}
}

func (c *compiler) rack(hall *model.Hall, row *model.Row, spec schema.Rack) {
	f, ok := c.reg.Formats[spec.Format]
	if !ok {
		c.errf("rack %s: format %q not found", spec.Name, spec.Format)
		return
	}
	if !c.enabled[pack.PackOf(spec.Format)] {
		c.errf("rack %s: format %q is in pack %q, which the estate does not pin", spec.Name, spec.Format, pack.PackOf(spec.Format))
		return
	}
	r := &model.Rack{Name: spec.Name, Path: hall.Path + "/" + spec.Name, Hall: hall, Row: row, Position: spec.Position,
		FormatName: spec.Format, Format: f, Isolated: map[string]bool{}}
	r.Params = c.formatParams(spec, f)
	r.Feeds = spec.Feeds
	row.Racks = append(row.Racks, r)
	c.m.Racks = append(c.m.Racks, r)
	c.m.RackBy[r.Path] = r
	for name := range spec.Slots {
		_ = name
	}
	slotIdx := map[string]int{}
	var atDevices []struct {
		d  *model.Device
		at string
	}
	for _, slot := range f.Spec.Slots {
		if slot.When != "" {
			ok, err := expr.Bool(expr.EnvParams, slot.When, map[string]any{"params": r.Params}, nil)
			if err != nil {
				c.errf("format %s slot %s: %v", f.Metadata.Name, slot.Names, err)
				continue
			}
			if !ok {
				continue
			}
		}
		names, err := selector.Expand(subst(slot.Names, r.Params))
		if err != nil {
			c.errf("format %s slot %s: %v", f.Metadata.Name, slot.Names, err)
			continue
		}
		profName := slot.Profile
		if strings.HasPrefix(profName, "$") {
			profName = fmt.Sprint(r.Params[profName[1:]])
		}
		group := groupOf(slot.Names)
		for i, name := range names {
			pn := profName
			if ov, ok := spec.Slots[name]; ok {
				if ov.Empty {
					continue
				}
				if ov.Profile != "" {
					p := c.profile(ov.Profile, "rack "+spec.Name+" slot "+name)
					if p != nil && !accepts(slot.Accepts, p) {
						c.errf("rack %s slot %s: profile %s is not accepted by the slot (%v)", spec.Name, name, ov.Profile, slot.Accepts)
					}
					pn = ov.Profile
				}
			}
			if pn == "" || pn == "<nil>" {
				continue
			}
			p := c.profile(pn, "rack "+spec.Name+" slot "+name)
			if p == nil {
				continue
			}
			if pn == profName && !accepts(slot.Accepts, p) {
				c.errf("rack %s slot %s: profile %s is not accepted by the slot (%v)", spec.Name, name, pn, slot.Accepts)
			}
			d := c.newDevice(r, hall, r.Path, name, p, nil)
			d.Slot = group
			d.SlotIndex = slotIdx[group]
			slotIdx[group]++
			d.Side = slot.Side
			if slot.U > 0 {
				d.U = slot.U
			}
			if len(slot.At) > 0 && i < len(slot.At) {
				atDevices = append(atDevices, struct {
					d  *model.Device
					at string
				}{d, slot.At[i]})
			}
		}
	}
	for name := range spec.Slots {
		found := false
		for _, d := range r.Devices {
			if d.Name == name {
				found = true
			}
		}
		if !found && !spec.Slots[name].Empty {
			c.errf("rack %s: slot override %q names no slot of %s", spec.Name, name, spec.Format)
		}
	}
	c.layoutRack(r)
	for _, a := range atDevices {
		for _, d := range r.Devices {
			if d.Name == a.at {
				a.d.U = d.U
			}
		}
	}
}

func groupOf(names string) string {
	if i := strings.IndexAny(names, "{$"); i > 0 {
		return strings.TrimRight(names[:i], "-")
	}
	return names
}

func subst(s string, params map[string]any) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, k := range keys {
		s = strings.ReplaceAll(s, "$"+k, fmt.Sprint(params[k]))
	}
	return s
}

func accepts(a map[string]any, p *schema.DeviceProfile) bool {
	if a == nil {
		return true
	}
	if v, ok := a["class"]; ok && fmt.Sprint(v) != p.Spec.Class {
		return false
	}
	if v, ok := a["mounting"]; ok && fmt.Sprint(v) != p.Spec.Form.Mounting {
		return false
	}
	if v, ok := a["cooling"]; ok && fmt.Sprint(v) != p.Spec.Cooling.Kind {
		return false
	}
	if v, ok := a["units"]; ok {
		if n, isInt := toInt(v); isInt && n != p.Spec.Form.Units {
			return false
		}
	}
	if v, ok := a["maxW"]; ok {
		if n, isInt := toInt(v); isInt && p.Spec.Power.MaxW > float64(n) {
			return false
		}
	}
	return true
}

func (c *compiler) formatParams(spec schema.Rack, f *schema.RackFormat) map[string]any {
	return c.checkParams("rack "+spec.Name, f.Metadata.Name, f.Spec.Params, spec.Params, true, true)
}

// checkParams resolves declared parameters (a rack format's or a fabric template's) against the
// values given: ints are range- and allowed-checked, profiles must resolve and be of the
// declared class. An undeclared name is refused when strict (a rack format), and otherwise kept
// with a warning (a fabric template: settings written ahead of a generator that reads them). A
// template's profile defaults are only checked when the estate names a value, because a default
// may name a pack the estate does not pin.
func (c *compiler) checkParams(owner, declarer string, decls map[string]schema.FormatParam, given map[string]any, checkDefaults, strict bool) map[string]any {
	out := map[string]any{}
	for k, v := range given {
		if _, ok := decls[k]; !ok {
			if strict {
				c.errf("%s: parameter %q is not declared by %s", owner, k, declarer)
			} else {
				c.warnf("%s: parameter %q is not declared by %s; its generator ignores it", owner, k, declarer)
				out[k] = v
			}
		}
	}
	for k, decl := range decls {
		v, set := given[k]
		if !set {
			v = decl.Default
		}
		switch decl.Type {
		case "int":
			n, ok := toInt(v)
			if !ok {
				c.errf("%s: parameter %s: want an integer, got %v", owner, k, v)
				continue
			}
			if len(decl.Range) == 2 && (n < decl.Range[0] || n > decl.Range[1]) {
				c.errf("%s: parameter %s=%d out of range %v", owner, k, n, decl.Range)
			}
			if len(decl.Allowed) > 0 {
				ok := false
				for _, a := range decl.Allowed {
					if an, _ := toInt(a); an == n {
						ok = true
					}
				}
				if !ok {
					c.errf("%s: parameter %s=%d not in %v", owner, k, n, decl.Allowed)
				}
			}
			out[k] = n
		case "profile":
			s := ""
			if v != nil {
				s = fmt.Sprint(v)
			}
			if s != "" && (set || checkDefaults) {
				p := c.profile(s, owner+" parameter "+k)
				if p != nil && decl.Class != "" && p.Spec.Class != decl.Class {
					what := "format"
					if strings.HasPrefix(owner, "fabric ") {
						what = "template"
					}
					c.errf("%s: parameter %s: %s is a %s, the %s wants a %s", owner, k, s, p.Spec.Class, what, decl.Class)
				}
			}
			out[k] = s
		default:
			if v == nil {
				v = ""
			}
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), x == float64(int(x))
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

// layoutRack assigns U positions from layout.front, top to bottom, EIA numbering (U1 at the
// bottom). Zero-U and unmounted devices get U 0.
func (c *compiler) layoutRack(r *model.Rack) {
	lay := r.Format.Spec.Layout
	cursor := lay.Height
	placed := map[*model.Device]bool{}
	place := func(d *model.Device) {
		if placed[d] || d.Parent != nil {
			return
		}
		placed[d] = true
		mount := d.Profile.Spec.Form.Mounting
		if mount == "zero-u" || mount == "none" || d.Units == 0 {
			return
		}
		if d.U > 0 {
			return
		}
		d.U = cursor - d.Units + 1
		cursor -= d.Units
		if d.U < 1 {
			c.errf("rack %s: %s does not fit in %dU", r.Name, d.Name, lay.Height)
		}
	}
	for _, g := range lay.Front {
		names, err := selector.Expand(g.Slots)
		if err != nil {
			c.errf("format %s layout %s: %v", r.FormatName, g.Slots, err)
			continue
		}
		for _, n := range names {
			for _, d := range r.Devices {
				if d.Name == n {
					place(d)
				}
			}
		}
	}
	for _, d := range r.Devices {
		place(d)
	}
	c.reserved[r] = 0
	for _, res := range lay.Reserved {
		if res.For == "fabric" {
			c.reserved[r] = res.U
		}
	}
}

// ---------------------------------------------------------------- devices

// fidelity is a device's level and in-host OS: the last matching override's, else its parent's,
// else the default. A vm guest's size (D85) is the last matching override's that names it;
// the size goes with the level, so a device the last match leaves off vm has none.
func (c *compiler) fidelity(path string, d *model.Device, inherit *model.Device) (level, os string, mem, cpus int) {
	level = c.est.Spec.Fidelity.Default
	if inherit != nil {
		level, os, mem, cpus = inherit.Fidelity, inherit.OS, inherit.VMMemoryMB, inherit.VMCPUs
	}
	for _, o := range c.over {
		if o.sel.MatchPath(path) && o.sel.MatchAttrs(d.Attr) {
			level, os = o.level, o.os
			if o.mem > 0 {
				mem = o.mem
			}
			if o.cpus > 0 {
				cpus = o.cpus
			}
		}
	}
	if level == "vm" && os == "" {
		os = "twin"
	}
	if level != "vm" {
		os, mem, cpus = "", 0, 0
	}
	return level, os, mem, cpus
}

func (c *compiler) newDevice(r *model.Rack, hall *model.Hall, parentPath, name string, p *schema.DeviceProfile, parent *model.Device) *model.Device {
	path := parentPath + "/" + name
	if _, dup := c.m.DeviceBy[path]; dup {
		c.errf("two devices at %s", path)
		return c.m.DeviceBy[path]
	}
	d := &model.Device{Path: path, Name: name, Rack: r, Hall: hall, ProfileName: p.Metadata.Name, ProfileVersion: p.Metadata.Version,
		Profile: p, Class: p.Spec.Class, BaseClass: p.Spec.Class, Units: p.Spec.Form.Units, Parent: parent,
		PortBy: map[string]*model.Port{}}
	if parent != nil {
		d.Rack = nil
	}
	d.Fidelity, d.OS, d.VMMemoryMB, d.VMCPUs = c.fidelity(path, d, parent)
	if _, ok := p.Spec.Fidelity[d.Fidelity]; !ok {
		c.errf("%s: profile %s does not support fidelity %s", path, p.Metadata.Name, d.Fidelity)
	}
	if d.Fidelity == "vm" {
		arch, _ := p.Spec.Fidelity["vm"]["arch"].(string)
		if arch != "" && c.opt.HostArch != "" && arch != c.opt.HostArch && !c.opt.AllowTCG {
			c.errf("%s: a vm %s guest on a %s host runs under TCG; pass --allow-tcg to accept it (09, Q17)", path, arch, c.opt.HostArch)
		}
	}
	major := identity.ProfileMajor(p.Metadata.Name, p.Metadata.Version)
	idspec := p.Spec.Identity
	if idspec == nil {
		idspec = &schema.IdentitySpec{}
	}
	d.Identity = model.Identity{ProfileMajor: major, Serial: c.id.Serial(path, major, idspec.SerialFormat, 0),
		UUID: c.id.UUID(path, major, 0), MACs: map[string]string{}, GUIDs: map[string]string{}}
	if p.Spec.BMC != nil {
		d.Dialect = p.Spec.BMC.Dialect
		dl, _ := c.reg.Dialect(d.Dialect)
		if dl != nil {
			d.Identity.BMCUser = dl.Spec.Factory.User
			d.Identity.BMCPassword = dl.Spec.Factory.Password
		}
		if d.Identity.BMCPassword == "" {
			d.Identity.BMCPassword = c.id.Password(path, major)
		}
		if !c.enabled[pack.PackOf(d.Dialect)] {
			c.errf("%s: dialect %s is in pack %q, which the estate does not pin", path, d.Dialect, pack.PackOf(d.Dialect))
		}
	}
	c.m.DeviceBy[path] = d
	c.m.Devices = append(c.m.Devices, d)
	if r != nil && parent == nil {
		r.Devices = append(r.Devices, d)
	}
	// ports
	for _, ps := range p.Spec.Ports {
		names, err := selector.Expand(ps.Name)
		if err != nil {
			c.errf("profile %s port %s: %v", p.Metadata.Name, ps.Name, err)
			continue
		}
		if ps.Count > 1 && len(names) == 1 {
			names = nil
			for i := 0; i < ps.Count; i++ {
				names = append(names, fmt.Sprintf("%s%d", ps.Name, i))
			}
		}
		for _, n := range names {
			c.addPort(d, nil, n, ps)
		}
	}
	// components (and sub-devices)
	type behind struct {
		drive      *model.Component
		controller string
	}
	var wiring []behind
	bay := 0
	for _, cs := range p.Spec.Components {
		for i := 0; i < cs.Count; i++ {
			cname := fmt.Sprintf("%s-%0*d", cs.Name, cs.Pad, i)
			comp := &model.Component{Path: path + "/" + cname, Name: cname, Group: cs.Name, Kind: cs.Kind, Model: cs.Model,
				Vendor: cs.Vendor, Index: i, Device: d, MaxW: cs.MaxW, MemoryMiB: accelMemoryMiB(cs), SerialShare: cs.SerialShare, PCI: cs.PCI, State: model.ComponentState{Counters: map[string]float64{}}}
			d.Components = append(d.Components, comp)
			switch cs.Kind {
			case "drive":
				comp.Drive = c.driveInfo(comp, cs, major)
				comp.Drive.Bay = bay
				bay++
				if cs.Controller != "" {
					wiring = append(wiring, behind{comp, cs.Controller})
				}
			case "storage-controller":
				comp.Controller = &model.ControllerInfo{RAIDTypes: append([]string{}, cs.RAIDTypes...)}
			}
			for _, ps := range cs.Ports {
				lanes := ps.Lanes
				if lanes == 0 {
					lanes = 1
				}
				for l := 0; l < lanes; l++ {
					c.addPort(d, comp, fmt.Sprintf("%s-%s-%d", cname, ps.Name, l), ps)
				}
			}
			if cs.Profile != "" {
				sp := c.profile(cs.Profile, path+" component "+cs.Name)
				if sp != nil {
					sub := c.newDevice(r, hall, path, cname, sp, d)
					sub.Rack = nil
					comp.Sub = sub
					d.Children = append(d.Children, sub)
				}
			}
		}
	}
	// drives behind a storage controller: the first controller of the named group
	for _, w := range wiring {
		var ctl *model.Component
		for _, x := range d.Components {
			if x.Kind == "storage-controller" && (x.Group == w.controller || x.Name == w.controller) {
				ctl = x
				break
			}
		}
		if ctl == nil {
			c.errf("profile %s: drive %s names controller %q, which is no storage-controller component", p.Metadata.Name, w.drive.Group, w.controller)
			continue
		}
		w.drive.Drive.Controller = ctl
		ctl.Controller.Drives = append(ctl.Controller.Drives, w.drive)
	}
	// the BMC's MAC is its management port's
	if d.HasBMC() {
		if bp := bmcPort(d); bp != nil {
			d.Identity.BMCMAC = bp.MAC
		} else {
			c.errf("%s: profile %s has a BMC but no management port", path, p.Metadata.Name)
		}
	}
	return d
}

// driveInfo derives a drive's facts and identity from its profile entry: its serial and its
// namespace's EUI-64 derive from its own path, as every identity does (D26).
func (c *compiler) driveInfo(comp *model.Component, cs schema.ComponentSpec, major string) *model.DriveInfo {
	di := &model.DriveInfo{CapacityBytes: cs.CapacityBytes, Media: cs.Media, Protocol: cs.Protocol, FormFactor: cs.FormFactor,
		Role: cs.Role, Firmware: cs.Firmware, PartNumber: cs.PartNumber, Manufacturer: cs.Vendor}
	if di.CapacityBytes == 0 {
		di.CapacityBytes = int64(model.DriveBytes(comp))
	}
	if di.Media == "" {
		di.Media = "ssd"
	}
	if di.Protocol == "" {
		di.Protocol = "sata"
		if strings.Contains(strings.ToUpper(cs.Model), "NVME") {
			di.Protocol = "nvme"
		}
	}
	switch di.Media {
	case "ssd", "hdd":
	default:
		c.errf("%s: drive media %q: ssd or hdd", comp.Path, di.Media)
	}
	switch di.Protocol {
	case "nvme", "sata", "sas":
	default:
		c.errf("%s: drive protocol %q: nvme, sata or sas", comp.Path, di.Protocol)
	}
	switch di.Role {
	case "", "boot", "data", "cache":
	default:
		c.errf("%s: drive role %q: boot, data or cache", comp.Path, di.Role)
	}
	format := cs.SerialFormat
	if format == "" {
		format = "{upper:3}{alnum:11}"
	}
	di.SerialFormat = format
	di.Serial = c.id.Serial(comp.Path, major, format, 0)
	// a locally administered EUI-64 (02:dc:7e…), never a drive vendor's
	di.EUI64 = strings.TrimPrefix(c.id.GUID(comp.Path, major, "eui64", "0x02dc7e", 0), "0x")
	return di
}

// bmcPort is the port the BMC is reached on: bmc0, else the first management-role port.
func bmcPort(d *model.Device) *model.Port {
	if p := d.PortBy["bmc0"]; p != nil {
		return p
	}
	for _, p := range d.Ports {
		if p.Role == "management" && p.Component == nil {
			return p
		}
	}
	return nil
}

// BMCPort is exported for adapters.
func BMCPort(d *model.Device) *model.Port { return bmcPort(d) }

// HostPorts are the Ethernet ports the host's OS sees: its own, other than the BMC's, and
// those of sub-devices that are not machines of their own (a DPU or NIC at model fidelity
// presents its ports to the host as PCIe functions). They are a `vm` host's NICs (D48), and the
// ports the TAP substrate splices onto a real NOS's (D57). A DPU whose HBN is emulated presents
// its host PF instead, the host's only path through it (D71); otherwise its host PF is not one.
func HostPorts(d *model.Device) []*model.Port {
	var out []*model.Port
	bmc := bmcPort(d)
	add := func(dev *model.Device, skip *model.Port) {
		for _, p := range dev.Ports {
			if p.Kind != "ethernet" || p.MAC == "" || p == skip || p.Role == "management" || p.Role == "host-pf" {
				continue
			}
			out = append(out, p)
		}
	}
	if d.HasBMC() {
		add(d, bmc)
	} else {
		add(d, nil)
	}
	for _, ch := range d.Children {
		switch {
		case ch.Fidelity == "vm":
		case ch.HBN:
			if p := ch.PortBy[HostPFPort]; p != nil && p.MAC != "" {
				out = append(out, p)
			}
		default:
			add(ch, bmcPort(ch))
		}
	}
	return out
}

// hbn marks the DPUs whose data plane the TAP substrate emulates (D71): with
// spec.adapters.network.hbn, every DPU at model fidelity that has a host PF port, under a host at
// vm, on the tap substrate.
func (c *compiler) hbn() {
	opts := c.est.Spec.Adapters.Network
	if !opts.HBN {
		return
	}
	if opts.Substrate != "tap" {
		c.errf("spec.adapters.network.hbn: an emulated HBN runs on the tap substrate (substrate: tap)")
		return
	}
	n := 0
	for _, d := range c.m.Devices {
		if d.BaseClass != "dpu" || d.Fidelity != "model" || d.Parent == nil || d.Parent.Fidelity != "vm" || d.PortBy[HostPFPort] == nil {
			continue
		}
		d.HBN = true
		n++
	}
	if n == 0 {
		c.warnf("spec.adapters.network.hbn: no DPU at model fidelity under a host at vm; nothing is emulated")
	}
}

// HostPFPort is a DPU's host physical function: the host's NIC when the DPU's HBN is emulated.
const HostPFPort = "pf0hpf"

// uniqueIdentities gives a port whose derived MAC another port has already, and a device whose
// serial another device has, the next one of its own derivation (index 1, 2, …) that is free. Three
// derived bytes repeat within a large estate, and of two BMCs with one MAC only one gets an
// address. Every other MAC and serial stays as derived.
//
// Of those that share a value, the first in the estate's order keeps it: the devices of no rack,
// then the racks as the estate lists them. So a rack listed after the others does not change the
// identities of the racks that were there.
func (c *compiler) uniqueIdentities() {
	order := map[*model.Rack]int{} // no rack: 0
	for i, r := range c.m.Racks {
		order[r] = i + 1
	}
	devices := slices.Clone(c.m.Devices)
	slices.SortStableFunc(devices, func(a, b *model.Device) int { return order[a.RackOf()] - order[b.RackOf()] })
	ports := make([]*model.Port, 0, len(c.m.Ports))
	for _, d := range devices {
		for _, p := range d.Ports {
			if p.MAC != "" {
				ports = append(ports, p)
			}
		}
	}
	rederive(ports, func(p *model.Port) string { return p.MAC }, func(p *model.Port, index int) {
		d := p.Device
		p.MAC = c.id.MAC(d.Path, d.Identity.ProfileMajor, p.Name, identitySpec(d).MacOUI, index)
		d.Identity.MACs[p.Name] = p.MAC
		if d.HasBMC() && p == bmcPort(d) {
			d.Identity.BMCMAC = p.MAC
		}
	})
	rederive(devices, func(d *model.Device) string { return d.Identity.Serial }, func(d *model.Device, index int) {
		d.Identity.Serial = c.id.Serial(d.Path, d.Identity.ProfileMajor, identitySpec(d).SerialFormat, index)
	})
}

// rederive derives anew, with index 1, 2, …, each item whose value an earlier item has.
func rederive[T any](items []T, value func(T) string, derive func(T, int)) {
	taken := make(map[string]bool, len(items))
	var repeats []T
	for _, x := range items {
		if taken[value(x)] {
			repeats = append(repeats, x)
		}
		taken[value(x)] = true
	}
	// every item's own value is taken by now, so no repeat gets one that would move another item
	for _, x := range repeats {
		// bounded: a serial format with no derived characters is the same at every index
		for i := 1; i <= 100 && taken[value(x)]; i++ {
			derive(x, i)
		}
		taken[value(x)] = true
	}
}

func identitySpec(d *model.Device) schema.IdentitySpec {
	if id := d.Profile.Spec.Identity; id != nil {
		return *id
	}
	return schema.IdentitySpec{}
}

func (c *compiler) addPort(d *model.Device, comp *model.Component, name string, ps schema.PortSpec) {
	if _, dup := d.PortBy[name]; dup {
		c.errf("%s: two ports named %s", d.Path, name)
		return
	}
	pt := &model.Port{Ref: d.Path + ":" + name, Name: name, Device: d, Component: comp, Kind: ps.Kind, Role: ps.Role,
		Speed: ps.Speed, Technology: ps.Technology, AdminUp: true}
	idspec := identitySpec(d)
	switch ps.Kind {
	case "ethernet":
		pt.MAC = c.id.MAC(d.Path, d.Identity.ProfileMajor, name, idspec.MacOUI, 0)
		d.Identity.MACs[name] = pt.MAC
	case "infiniband":
		pt.GUID = c.id.GUID(d.Path, d.Identity.ProfileMajor, name, idspec.GUIDPrefix, 0)
		d.Identity.GUIDs[name] = pt.GUID
	}
	d.Ports = append(d.Ports, pt)
	d.PortBy[name] = pt
	if comp != nil {
		comp.Ports = append(comp.Ports, pt)
	}
	c.m.Ports[pt.Ref] = pt
}

func (c *compiler) link(a, b *model.Port, kind, fabric string) *model.Link {
	if a == nil || b == nil {
		return nil
	}
	for _, p := range []*model.Port{a, b} {
		if p.Link != nil {
			c.errf("port %s has two cables (%s and %s)", p.Ref, p.Link.ID, linkID(a, b))
			return nil
		}
	}
	if a.Kind != b.Kind && !(a.Kind == "power-in" || b.Kind == "power-in") {
		c.errf("cable %s joins incompatible port kinds %s and %s", linkID(a, b), a.Kind, b.Kind)
		return nil
	}
	l := &model.Link{ID: linkID(a, b), A: a, B: b, Kind: kind, Fabric: fabric, Up: true}
	a.Link, b.Link = l, l
	c.m.Links = append(c.m.Links, l)
	c.m.LinkBy[l.ID] = l
	return l
}

func linkID(a, b *model.Port) string {
	if a.Ref > b.Ref {
		a, b = b, a
	}
	return a.Ref + "~" + b.Ref
}

func (c *compiler) facilityDevices(site schema.Site) {
	for _, fd := range c.est.Spec.Facility.Devices {
		p := c.profile(fd.Profile, "facility device "+fd.Name)
		if p == nil {
			continue
		}
		var hall *model.Hall
		if len(c.m.Halls) > 0 {
			hall = c.m.Halls[0]
		}
		c.newDevice(nil, hall, hall.Path+"/facility", fd.Name, p, nil)
	}
	for _, lp := range c.est.Spec.Facility.Cooling.Loops {
		if lp.Profile == "" {
			continue
		}
		p := c.profile(lp.Profile, "cooling loop "+lp.Name)
		if p == nil || len(c.m.Halls) == 0 {
			continue
		}
		c.newDevice(nil, c.m.Halls[0], c.m.Halls[0].Path+"/facility", lp.Name, p, nil)
	}
}

// ---------------------------------------------------------------- power

func (c *compiler) powerInputs() {
	for _, r := range c.m.Racks {
		for _, in := range r.Format.Spec.Power.Inputs {
			pi := &model.PowerInput{Name: in.Name, Kind: in.Kind, CapacityW: in.CapacityW, Redundancy: in.Redundancy,
				MinSources: in.MinSources, SourceFeed: map[string]string{}}
			if pi.MinSources == 0 {
				pi.MinSources = 1
			}
			for _, d := range r.Devices {
				if in.Sources != "" && selector.Glob(in.Sources, d.Name) {
					pi.Sources = append(pi.Sources, d)
				}
			}
			for _, d := range r.Devices {
				if contains(pi.Sources, d) {
					continue
				}
				for _, p := range d.Ports {
					if p.Kind == "power-in" && sourceOf(d, p) == in.Kind {
						pi.Serves = append(pi.Serves, d)
						d.Input = pi
						break
					}
				}
			}
			feeds := r.Feeds
			if len(feeds) == 0 {
				for i, f := range c.est.Spec.Facility.Power.Feeds {
					if i < max(1, len(in.Feeds)) {
						feeds = append(feeds, f.Name)
					}
				}
			}
			for _, f := range feeds {
				if _, ok := c.m.Feeds[f]; !ok {
					c.errf("rack %s: feed %q is not in facility.power.feeds", r.Name, f)
				}
			}
			if len(pi.Sources) > 0 && len(pi.Sources) < pi.MinSources {
				c.errf("rack %s: input %s has %d sources, fewer than its minSources %d", r.Name, in.Name, len(pi.Sources), pi.MinSources)
			}
			for i, s := range pi.Sources {
				if len(feeds) > 0 {
					side := i * len(feeds) / len(pi.Sources)
					pi.SourceFeed[s.Path] = feeds[side]
				}
			}
			r.Inputs = append(r.Inputs, pi)
		}
	}
}

func sourceOf(d *model.Device, p *model.Port) string {
	for _, ps := range d.Profile.Spec.Ports {
		names, _ := selector.Expand(ps.Name)
		for _, n := range names {
			if n == p.Name {
				return ps.Source
			}
		}
	}
	return ""
}

func contains(ds []*model.Device, d *model.Device) bool {
	for _, x := range ds {
		if x == d {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- networks, cabling, domains

func (c *compiler) networks() {
	roleNets := map[string][]string{}
	names := make([]string, 0, len(c.est.Spec.Networks))
	for n := range c.est.Spec.Networks {
		names = append(names, n)
	}
	sort.Strings(names)
	var overlays []string
	for _, name := range names {
		ns := c.est.Spec.Networks[name]
		if ns.Overlay != nil {
			overlays = append(overlays, name)
			continue
		}
		switch ns.Role {
		case "management", "provisioning", "frontend", "scale-out", "storage", "service":
		default:
			c.errf("network %s: role %q", name, ns.Role)
		}
		if ns.DHCP == "" {
			ns.DHCP = "stack"
		}
		if ns.DHCP != "stack" && ns.DHCP != "twin" && ns.DHCP != "none" {
			c.errf("network %s: dhcp %q: stack, twin or none", name, ns.DHCP)
		}
		if ns.CIDR != "" {
			if _, err := netip.ParsePrefix(ns.CIDR); err != nil {
				c.errf("network %s: cidr %q: %v", name, ns.CIDR, err)
			}
		}
		if (ns.DHCP == "twin" || ns.DHCP == "none") && ns.CIDR == "" && ns.Role != "service" {
			c.errf("network %s: dhcp %s needs a cidr", name, ns.DHCP)
		}
		if ns.Fabric != "" {
			if _, ok := c.m.Fabrics[ns.Fabric]; !ok {
				c.errf("network %s: fabric %q is not declared", name, ns.Fabric)
			}
		} else if ns.DHCP == "stack" && ns.Role != "service" {
			c.errf("network %s: a relayed network names no fabric", name)
		}
		switch ns.Purpose {
		case "":
		case "bmc", "switch-management":
			if ns.Role != "management" {
				c.errf("network %s: purpose %s is for a management network; role is %q", name, ns.Purpose, ns.Role)
			}
		default:
			c.errf("network %s: purpose %q: bmc or switch-management", name, ns.Purpose)
		}
		n := &model.Network{Name: name, Role: ns.Role, CIDR: ns.CIDR, DHCP: ns.DHCP, Fabric: ns.Fabric, Server: ns.Server, Purpose: ns.Purpose}
		roleNets[ns.Role] = append(roleNets[ns.Role], name)
		c.m.Networks[name] = n
	}
	for role, nets := range roleNets {
		if len(nets) > 1 {
			// a role maps to at most one network per rack: the fabrics must select disjoint racks
			// except two management networks splitting its management ports by purpose (D94)
			seen := map[string]string{}
			for _, nn := range nets {
				n := c.m.Networks[nn]
				f := c.m.Fabrics[n.Fabric]
				if f == nil {
					continue
				}
				for _, r := range f.Racks {
					key := r.Path + "|" + n.Purpose
					if prev, dup := seen[key]; dup {
						c.errf("rack %s: role %s maps to two networks (%s, %s)", r.Name, role, prev, nn)
					}
					seen[key] = nn
				}
			}
			for _, nn := range nets {
				n := c.m.Networks[nn]
				f := c.m.Fabrics[n.Fabric]
				if f == nil || n.Purpose != "" {
					continue
				}
				for _, other := range nets {
					o := c.m.Networks[other]
					if of := c.m.Fabrics[o.Fabric]; o.Purpose != "" && of != nil {
						for _, r := range f.Racks {
							if rackIn(of.Racks, r) {
								c.errf("rack %s: network %s takes all its management ports, and %s those of purpose %s", r.Name, nn, other, o.Purpose)
								break
							}
						}
					}
				}
			}
		}
	}
	for _, d := range c.m.Devices {
		for _, p := range d.Ports {
			if p.Role == "" {
				continue
			}
			for _, nn := range roleNets[p.Role] {
				n := c.m.Networks[nn]
				if n.Purpose != "" && n.Purpose != mgmtPurpose(d) {
					continue // the other of the rack's two management networks takes it (D94)
				}
				f := c.m.Fabrics[n.Fabric]
				r := d.RackOf()
				if f == nil || r == nil || rackIn(f.Racks, r) || len(roleNets[p.Role]) == 1 {
					p.Network = nn
					n.Ports = append(n.Ports, p)
					break
				}
			}
		}
	}
	c.overlayNetworks(overlays)
}

// mgmtPurpose is which of two management networks splitting a rack's management ports takes a
// device's (D94): a switch's go to switch-management, every other device's (BMCs, PDUs, storage
// systems) to bmc.
func mgmtPurpose(d *model.Device) string {
	if d.BaseClass == "switch" {
		return "switch-management"
	}
	return "bmc"
}

// overlayNetworks are the networks that ride another's ports (spec.networks.<n>.overlay): checked,
// and given that network's ports and fabric. They take no ports of their own role.
func (c *compiler) overlayNetworks(names []string) {
	for _, name := range names {
		ns := c.est.Spec.Networks[name]
		o := ns.Overlay
		switch ns.Role {
		case "management", "provisioning", "frontend", "scale-out", "storage", "service":
		default:
			c.errf("network %s: role %q", name, ns.Role)
		}
		base := c.m.Networks[o.On]
		if base == nil {
			c.errf("network %s: overlay on %q, which is no network with ports of its own", name, o.On)
			continue
		}
		switch {
		case o.Encap == "vlan" && (o.ID < 1 || o.ID > 4094):
			c.errf("network %s: VLAN id %d out of range 1-4094", name, o.ID)
		case o.Encap == "vxlan" && (o.ID < 1 || o.ID > 16777215):
			c.errf("network %s: VNI %d out of range 1-16777215", name, o.ID)
		case o.Encap != "vlan" && o.Encap != "vxlan":
			c.errf("network %s: overlay encap %q: vlan or vxlan", name, o.Encap)
		}
		if ns.CIDR != "" {
			if _, err := netip.ParsePrefix(ns.CIDR); err != nil {
				c.errf("network %s: cidr %q: %v", name, ns.CIDR, err)
			}
		}
		dhcp := ns.DHCP
		if dhcp == "" {
			dhcp = "none"
		}
		for _, other := range names {
			oo := c.est.Spec.Networks[other].Overlay
			if other < name && oo.On == o.On && oo.Encap == o.Encap && oo.ID == o.ID {
				c.errf("networks %s and %s: both %s %d on %s", other, name, o.Encap, o.ID, o.On)
			}
		}
		c.m.Networks[name] = &model.Network{Name: name, Role: ns.Role, CIDR: ns.CIDR, DHCP: dhcp, Fabric: base.Fabric,
			Ports: base.Ports, Overlay: o.On, Encap: o.Encap, OverlayID: o.ID}
	}
}

func rackIn(rs []*model.Rack, r *model.Rack) bool {
	for _, x := range rs {
		if x == r {
			return true
		}
	}
	return false
}

func (c *compiler) cabling() {
	cb := c.est.Spec.Cabling
	if cb == nil {
		return
	}
	resolve := func(ref string) *model.Port {
		sel, err := selector.Parse(ref)
		if err != nil {
			c.errf("cabling %q: %v", ref, err)
			return nil
		}
		var hit *model.Port
		for r, p := range c.m.Ports {
			if sel.MatchPort(r) {
				if hit != nil {
					c.errf("cabling %q matches more than one port", ref)
					return nil
				}
				hit = p
			}
		}
		if hit == nil {
			c.errf("cabling %q matches no port", ref)
		}
		return hit
	}
	for _, ref := range cb.Remove {
		if p := resolve(ref); p != nil && p.Link != nil {
			l := p.Link
			l.A.Link, l.B.Link = nil, nil
			delete(c.m.LinkBy, l.ID)
			for i, x := range c.m.Links {
				if x == l {
					c.m.Links = append(c.m.Links[:i], c.m.Links[i+1:]...)
					break
				}
			}
		}
	}
	for _, a := range cb.Add {
		pa, pb := resolve(a.A), resolve(a.B)
		kind := a.Kind
		if kind == "" {
			kind = "cable"
		}
		c.link(pa, pb, kind, "")
	}
}

func (c *compiler) domains() {
	made := map[string]bool{}
	for _, r := range c.m.Racks {
		for _, ds := range r.Format.Spec.Domains {
			if ds.Formation != "" {
				if err := expr.Check(expr.EnvRack, ds.Formation); err != nil {
					c.errf("format %s domain %s: %v", r.FormatName, ds.Kind, err)
				}
			}
			racks := []*model.Rack{r}
			if ds.Spans != "" {
				peerName := subst(ds.Spans, r.Params)
				peer := c.m.RackBy[r.Hall.Path+"/"+peerName]
				if peer == nil {
					c.errf("rack %s: peer rack %q not found", r.Name, peerName)
					continue
				}
				back := subst(ds.Spans, peer.Params)
				if back != r.Name {
					c.errf("rack %s: peer %s names %q as its peer; a spanning domain's peer must be mutual", r.Name, peerName, back)
					continue
				}
				racks = append(racks, peer)
				sort.Slice(racks, func(i, j int) bool { return racks[i].Path < racks[j].Path })
			}
			if ds.Unit == "server" {
				for _, d := range r.Devices {
					if d.BaseClass != "server" {
						continue
					}
					dom := &model.Domain{Path: d.Path + "/domain/" + ds.Kind, Kind: ds.Kind, Technology: ds.Technology, Racks: []*model.Rack{r}, State: "formed"}
					for _, comp := range d.Components {
						if comp.Kind == "accelerator" {
							dom.Members = append(dom.Members, comp.Path)
						}
					}
					c.m.Domains = append(c.m.Domains, dom)
					r.Domains = append(r.Domains, dom)
				}
				continue
			}
			path := racks[0].Path + "/domain/" + ds.Kind
			if ds.Technology != "" {
				path += "-" + ds.Technology
			}
			if made[path] {
				continue
			}
			made[path] = true
			dom := &model.Domain{Path: path, Kind: ds.Kind, Technology: ds.Technology, Formation: ds.Formation, Racks: racks, State: "formed"}
			if ds.Manager != "" {
				dom.Manager = racks[0].Path + "/" + ds.Manager
			}
			msel, err := selector.Parse(ds.Members)
			if err == nil {
				for _, rr := range racks {
					for _, d := range rr.Devices {
						for _, comp := range d.Components {
							if msel.MatchPath(strings.TrimPrefix(comp.Path, rr.Path+"/")) || ds.Members == "*" {
								dom.Members = append(dom.Members, comp.Path)
							}
						}
					}
				}
			}
			c.m.Domains = append(c.m.Domains, dom)
			for _, rr := range racks {
				rr.Domains = append(rr.Domains, dom)
			}
		}
	}
}

func (c *compiler) loops() {
	for _, lp := range c.est.Spec.Facility.Cooling.Loops {
		l := &model.Loop{Name: lp.Name, Profile: lp.Profile, CapacityKW: lp.CapacityKW, SupplyC: lp.SupplyC, Flow: true}
		if l.SupplyC == 0 {
			l.SupplyC = 30
		}
		if len(lp.Racks) == 0 {
			c.warnf("cooling loop %s: no racks are on it", lp.Name)
		}
		for _, rn := range lp.Racks {
			var found *model.Rack
			for _, r := range c.m.Racks {
				if r.Name == rn {
					found = r
				}
			}
			if found == nil {
				c.errf("cooling loop %s: rack %s not found", lp.Name, rn)
				continue
			}
			l.Racks = append(l.Racks, found)
			found.Loop = l
		}
		c.m.Loops[lp.Name] = l
	}
	for _, r := range c.m.Racks {
		if fmt.Sprint(r.Format.Spec.Cooling["kind"]) == "liquid" && r.Loop == nil {
			c.warnf("rack %s is liquid-cooled and on no cooling loop; coolant temperatures use the default supply", r.Name)
		}
	}
}

// ---------------------------------------------------------------- validation and finish

func (c *compiler) validate() {
	sp := c.est.Spec
	c.unconnected()
	if sp.Clock == "virtual" {
		for _, d := range c.m.Devices {
			if d.Fidelity == "vm" || d.Fidelity == "hardware" {
				c.errf("clock: virtual is refused: %s is at %s fidelity (D22)", d.Path, d.Fidelity)
				break
			}
		}
		for _, f := range sp.Fabrics {
			if f.NOS != "none" {
				c.errf("clock: virtual is refused: fabric %s runs a real NOS (%s) (D22)", f.Name, f.NOS)
			}
		}
		if len(sp.Stacks) > 0 {
			c.errf("clock: virtual is refused: a stack is installed (D22)")
		}
	}
	for _, o := range c.over {
		for _, d := range c.m.Devices {
			if d.Generated != "" && o.sel.HasPatterns() && o.sel.MatchPath(d.Path) && o.level != d.Fidelity {
				c.errf("fidelity override %q names switch %s, whose fidelity derives from its fabric's nos (D21)", o.sel.Raw, d.Path)
			}
		}
	}
	for _, s := range sp.Stacks {
		name, _, _ := strings.Cut(s.Name, "@")
		st, ok := c.reg.Stacks[name]
		if !ok {
			c.errf("stack %s: not found", s.Name)
			continue
		}
		for _, imp := range s.Impersonators {
			found := false
			for _, i := range st.Spec.Impersonators {
				if i.Name == imp {
					found = true
				}
			}
			if !found {
				c.errf("stack %s: impersonator %q is not one the stack lists", s.Name, imp)
			}
		}
	}
	if sp.Facility.BMS != nil {
		if _, ok := c.reg.Topics[sp.Facility.BMS.Dialect]; !ok {
			c.errf("facility.bms: dialect %q not found", sp.Facility.BMS.Dialect)
		}
	}
	for _, d := range c.m.Devices {
		for _, beh := range d.Profile.Spec.Behaviours {
			if req, ok := beh["requires"].(string); ok {
				if err := expr.Check(expr.EnvBehaviour, req); err != nil {
					c.errf("profile %s: %v", d.ProfileName, err)
				}
			}
		}
	}
}

func (c *compiler) finish() {
	sort.Slice(c.m.Devices, func(i, j int) bool { return c.m.Devices[i].Path < c.m.Devices[j].Path })
	sort.Slice(c.m.Links, func(i, j int) bool { return c.m.Links[i].ID < c.m.Links[j].ID })
	sort.Slice(c.m.Racks, func(i, j int) bool { return c.m.Racks[i].Path < c.m.Racks[j].Path })
	initial := c.est.Spec.InitialState
	for _, d := range c.m.Devices {
		st := &d.State
		st.Power = model.On
		if initial == "off" && !d.OnStandby() {
			st.Power = model.Off // a DPU on its host's standby power runs while the host is off (D103)
		}
		st.AC, st.BMCUp = true, d.HasBMC()
		st.Booted = "os"
		st.Bios, st.BiosPending, st.Patches = map[string]any{}, map[string]any{}, map[string]map[string]any{}
		st.Sessions, st.Counters, st.Outlets = map[string]model.Session{}, map[string]float64{}, map[int]bool{}
		st.Firmware = map[string]*model.FirmwareState{}
		st.Utilisation = 0.5
		st.Boot = model.BootState{OverrideTarget: "None", OverrideEnabled: "Disabled", Order: []string{"Pxe", "Hdd"}}
		for _, fw := range d.Profile.Spec.Firmware {
			st.Firmware[fw.Component] = &model.FirmwareState{Component: fw.Component, Version: fw.Baseline, Baseline: fw.Baseline, ApplyOn: fw.ApplyOn}
		}
		if d.HasBMC() {
			st.Accounts = []model.Account{{ID: "1", User: d.Identity.BMCUser, Password: d.Identity.BMCPassword, Role: "Administrator", Enabled: true}}
		}
		if d.Profile.Spec.SNMP != nil {
			for i := 1; i <= d.Profile.Spec.SNMP.Outlets; i++ {
				st.Outlets[i] = true
			}
		}
		// a racked host booted to its OS: the boot drive holds it, the rest hold data
		boot := d.BootDrive()
		for _, dr := range d.Drives() {
			dr.State.Contents = "data"
			if dr == boot && d.IsHost() {
				dr.State.Contents = "installed"
			}
		}
	}
}

// Fail reports whether err is a refusal.
func Fail(err error) (*Error, bool) {
	e, ok := err.(*Error)
	return e, ok
}

var accelGBRe = regexp.MustCompile(`(?i)(\d+)\s*GB\b`)

// accelMemoryMiB is an accelerator's own memory: the profile's memoryGiB, else a "<n>GB" in its
// model string ("NVIDIA H100 80GB HBM3"), else 0 (unknown).
func accelMemoryMiB(cs schema.ComponentSpec) float64 {
	if cs.Kind != "accelerator" {
		return 0
	}
	if cs.MemoryMiB > 0 {
		return cs.MemoryMiB
	}
	if cs.MemoryGiB > 0 {
		return cs.MemoryGiB * 1024
	}
	if m := accelGBRe.FindStringSubmatch(cs.Model); m != nil {
		gb, _ := strconv.ParseFloat(m[1], 64)
		return gb * 1024
	}
	return 0
}

// unconnected warns about a rack's host ports that no fabric cables: a role the device has but
// the estate gives it no network for (for example InfiniBand scale-out NICs in racks that no
// InfiniBand fabric selects).
func (c *compiler) unconnected() {
	roles := map[string]bool{"scale-out": true, "frontend": true, "provisioning": true, "storage": true}
	for _, r := range c.m.Racks {
		type key struct{ kind, role string }
		n := map[key]int{}
		var order []key
		seen := map[*model.Device]bool{}
		var walk func(d *model.Device)
		walk = func(d *model.Device) {
			if seen[d] {
				return
			}
			seen[d] = true
			if d.Generated == "" && d.BaseClass != "switch" && d.Class != "switch" {
				for _, p := range d.Ports {
					if p.Link == nil && roles[p.Role] && (p.Kind == "ethernet" || p.Kind == "infiniband") {
						k := key{p.Kind, p.Role}
						if n[k] == 0 {
							order = append(order, k)
						}
						n[k]++
					}
				}
			}
			for _, ch := range d.Children {
				walk(ch)
			}
		}
		for _, d := range r.Devices {
			walk(d)
		}
		for _, k := range order {
			c.warnf("rack %s: %d %s %s ports are on no fabric", r.Name, n[k], k.kind, k.role)
		}
	}
}
