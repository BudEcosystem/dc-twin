package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BudEcosystem/dc-twin/internal/adapter/nvl"
	"github.com/BudEcosystem/dc-twin/internal/identity"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/mokka"
)

// A `vm` host's GPUs (D92, D93). Each NVIDIA accelerator the model gives the host is one PCI
// function in the guest: QEMU's `dctwin-gpu` device (scripts/qemu/0002-hw-misc-dctwin-gpu.patch),
// a PCI Express endpoint that carries the product's vendor, device, subsystem and class codes, a
// GPU's BAR shape and a device serial number, and nothing behind them. Each sits on a root port
// of its own PCIe expander bridge (pxb-pcie) whose bus number puts the GPU at the address every
// other surface of the twin gives it (mokka.BusID: 0000:18:00.0, 0000:28:00.0, …), the bridge on
// the NUMA node of the socket the GPU hangs off when the guest has one node per socket.
//
// What the GPUs are, beyond their PCI identity, is handed to the guest through fw_cfg at power-on
// (D93): opt/dctwin/gpu/host, the host as internal/mokka reads it from the model (names, UUIDs,
// serials, bus ids, memory, VBIOS, fabric), and opt/dctwin/gpu/overrides, Mokka's override
// document for the model's state at that moment. A tenant image carrying the twin's GPU layer
// (scripts/gpu-overlay) renders its Mokka profile from them, so nvidia-smi in the guest reports
// the model's GPUs at the addresses lspci lists them.

// GPUDevice is the QEMU device a patched build offers.
const GPUDevice = "dctwin-gpu"

// The fw_cfg names and the document the guest reads are internal/mokka's (guest.go).
const (
	FwCfgGPUHost      = mokka.FwCfgGPUHost
	FwCfgGPUOverrides = mokka.FwCfgGPUOverrides
)

type (
	GPUHost     = mokka.GPUHost
	GPUFunction = mokka.GPUFunction
)

// pciProducts is the twin's table of NVIDIA products' PCI identities (device, subsystem), by a
// substring of the NVML name, for profiles that give none (pci.ids; an SXM board's subsystem is
// NVIDIA's own). Order matters: longer names first.
var pciProducts = []struct {
	match          string
	device, subsys uint16
}{
	{"H100 80GB HBM3", 0x2330, 0x16c1}, // GH100 [H100 SXM5 80GB]
	{"H200", 0x2335, 0x18be},           // GH100 [H200 SXM 141GB]
	{"A100-SXM4-80GB", 0x20b2, 0x147f}, // GA100 [A100 SXM4 80GB]
	{"L40S", 0x26b9, 0x1851},           // AD102GL [L40S]
}

// PCIIdentityFor is a GPU component's PCI identity: the profile's, else the table's for its
// product. ok is false when neither knows the product (no function is presented for it).
func PCIIdentityFor(c *model.Component) (GPUFunction, bool) {
	f := GPUFunction{VendorID: 0x10de, ClassCode: 0x030200, NUMANode: -1}
	if p := c.PCI; p != nil {
		dev, err := hex16(p.DeviceID)
		if err != nil || dev == 0 {
			return f, false
		}
		f.DeviceID = dev
		if v, err := hex16(p.VendorID); err == nil && v != 0 {
			f.VendorID = v
		}
		f.SubsystemVendorID = f.VendorID
		if v, err := hex16(p.SubsystemVendorID); err == nil && v != 0 {
			f.SubsystemVendorID = v
		}
		if v, err := hex16(p.SubsystemID); err == nil {
			f.SubsystemID = v
		}
		if p.ClassCode != "" {
			if v, err := strconv.ParseUint(strings.TrimPrefix(p.ClassCode, "0x"), 16, 32); err == nil {
				f.ClassCode = uint32(v)
			}
		}
	} else {
		found := false
		for _, p := range pciProducts {
			if strings.Contains(c.Model, p.match) {
				f.DeviceID, f.SubsystemVendorID, f.SubsystemID, found = p.device, 0x10de, p.subsys, true
				break
			}
		}
		if !found {
			return f, false
		}
	}
	// A GPU's BARs: 16 MiB of registers (32-bit), the framebuffer aperture at its memory rounded
	// up to a power of two (64-bit, prefetchable: 128 GiB for an 80 GB H100), 32 MiB more.
	f.Bar0, f.Bar3 = 16<<20, 32<<20
	f.Bar1 = 1 << 30
	if c.MemoryMiB > 0 {
		f.Bar1 = pow2(uint64(c.MemoryMiB) << 20)
	}
	return f, true
}

func hex16(s string) (uint16, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	v, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(s), "0x"), 16, 16)
	return uint16(v), err
}

