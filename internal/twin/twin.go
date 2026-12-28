// Package twin brings an estate up: compile, engine, substrate, adapters; and down again.
package twin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BudEcosystem/dc-twin/internal/accessor"
	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/pack"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// Factory builds an adapter; packages register theirs in init.
type Factory func() adapter.Adapter

var (
	regMu     sync.Mutex
	factories = map[string]Factory{}
)

// Register adds an adapter factory under a name.
func Register(name string, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	factories[name] = f
}

// NetworkSubstrate builds a link-layer substrate for an estate (netsim.L2): the tap package
// registers "tap" on Linux (D20). Without one, endpoints are loopback ports (D34).
type NetworkSubstrate func(ctx context.Context, a NetworkArgs) (netsim.L2, error)

// NetworkArgs is what a network substrate is built from.
type NetworkArgs struct {
	Estate *schema.Estate
	Engine *engine.Engine
	// Net is the loopback substrate, whose estate CA issues what a real NOS's management
	// interfaces present and accept.
	Net      *netsim.Net
	StateDir string
	Outputs  map[string]string
	Log      *slog.Logger
}

var netSubstrates = map[string]NetworkSubstrate{}

// RegisterNetworkSubstrate adds a network substrate under the name spec.adapters.network.substrate
// selects.
func RegisterNetworkSubstrate(name string, f NetworkSubstrate) {
	regMu.Lock()
	defer regMu.Unlock()
	netSubstrates[name] = f
}

// NetworkPlan checks what a network substrate would build for an estate, starting nothing: its
// error is the one the substrate would refuse the estate with.
type NetworkPlan func(m *model.Model, est *schema.Estate, outputs map[string]string) error

var netPlans = map[string]NetworkPlan{}

// RegisterNetworkPlan adds a network substrate's plan check under the substrate's name.
func RegisterNetworkPlan(name string, f NetworkPlan) {
	regMu.Lock()
	defer regMu.Unlock()
	netPlans[name] = f
}

// NetworkHold takes what a network substrate has outside the state directory (the real switches'
// container names on their engine) for this process, before anything is started: its error is that
// another twin has it. A nil Hold is an estate with nothing to hold.
type NetworkHold func(m *model.Model, est *schema.Estate, stateDir string, log *slog.Logger) (Hold, error)

// Hold is what NetworkHold took. It ends with the process, however that ends.
type Hold interface {
	// Keep holds it once more, for one more Release.
	Keep()
	Release()
}

var (
	netHolds = map[string]NetworkHold{}
	leaving  atomic.Bool
)

// Leave says that this process is on its way out, so that a twin of the same estate being started
// waits for it rather than be refused. It is the process's and not a Twin's: a stop may come in the
// middle of an apply, which has no twin to ask until it is over.
func Leave() { leaving.Store(true) }

// Leaving is whether Leave was called.
func Leaving() bool { return leaving.Load() }

// RegisterNetworkHold adds a network substrate's hold under the substrate's name.
func RegisterNetworkHold(name string, f NetworkHold) {
	regMu.Lock()
	defer regMu.Unlock()
	netHolds[name] = f
}

// NOSSwitches are the switches a real NOS serves: those a fabric with a real nos generated, and
// those with a port cabled in such a fabric (a rack's management switch on a real-NOS OOB
// fabric). Their `vm` fidelity is the NOS's (D21), not a QEMU machine's.
func NOSSwitches(m *model.Model) map[*model.Device]string {
	out := map[*model.Device]string{}
	for _, f := range m.Fabrics {
		if f.NOS == "none" {
			continue
		}
		for _, d := range f.Devices {
			out[d] = f.NOS
		}
	}
	for _, l := range m.Links {
		f := m.Fabrics[l.Fabric]
		if f == nil || f.NOS == "none" {
			continue
		}
		for _, p := range []*model.Port{l.A, l.B} {
			// a switch's management port cabled into this fabric (a leaf's mgmt0 on the OOB
			// network) does not make the switch this fabric's: its own fabric names its NOS
			if p.Device.BaseClass == "switch" && p.Role != "management" {
				if _, own := out[p.Device]; !own {
					out[p.Device] = f.NOS
				}
			}
		}
	}
	return out
}

