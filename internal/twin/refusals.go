package twin

import (
	"fmt"
	"runtime"
	"sort"
	"strings"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/adapter/netsim"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/pack"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// Refusals are what up would refuse a compiled estate for, in up's order and words, without
// starting anything. One that another host, substrate or set of adapters would lift is an
// adapter.Elsewhere. What only a start can find out (root, a container engine, an image, a free
// port, the state directory's lock) is not here.
func Refusals(est *schema.Estate, m *model.Model, reg *pack.Registry, opt Options) ([]error, error) {
	names, insts, err := newAdapters(opt.Adapters)
	if err != nil {
		return nil, err
	}
	_, refused := refusals(est, m, reg, names, insts, stackOutputs(est, opt), opt.AllowTCG)
	return refused, nil
}

// newAdapters makes the named adapters, or every registered one.
func newAdapters(names []string) ([]string, []adapter.Adapter, error) {
	regMu.Lock()
	defer regMu.Unlock()
	if len(names) == 0 {
		for k := range factories {
			names = append(names, k)
		}
		sort.Strings(names)
	}
	var insts []adapter.Adapter
	for _, name := range names {
		f := factories[name]
		if f == nil {
			return nil, nil, fmt.Errorf("no adapter %q", name)
		}
		insts = append(insts, f())
	}
	return names, insts, nil
}

// stackOutputs are the estate's stacks' outputs, with the caller's over them.
func stackOutputs(est *schema.Estate, opt Options) map[string]string {
	outputs := map[string]string{}
	for _, s := range est.Spec.Stacks {
		for k, v := range s.Outputs {
			outputs[k] = v
		}
	}
	for k, v := range opt.Outputs {
		outputs[k] = v
	}
	return outputs
}

// refusals also returns the substrate adapter each vm device is claimed for.
func refusals(est *schema.Estate, m *model.Model, reg *pack.Registry, names []string, insts []adapter.Adapter,
	outputs map[string]string, allowTCG bool) (map[string]string, []error) {
	var out []error
	never := func(f string, a ...any) { out = append(out, fmt.Errorf(f, a...)) }
	elsewhere := func(f string, a ...any) { out = append(out, adapter.Elsewhere{Err: fmt.Errorf(f, a...)}) }

	nosSwitches := NOSSwitches(m)
	var subs []adapter.Substrate
	for _, a := range insts {
		if s, ok := a.(adapter.Substrate); ok {
			subs = append(subs, s)
		}
	}
	claims := map[string]string{}
	said := map[string]bool{} // a rack of hosts QEMU cannot run is one refusal, not one a host
	for _, d := range m.Devices {
		if _, ok := nosSwitches[d]; ok && d.Fidelity == "vm" {
			continue // its NOS runs it, on the network substrate (below)
		}
		if d.Fidelity == "vm" {
			// a vm device runs only where an enabled substrate adapter accepts it (09), and in
			// exactly one: the one claimed for it, which alone plans it (a BlueField's Arm in the
			// bluefield adapter even with the vm adapter enabled)
			s, why := adapter.ClaimSubstrate(est, d, subs, allowTCG)
			if why != nil {
				if k := strings.ReplaceAll(why.Error(), d.Path, ""); !said[k] {
					said[k] = true
					elsewhere("%s is at vm fidelity and cannot run here: %v; run it at model fidelity, or where QEMU can run its guest (09)", d.Path, why)
				}
				continue
			}
			claims[d.Path] = s.Name()
		}
		if d.Fidelity == "hardware" && !said["hardware"] {
			said["hardware"] = true
			// no host has one: the bridge is not built
			never("%s is at hardware fidelity: no hardware bridge is configured on this host (07)", d.Path)
		}
	}

	substrate := est.Spec.Adapters.Network.Substrate
	switch substrate {
	case "", "loopback", "tap":
	default:
		never("spec.adapters.network.substrate %q: loopback or tap", substrate)
	}
	if substrate == "" || substrate == "loopback" {
		var fabrics []string
		for n := range m.Fabrics {
			fabrics = append(fabrics, n)
		}
		sort.Strings(fabrics)
		for _, n := range fabrics {
			if f := m.Fabrics[n]; f.NOS != "none" {
				// a real NOS's ports are veths the tap substrate wires into its namespace (D20);
				// the loopback substrate has no link layer to give it (D34)
				elsewhere("fabric %s runs nos %s: a real NOS needs spec.adapters.network.substrate: tap (a Linux host with a NOS runtime, D20); on the loopback substrate use nos: none (model switches)", f.Name, f.NOS)
			}
		}
	}
	if s := strings.TrimSpace(outputs["siteServices"]); s != "" {
		if _, err := netsim.ParseServices(s); err != nil {
			never("the stack's siteServices output: %w", err)
		}
	}
	if substrate == "tap" {
		regMu.Lock()
		build, plan := netSubstrates[substrate], netPlans[substrate]
		regMu.Unlock()
		if build == nil {
			elsewhere("spec.adapters.network.substrate %s: not available on %s (the TAP substrate is Linux only, D20, and is linked in by importing package tap); use the loopback substrate here", substrate, runtime.GOOS)
		}
		if plan != nil {
			if err := plan(m, est, outputs); err != nil {
				never("the %s substrate: %w", substrate, err)
			}
		}
	}
	rt := &adapter.Runtime{Reg: reg, Assets: AssetsDir(), Outputs: outputs, AllowTCG: allowTCG, Claims: claims}
	for i, a := range insts {
		if c, ok := a.(adapter.Checker); ok {
			if err := c.Check(m, rt); err != nil {
				never("adapter %s: %w", names[i], err)
			}
		}
	}
	return claims, out
}