func pow2(v uint64) uint64 {
	if v <= 1 {
		return 1
	}
	return 1 << (64 - bits.LeadingZeros64(v-1))
}

// gpuPlan is a host's GPUs: what the guest is told, and the functions QEMU presents.
type gpuPlan struct {
	doc GPUHost
	// absent says why GPUs the model has are not in the guest's PCI tree ("" when they all are).
	absent string
}

// planGPUs reads a host's GPUs from the model. nil when it has no NVIDIA accelerator.
func planGPUs(mm *model.Model, d *model.Device, cpus int, hasDevice bool) *gpuPlan {
	h, ok := mokka.HostOf(mm, d)
	if !ok {
		return nil
	}
	h.Node = "" // a Kubernetes name; a vm guest has its own hostname
	p := &gpuPlan{doc: GPUHost{Format: "dctwin-gpu-host/v1", Host: h}}
	sockets := 0
	for _, c := range d.Components {
		if c.Kind == "cpu" {
			sockets++
		}
	}
	if sockets > 1 && cpus >= sockets {
		p.doc.NUMANodes = sockets
	}
	if h.Fabric == nil {
		gpus := map[string]bool{}
		for _, g := range h.GPUs {
			gpus[g.Path] = true
		}
		for _, dom := range mm.Domains {
			if dom.Kind != "scale-up" || dom.Technology != "nvlink" || len(nvl.SwitchTrays(dom)) > 0 {
				continue
			}
			for _, mem := range dom.Members {
				if gpus[mem] {
					p.doc.FabricManager = true
				}
			}
		}
	}
	id := identity.New(mm.Seed)
	var unknown []string
	for i, g := range h.GPUs {
		c := componentAt(d, g.Path)
		f, ok := PCIIdentityFor(c)
		if !ok {
			unknown = append(unknown, g.Path)
			continue
		}
		f.Index, f.BusID = g.Index, g.BusID
		if b, err := strconv.ParseUint(g.BusID[5:7], 16, 8); err == nil {
			f.Bus = int(b)
		}
		// the board's serial number as the PCIe DSN capability carries it: identity/v1, stable
		dsn, _ := strconv.ParseUint(strings.ReplaceAll(id.UUID(g.Path+"#dsn", d.Identity.ProfileMajor, g.Index), "-", "")[:16], 16, 64)
		f.DSN = dsn
		if p.doc.NUMANodes > 0 {
			f.NUMANode = i * p.doc.NUMANodes / len(h.GPUs)
		}
		p.doc.PCI = append(p.doc.PCI, f)
	}
	switch {
	case !hasDevice:
		p.doc.PCI = nil
		p.absent = "this QEMU has no " + GPUDevice + " device (build it with scripts/qemu/build.sh): the GPUs are absent from the guest's PCI tree; fw_cfg still describes them"
	case len(unknown) > 0:
		p.absent = "no PCI identity is known for " + strings.Join(unknown, ", ") + " (give the component a pci: block): absent from the guest's PCI tree"
	}
	return p
}

func componentAt(d *model.Device, path string) *model.Component {
	for _, c := range d.Components {
		if c.Path == path {
			return c
		}
	}
	return &model.Component{}
}

