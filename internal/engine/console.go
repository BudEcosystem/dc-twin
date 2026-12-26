package engine

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/model"
)

// The console's view of the devices and the cabling (09 — What changed since a version). A client
// names the version it holds and gets what changed since. What changed is found by comparing
// renderings, not from events: sensors, power draw and derived health move without one.
//
// The devices and the cables are the estate's and fixed for an engine's life (an apply starts a
// new one), so a version is good for one engine: "<engine>.<number>". A version of another engine
// is unknown here, and is answered with everything.

// consoleState is what the versions are counted from.
type consoleState struct {
	once sync.Once
	id   string // this engine's part of a version, set by the first answer

	devMu sync.Mutex
	devs  []renderedDevice // each device as last rendered, in the estate's order
	ver   uint64
	at    time.Time // when the last rendering began (wall)
	seq   uint64    // and the event and the engine clock it was made at
	now   time.Time
	made  int // renderings made

	linkMu  sync.Mutex
	links   []*model.Link     // in id order, as Links lists them
	up      []versioned[bool] // whether each is up
	linkVer uint64
}

// versioned is a value and the version it last changed at.
type versioned[T any] struct {
	v   T
	ver uint64
}

// renderedDevice is a device's JSON and the version it last changed at; fields, once it has changed,
// has the same of each of its fields.
type renderedDevice struct {
	b      json.RawMessage
	ver    uint64
	fields map[string]versioned[json.RawMessage]
}

// change puts a new rendering in place of the last.
func (r *renderedDevice) change(b []byte, ver uint64) {
	var was, now map[string]json.RawMessage
	if r.b != nil {
		_ = json.Unmarshal(b, &now)
		if r.fields == nil {
			_ = json.Unmarshal(r.b, &was)
			r.fields = make(map[string]versioned[json.RawMessage], len(was))
			for k, v := range was {
				r.fields[k] = versioned[json.RawMessage]{v, r.ver}
			}
		}
		for k, v := range now {
			if !bytes.Equal(v, r.fields[k].v) {
				r.fields[k] = versioned[json.RawMessage]{v, ver}
			}
		}
	}
	r.b, r.ver = b, ver
}

// after is the device's path and the fields that changed after a version.
func (r *renderedDevice) after(ver uint64) json.RawMessage {
	out := map[string]json.RawMessage{"path": r.fields["path"].v}
	for k, f := range r.fields {
		if f.ver > ver {
			out[k] = f.v
		}
	}
	b, _ := json.Marshal(out)
	return b
}

// consoleShare is how long a rendering answers other polls, so that many consoles, or one during a
// storm of events, cost at most one rendering per consoleShare.
var consoleShare = 250 * time.Millisecond

// consoleDevice is a device as the console draws it: the fields of deviceView it reads (live.js), with
// the same names and values. A field live.js comes to read has to be added here: a test fails until
// it is (TestConsoleClientFollowsTheTwin). A field that can change is never left out when it is
// empty: a client that holds the last value would keep it.
type consoleDevice struct {
	Path       string                     `json:"path"`
	Name       string                     `json:"name"`
	Rack       string                     `json:"rack"`
	Class      string                     `json:"class"`
	Units      int                        `json:"units"`
	Profile    string                     `json:"profile"`
	Fidelity   string                     `json:"fidelity"`
	Dialect    string                     `json:"dialect"`
	Parent     string                     `json:"parent,omitempty"`
	Power      string                     `json:"power"`
	Health     string                     `json:"health"`
	BMC        bool                       `json:"bmc"`
	DrawW      float64                    `json:"drawW"`
	Identity   consoleIdentity            `json:"identity"`
	Endpoint   consoleEndpoint            `json:"endpoint"`
	Lease      string                     `json:"lease"`
	Firmware   map[string]consoleFirmware `json:"firmware"`
	Faults     []consoleFault             `json:"faults"`
	Sensors    map[string]float64         `json:"sensors"`
	Components []consoleComponent         `json:"components"`
}

type consoleIdentity struct {
	Serial string `json:"serial"`
	BMCMAC string `json:"bmcMAC"`
}