// Options for Up.
type Options struct {
	StateDir    string
	AllowTCG    bool
	Adapters    []string // empty: every registered adapter
	GatewayAddr string
	Log         *slog.Logger
	Outputs     map[string]string
	// LogRetention bounds the committed event log on disk (D27); zero fields take the defaults.
	LogRetention engine.LogRetention
}

// Twin is a running estate.
type Twin struct {
	Estate   *schema.Estate
	File     string
	Engine   *engine.Engine
	Reg      *pack.Registry
	Net      *netsim.Net
	Adapters []adapter.Adapter
	Lock     *pack.Lock
	Warnings []string
	Runtime  *adapter.Runtime
	cancel   context.CancelFunc
	hold     Hold // nil when there is nothing to hold
	release  sync.Once
}

// Up compiles an estate and starts it.
func Up(estatePath string, opt Options) (*Twin, error) {
	reg, err := compile.Registry()
	if err != nil {
		return nil, err
	}
	est, _, err := compile.LoadEstate(estatePath)
	if err != nil {
		return nil, err
	}
	return UpEstate(est, estatePath, reg, opt)
}

// UpEstate starts an already-loaded estate.
func UpEstate(est *schema.Estate, file string, reg *pack.Registry, opt Options) (*Twin, error) {
	if opt.Log == nil {
		opt.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: compile.HostArch(), AllowTCG: opt.AllowTCG})
	if err != nil {
		return nil, err
	}
	names, insts, err := newAdapters(opt.Adapters)
	if err != nil {
		return nil, err
	}
	outputs := stackOutputs(est, opt)
	claims, refused := refusals(est, res.Model, reg, names, insts, outputs, opt.AllowTCG)
	if len(refused) > 0 {
		return nil, refused[0]
	}
	substrate := est.Spec.Adapters.Network.Substrate
	if substrate == "loopback" {
		substrate = ""
	}
	if opt.StateDir == "" {
		opt.StateDir = filepath.Join(os.TempDir(), "dc-twin", est.Metadata.Name)
	}
	// before the state directory, whose event log a running twin of this estate may be writing
	regMu.Lock()
	take := netHolds[substrate]
	regMu.Unlock()
	var hold Hold
	if take != nil {
		if hold, err = take(res.Model, est, opt.StateDir, opt.Log); err != nil {
			return nil, err
		}
	}
	up := false
	defer func() {
		if !up && hold != nil {
			hold.Release()
		}
	}()
	if err := os.MkdirAll(opt.StateDir, 0o700); err != nil {
		return nil, err
	}
	warnings := append([]string{}, res.Warnings...)
	if file != "" {
		lockPath := filepath.Join(opt.StateDir, filepath.Base(file)+".lock")
		if prev, err := os.ReadFile(lockPath); err == nil {
			var old pack.Lock
			if schema.Decode(prev, &old) == nil {
				have := map[string]pack.LockEntry{}
				for _, l := range res.Lock.Packs {
					have[l.Name] = l
				}
				for _, l := range old.Packs {
					cur, ok := have[l.Name]
					switch {
					case !ok || cur.Version != l.Version:
						return nil, fmt.Errorf("the lockfile %s pins %s@%s; the estate now resolves %s@%s — remove the lock to accept the change (13 — Names, pins and the lockfile)", lockPath, l.Name, l.Version, l.Name, cur.Version)
					case cur.Digest != l.Digest:
						warnings = append(warnings, fmt.Sprintf("pack %s@%s changed content under the same version (lock %s, now %s)", l.Name, l.Version, l.Digest[:19], cur.Digest[:19]))
					}
				}
			}
		}
		_ = os.WriteFile(lockPath, res.Lock.Marshal(), 0o644)
	}
	eng, err := engine.New(res.Model, reg, filepath.Join(opt.StateDir, "events.jsonl"))
	if err != nil {
		return nil, err
	}
	eng.SetLogRetention(opt.LogRetention)
	n, err := netsim.New(opt.StateDir, est.Spec.Adapters.Network.BasePort)
	if err != nil {
		return nil, err
	}
	if err := n.StartGateway(opt.GatewayAddr); err != nil {
		return nil, err
	}
	// The stack's services at their site addresses (siteServices) are the site's, not one
	// adapter's: the site gateway routes a stack process to them as a vm guest's segment gateway
	// routes the guest, so DPF and a DPU (or NICo and a booting host) name a service by one address.
	if s := strings.TrimSpace(outputs["siteServices"]); s != "" {
		svcs, err := netsim.ParseServices(s)
		if err != nil {
			n.Close()
			return nil, fmt.Errorf("the stack's siteServices output: %w", err)
		}
		n.SetServices(svcs)
	}
	rt := &adapter.Runtime{Engine: eng, Reg: reg, Net: n, StateDir: opt.StateDir, Assets: AssetsDir(), Log: opt.Log, Outputs: outputs, AllowTCG: opt.AllowTCG, Claims: claims}
	t := &Twin{Estate: est, File: file, Engine: eng, Reg: reg, Net: n, Lock: res.Lock, Warnings: warnings, Runtime: rt}
	// Peer is read from adapters' goroutines while later adapters are still starting.
	var peersMu sync.Mutex
	rt.Peer = func(name string) adapter.Adapter {
		peersMu.Lock()
		defer peersMu.Unlock()
		return t.Adapter(name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	if substrate != "" {
		regMu.Lock()
		build := netSubstrates[substrate]
		regMu.Unlock()
		l2, err := build(ctx, NetworkArgs{Estate: est, Engine: eng, Net: n, StateDir: opt.StateDir, Outputs: outputs, Log: opt.Log})
		if err != nil {
			t.Down()
			return nil, fmt.Errorf("the %s substrate: %w", substrate, err)
		}
		n.L2 = l2
	}
	for i, a := range insts {
		name := names[i]
		if err := a.Start(ctx, rt); err != nil {
			t.Down()
			return nil, fmt.Errorf("adapter %s: %w", name, err)
		}
		peersMu.Lock()
		t.Adapters = append(t.Adapters, a)
		peersMu.Unlock()
	}
	// what a stack set on the BMCs in a previous run on this state directory, as their NVRAM
	// keeps it (D96): after the adapters seeded their factory state
	if restored, err := eng.KeepNVRAM(opt.StateDir); err != nil {
		eng.Incident("nvram", "BMC NVRAM not restored (D96): "+err.Error())
	} else if len(restored) > 0 && opt.Log != nil {
		opt.Log.Info("BMC NVRAM restored (D96)", "devices", len(restored))
	}
	eng.Start()
	_ = n.Write()
	_ = writeStackInputs(t)
	t.hold, up = hold, true
	return t, nil
}

// NVOSPorts are an NVLink switch tray's NVOS management ports: its management-role Ethernet
// ports other than the BMC's (mgmt0 on nvidia/nvlink-switch-tray). NVOS, the tray's own OS, runs
// on the tray's CPU and is reached on them; the BMC, on standby power, is reached on bmc0. The
// rule is shared by the three places that need it: the dhcp adapter runs NVOS's DHCP client on
// these ports, the nvue adapter serves NVUE at their lease, and the stack inputs hand their MACs
// to a stack (D46).
func NVOSPorts(d *model.Device) []*model.Port {
	if d.BaseClass != "switch-tray" {
		return nil
	}
	bmc := compile.BMCPort(d)
	var out []*model.Port
	for _, p := range d.Ports {
		if p.Role == "management" && p.Kind == "ethernet" && p.Component == nil && p != bmc && p.MAC != "" {
			out = append(out, p)
		}
	}
	return out
}

// StackLeased reports whether a management port's address is the stack's to give: its network
// has dhcp: stack. On a site such an interface has neither an address nor a name (its DNS record
// comes with its lease) until the stack's DHCP server serves it, so the site gateway routes its
// host name only while it holds a lease.
func StackLeased(m *model.Model, p *model.Port) bool {
	if p == nil {
		return false
	}
	n := m.Networks[p.Network]
	return n != nil && n.DHCP == "stack" && n.Role == "management"
}

// NameRouted reports whether the site gateway routes a management interface's host name: always,
// unless its address is the stack's to give (StackLeased), and then only while it holds a lease.
// The Redfish, NVUE and NMX-C adapters each route a name by it.
func NameRouted(stackLeased bool, lease string) bool {
	return !stackLeased || lease != ""
}

// ExpectedMachine is one entry of stack-inputs/expected-machines.json (D38): what a site's
// inventory lists for a device with a BMC. NVOSMACs is an NVLink switch tray's NVOS management
// MACs (D46), absent on every other device: NICo will not manage a switch without them
// (`No NVOS MAC addresses on expected switch`), and finds the switch's NVOS interface among the
// MACs that DHCP by them.
type ExpectedMachine struct {
	BMCMAC   string   `json:"bmcMAC"`
	Serial   string   `json:"serial"`
	User     string   `json:"user"`
	Password string   `json:"password"`
	Rack     string   `json:"rack"`
	Path     string   `json:"path"`
	NVOSMACs []string `json:"nvosMACs,omitempty"`
}

// ExpectedMachines lists a model's expected machines, in device order. It reads compiled
// identity only (factory credentials, not rotated ones), as a site's inventory holds it.
func ExpectedMachines(m *model.Model) []ExpectedMachine {
	var list []ExpectedMachine
	for _, d := range m.Devices {
		if !d.HasBMC() {
			continue
		}
		rack := ""
		if r := d.RackOf(); r != nil {
			rack = r.Name
		}
		e := ExpectedMachine{BMCMAC: d.Identity.BMCMAC, Serial: d.Identity.Serial, User: d.Identity.BMCUser,
			Password: d.Identity.BMCPassword, Rack: rack, Path: d.Path}
		for _, p := range NVOSPorts(d) {
			e.NVOSMACs = append(e.NVOSMACs, p.MAC)
		}
		list = append(list, e)
	}
	return list
}

// writeStackInputs hands the software under test what a site hands its lifecycle manager before
// discovery: the expected machines (BMC MAC, serial, factory credentials, rack, and a switch
// tray's NVOS MACs), as NICo's expected-machines and expected-switches imports take them.
// Nothing else of the twin's state is given. It is written whenever the model has a device with
// a BMC, whether or not the estate lists a stack: a stack installed by other tooling (GPU
// Foundry's, `stacks: []`) needs the same list (D38).
func writeStackInputs(t *Twin) error {
	var list []ExpectedMachine
	t.Engine.Read(func(m *model.Model) { list = ExpectedMachines(m) })
	if len(list) == 0 {
		return nil
	}
	dir := filepath.Join(t.Runtime.StateDir, "stack-inputs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(list, "", "  ")
	return os.WriteFile(filepath.Join(dir, "expected-machines.json"), b, 0o600)
}

// Down stops adapters, the engine and the substrate.
func (t *Twin) Down() {
	if t.cancel != nil {
		t.cancel()
	}
	for i := len(t.Adapters) - 1; i >= 0; i-- {
		_ = t.Adapters[i].Stop()
	}
	if t.Engine != nil {
		t.Engine.Stop()
		accessor.Forget(t.Engine)
	}
	if t.Net != nil {
		t.Net.Close()
	}
	if t.hold != nil {
		t.release.Do(t.hold.Release)
	}
}

// Keep keeps the estate held from this twin's Down to the start of the one that takes its place in
// this process, until the function it returns is called.
func (t *Twin) Keep() (release func()) {
	if t.hold == nil {
		return func() {}
	}
	t.hold.Keep()
	return t.hold.Release
}

// Adapter returns a running adapter by name.
func (t *Twin) Adapter(name string) adapter.Adapter {
	for _, a := range t.Adapters {
		if a.Name() == name {
			return a
		}
	}
	return nil
}