// gpuArgs are QEMU's arguments for the plan: NUMA nodes, one expander bridge, root port and GPU
// per function, the 64-bit MMIO window the BARs need, and the fw_cfg files (written to dir).
func gpuArgs(p *gpuPlan, cpus, memMB int, dir string, overrides []byte) ([]string, error) {
	if p == nil {
		return nil, nil
	}
	var a []string
	if n := p.doc.NUMANodes; n > 0 {
		left, cleft := memMB, cpus
		first := 0
		for i := 0; i < n; i++ {
			mem, c := left/(n-i), cleft/(n-i)
			left, cleft = left-mem, cleft-c
			a = append(a, "-object", fmt.Sprintf("memory-backend-ram,id=numamem%d,size=%dM", i, mem),
				"-numa", fmt.Sprintf("node,nodeid=%d,cpus=%d-%d,memdev=numamem%d", i, first, first+c-1, i))
			first += c
		}
	}
	var mmio uint64
	for i, f := range p.doc.PCI {
		pxb := fmt.Sprintf("pxb-pcie,id=gpupxb%d,bus=pcie.0,bus_nr=%d", i, f.Bus-1)
		if f.NUMANode >= 0 {
			pxb += fmt.Sprintf(",numa_node=%d", f.NUMANode)
		}
		a = append(a, "-device", pxb,
			// a Gen5 x16 slot, with no I/O window (a GPU has no I/O BAR)
			"-device", fmt.Sprintf("pcie-root-port,id=gpurp%d,bus=gpupxb%d,chassis=%d,slot=0,x-speed=32,x-width=16,io-reserve=0", i, i, 112+i),
			"-device", fmt.Sprintf("%s,id=gpu%d,bus=gpurp%d,addr=0.0,vendor-id=0x%04x,device-id=0x%04x,subsystem-vendor-id=0x%04x,subsystem-id=0x%04x,class-code=0x%06x,bar0=%d,bar1=%d,bar3=%d,dsn=%d",
				GPUDevice, i, i, f.VendorID, f.DeviceID, f.SubsystemVendorID, f.SubsystemID, f.ClassCode, f.Bar0, f.Bar1, f.Bar3, f.DSN))
		mmio += f.Bar1 + f.Bar3
	}
	if mmio > 0 {
		// OVMF's 64-bit PCI window, in MiB: the BARs twice over, for alignment
		a = append(a, "-fw_cfg", fmt.Sprintf("name=opt/ovmf/X-PciMmio64Mb,string=%d", pow2(2*mmio)>>20))
	}
	gdir := filepath.Join(dir, "gpu")
	if err := os.MkdirAll(gdir, 0o700); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(p.doc, "", "  ")
	if err != nil {
		return nil, err
	}
	hostFile, ovFile := filepath.Join(gdir, "host.json"), filepath.Join(gdir, "overrides.yaml")
	if err := os.WriteFile(hostFile, append(b, '\n'), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(ovFile, overrides, 0o600); err != nil {
		return nil, err
	}
	a = append(a, "-fw_cfg", "name="+FwCfgGPUHost+",file="+hostFile, "-fw_cfg", "name="+FwCfgGPUOverrides+",file="+ovFile)
	return a, nil
}

// gpuConfig is the machine's GPU arguments as the model is now (called from config()).
func (m *machine) gpuConfig() []string {
	var p *gpuPlan
	hasDevice := m.inst.HasDevice(GPUDevice)
	m.a.rt.Engine.Read(func(mm *model.Model) {
		p = planGPUs(mm, mm.DeviceBy[m.path], m.cpus, hasDevice)
	})
	if p == nil {
		m.mu.Lock()
		m.gpu = gpuStatus{} // no bridges for hcaConfig to use
		m.mu.Unlock()
		return nil
	}
	// Mokka's override document for the GPUs as the model holds them at power-on: a GPU a fault
	// has taken off the bus boots lost
	gs, err := mokka.EngineSource{E: m.a.rt.Engine}.GPUs(context.Background(), p.doc.Host)
	if err != nil {
		m.a.rt.Log.Warn("vm: GPU state not read", "device", m.path, "err", err)
	}
	ov := mokka.Overrides(gs)
	m.mu.Lock()
	m.gpu = gpuStatus{modelled: len(p.doc.Host.GPUs), presented: len(p.doc.PCI), numa: p.doc.NUMANodes, absent: p.absent}
	m.mu.Unlock()
	a, err := gpuArgs(p, m.cpus, m.mem, m.dir, ov)
	if err != nil {
		m.a.rt.Log.Warn("vm: GPU fw_cfg not written", "device", m.path, "err", err)
		m.mu.Lock()
		m.gpu.presented = 0
		m.mu.Unlock()
		return nil
	}
	return a
}

// gpuStatus is what a machine's last power-on presented.
type gpuStatus struct {
	modelled, presented, numa int
	absent                    string
}

// gpuReport is the fidelity report's GPU lines.
func (a *Adapter) gpuReport() (lines, isNot []string) {
	have := false
	for _, path := range a.order {
		m := a.machines[path]
		m.mu.Lock()
		g := m.gpu
		m.mu.Unlock()
		if g.modelled == 0 {
			continue
		}
		have = true
		l := fmt.Sprintf("gpu: %s: %d of %d modelled GPUs are %s PCI functions at their model addresses", path, g.presented, g.modelled, GPUDevice)
		if g.numa > 0 {
			l += fmt.Sprintf(", on %d NUMA nodes", g.numa)
		}
		l += "; fw_cfg " + FwCfgGPUHost + " and " + FwCfgGPUOverrides + " describe them"
		if g.absent != "" {
			l += " (" + g.absent + ")"
		}
		lines = append(lines, l)
	}
	if have {
		isNot = append(isNot, "A vm host's GPUs are PCI functions with the product's IDs and a GPU's BAR shape and nothing behind them (QEMU's dctwin-gpu, D92): no NVIDIA driver can drive one, nothing executes, and no memory backs a BAR. What a tenant's nvidia-smi reports is Mokka's mock NVML over the profile the guest renders from fw_cfg (D93), in an image carrying the twin's GPU layer (scripts/gpu-overlay); a fault the model commits while the host runs reaches the guest at its next power-on, not live.")
	}
	return lines, isNot
}