type consoleEndpoint struct {
	SiteIP string `json:"siteIP"`
}

type consoleFirmware struct {
	Version  string `json:"version"`
	Baseline string `json:"baseline"`
}

type consoleFault struct {
	ID     string `json:"id"`
	Fault  string `json:"fault"`
	Target string `json:"target"`
}

type consoleComponent struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Model  string `json:"model"`
	Vendor string `json:"vendor"`
	Health string `json:"health"`
	State  string `json:"state"`
}

func (e *Engine) consoleDevice(d *model.Device) consoleDevice {
	v := consoleDevice{Path: d.Path, Name: d.Name, Class: d.Class, Units: d.Units, Profile: d.ProfileName, Fidelity: d.Fidelity,
		Dialect: d.Dialect, Power: d.State.Power, Health: e.deviceHealth(d), BMC: e.bmcAvailable(d), DrawW: round(e.draw(d)),
		Identity: consoleIdentity{d.Identity.Serial, d.Identity.BMCMAC}, Endpoint: consoleEndpoint{d.Endpoint.SiteIP}, Sensors: e.sensorsLocked(d)}
	if r := d.RackOf(); r != nil {
		v.Rack = r.Name
	}
	if d.Parent != nil {
		v.Parent = d.Parent.Path
	}
	if d.State.Lease != nil {
		v.Lease = d.State.Lease.IP
	}
	v.Firmware = make(map[string]consoleFirmware, len(d.State.Firmware))
	for k, f := range d.State.Firmware {
		v.Firmware[k] = consoleFirmware{f.Version, f.Baseline}
	}
	v.Faults = []consoleFault{}
	for _, f := range e.faultsTouching(d) {
		v.Faults = append(v.Faults, consoleFault{f.ID, f.Fault, f.Target})
	}
	v.Components = make([]consoleComponent, 0, len(d.Components))
	for _, c := range d.Components {
		v.Components = append(v.Components, consoleComponent{c.Name, c.Path, c.Kind, c.Model, c.Vendor, e.componentHealth(c), e.componentState(c)})
	}
	return v
}

// ConsoleDevices is every device when Full, else those that changed after a version: of each, its
// path and the fields that changed.
type ConsoleDevices struct {
	Version string            `json:"version"`
	Full    bool              `json:"full"`
	Devices []json.RawMessage `json:"devices"`
}

// ConsoleDevices returns the devices that changed after since, or all of them when since is not a
// version of this engine. The answer holds every event committed before the call.
func (e *Engine) ConsoleDevices(since string) ConsoleDevices {
	called := time.Now()
	e.mu.RLock()
	seq, now := e.seq, e.now
	e.mu.RUnlock()

	c := &e.console
	c.devMu.Lock()
	defer c.devMu.Unlock()
	// A rendering begun after the call has what the caller must see. So has a recent one that no
	// event has followed; on a virtual clock no time may have passed since either.
	age := time.Since(c.at)
	current := c.at.After(called) || c.seq >= seq && age < consoleShare && !(e.virtual && now.After(c.now))
	if !current {
		if age < consoleShare {
			time.Sleep(consoleShare - age) // whoever calls meanwhile shares the next rendering
		}
		e.renderConsole()
	}
	from := c.since(since, c.ver)
	out := ConsoleDevices{Version: c.version(c.ver), Full: from == 0, Devices: []json.RawMessage{}}
	for i := range c.devs {
		switch d := &c.devs[i]; {
		case out.Full:
			out.Devices = append(out.Devices, d.b)
		case d.ver > from:
			out.Devices = append(out.Devices, d.after(from))
		}
	}
	return out
}

// renderConsole renders every device and gives those that changed the next version. The caller
// holds devMu; the engine is locked only while its state is read.
func (e *Engine) renderConsole() {
	c := &e.console
	c.made++
	c.at = time.Now()
	e.mu.RLock()
	c.seq, c.now = e.seq, e.now
	views := make([]consoleDevice, len(e.M.Devices))
	for i, d := range e.M.Devices {
		views[i] = e.consoleDevice(d)
	}
	e.mu.RUnlock()
	next, changed := c.ver+1, c.devs == nil
	if c.devs == nil {
		c.devs = make([]renderedDevice, len(views))
	}
	for i := range views {
		b, _ := json.Marshal(&views[i])
		if !bytes.Equal(b, c.devs[i].b) {
			c.devs[i].change(b, next)
			changed = true
		}
	}
	if changed {
		c.ver = next
	}
}

func (c *consoleState) run() string {
	c.once.Do(func() { c.id = strconv.FormatInt(time.Now().UnixNano(), 36) })
	return c.id
}

func (c *consoleState) version(n uint64) string { return c.run() + "." + strconv.FormatUint(n, 10) }

// since is the number of a version this engine has given out, or 0.
func (c *consoleState) since(version string, last uint64) uint64 {
	id, num, _ := strings.Cut(version, ".")
	n, err := strconv.ParseUint(num, 10, 64)
	if err != nil || id != c.run() || n > last {
		return 0
	}
	return n
}

// ConsoleLinks is the cabling as a table when Full, else only the links that went up or down after
// a version. A link is named by its place in the table, which is Links' order.
type ConsoleLinks struct {
	Version string `json:"version"`
	Full    bool   `json:"full"`
	// Names holds each kind, fabric and port ref once, and Devices each device's path, rack and class.
	Names   []string    `json:"names,omitempty"`
	Devices [][3]string `json:"devices,omitempty"`
	// Links holds, per link, its kind and fabric (in Names) and each end: its device (in Devices) and
	// what follows the device's path in the port's ref (in Names).
	Links [][6]int `json:"links,omitempty"`
	// Down and Up are the links now down and up again. Full, Down is every link that is down.
	Down []int `json:"down"`
	Up   []int `json:"up"`
}

// ConsoleLinks returns the links that went up or down after since, or the whole cabling when since
// is not a version of this engine.
func (e *Engine) ConsoleLinks(since string) ConsoleLinks {
	c := &e.console
	c.linkMu.Lock()
	defer c.linkMu.Unlock()
	next, changed := c.linkVer+1, c.linkVer == 0
	e.mu.RLock()
	if c.links == nil {
		c.links = append([]*model.Link{}, e.M.Links...)
		sort.Slice(c.links, func(i, j int) bool { return c.links[i].ID < c.links[j].ID })
		c.up = make([]versioned[bool], len(c.links))
		for i := range c.up {
			c.up[i].v = true
		}
	}
	for i, l := range c.links {
		if l.Up != c.up[i].v {
			c.up[i], changed = versioned[bool]{l.Up, next}, true
		}
	}
	e.mu.RUnlock()
	if changed {
		c.linkVer = next
	}
	from := c.since(since, c.linkVer)
	out := ConsoleLinks{Version: c.version(c.linkVer), Full: from == 0, Down: []int{}, Up: []int{}}
	for i, u := range c.up {
		switch {
		case !u.v && u.ver > from:
			out.Down = append(out.Down, i)
		case u.v && u.ver > from && !out.Full:
			out.Up = append(out.Up, i)
		}
	}
	if out.Full {
		out.table(c.links)
	}
	return out
}

// table fills in the cabling. It reads only what the compiler set, which no act changes.
func (t *ConsoleLinks) table(links []*model.Link) {
	names, devs := map[string]int{}, map[*model.Device]int{}
	name := func(s string) int {
		i, ok := names[s]
		if !ok {
			i = len(t.Names)
			names[s], t.Names = i, append(t.Names, s)
		}
		return i
	}
	end := func(p *model.Port) (int, int) {
		i, ok := devs[p.Device]
		if !ok {
			rack := ""
			if r := p.Device.RackOf(); r != nil {
				rack = r.Name
			}
			i = len(t.Devices)
			devs[p.Device], t.Devices = i, append(t.Devices, [3]string{p.Device.Path, rack, p.Device.Class})
		}
		return i, name(strings.TrimPrefix(p.Ref, p.Device.Path))
	}
	t.Links = make([][6]int, len(links))
	for i, l := range links {
		a, pa := end(l.A)
		b, pb := end(l.B)
		t.Links[i] = [6]int{name(l.Kind), name(l.Fabric), a, pa, b, pb}
	}
}
