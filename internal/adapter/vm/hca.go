package vm

// A `vm` host's InfiniBand channel adapters (D106): one PCI function per InfiniBand port of the
// model, the twin's QEMU device (dctwin-gpu, D92) with a ConnectX identity, so the guest's PCI
// tree has them where a real host has them: port i behind GPU i's expander bridge, as an HGX
// board puts each ConnectX behind the PCIe switch of the GPU it pairs with, which also keeps them
// off pcie.0 (32 slots, which a host's NVMe root ports, NICs and GPU bridges nearly fill). What each port is on the fabric is handed to the
// guest through fw_cfg at power-on: its GUID, the LID and SM LID the fabric's subnet manager gave
// it (the ufm adapter's table), whether its link is up, its rate. A stand-in mlx5 driver in the
// guest (scripts/gpu-overlay/mlx5-stub) registers each as an RDMA device, mlx5_<n>, so ibstat,
// ibv_devices and /sys/class/infiniband read as a host's. No packet moves through it.

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BudEcosystem/dc-twin/internal/model"
)

// FwCfgIBPorts is the fw_cfg file naming the host's HCA ports, one line each (D106).
const FwCfgIBPorts = "opt/dctwin/ib/ports"

// hcaChassis is the first root port chassis number the HCAs take (NVMe's start at 64, GPUs' at 112).
const hcaChassis = 160

// connectX is a ConnectX generation, by the port speed the model gives.
type connectX struct {
	deviceID uint16
	hcaType  string // the CA type ibstat prints (mlx5's hca_type)
	fw       string
	rate     int // Gb/s of a 4x port
}

var connectXBySpeed = map[string]connectX{
	"800G": {0x1023, "MT4131", "40.45.1200", 800}, // ConnectX-8
	"400G": {0x1021, "MT4129", "28.43.1014", 400}, // ConnectX-7
	"200G": {0x101b, "MT4123", "20.41.1000", 200}, // ConnectX-6
}

// hcaFunc is one HCA port and the function that presents it.
type hcaFunc struct {
	port          string
	guid, sysGUID uint64
	cx            connectX
	lid, smLID    int
	up            bool
}

// planHCAs is a host's InfiniBand ports, in the profile's order, with what the guest is told.
// lidOf is the fabric's LIDs (nil without the ufm adapter: LID 0, as before a subnet manager).
func planHCAs(e interface {
	LinkUp(*model.Port) bool
	PortUp(*model.Port) bool
}, ports []*model.Port, lidOf func(guid string) (int, int, bool)) []hcaFunc {
	var out []hcaFunc
	var sys uint64
	for _, p := range ports {
		if p.Kind != "infiniband" || p.GUID == "" {
			continue
		}
		g, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(p.GUID), "0x"), 16, 64)
		if err != nil {
			continue
		}
		if sys == 0 {
			sys = g // a host's system image GUID is its first port's, as UFM names the system
		}
		cx, ok := connectXBySpeed[strings.ToUpper(p.Speed)]
		if !ok {
			cx = connectXBySpeed["400G"]
		}
		f := hcaFunc{port: p.Name, guid: g, sysGUID: sys, cx: cx}
		// up: the host's end has its cable (its own power is the guest running) and the switch's
		// end is up
		var peer *model.Port
		if p.Link != nil {
			peer = p.Link.Peer(p)
		}
		f.up = peer != nil && e.LinkUp(p) && e.PortUp(peer)
		if lidOf != nil {
			if l, sm, ok := lidOf(p.GUID); ok {
				f.lid, f.smLID = l, sm
			}
		}
		out = append(out, f)
	}
	return out
}

// hcaArgs are QEMU's arguments for the HCAs: a root port and a function each, and the fw_cfg file
// (written to dir). Port i's root port is the second on GPU i's expander bridge (gpuArgs') while
// there is one (gpus of them, which must come first on the command line), else on pcie.0. Under
// a GPU's bridge it takes the bus after the GPU's (0x19 for the GPU at 0x18): firmware numbers a
// bridge's ports in slot order, and the GPUs' buses are 0x10 apart.
func hcaArgs(fs []hcaFunc, dir string, gpus int) ([]string, error) {
	if len(fs) == 0 {
		return nil, nil
	}
	var a []string
	var lines strings.Builder
	lines.WriteString("# dc-twin HCA ports (D106): one line per port, its GUID first\n")
	for i, f := range fs {
		bus := "bus=pcie.0"
		if i < gpus {
			bus = fmt.Sprintf("bus=gpupxb%d,addr=0x1.0", i)
		}
		a = append(a,
			"-device", fmt.Sprintf("pcie-root-port,id=hcarp%d,%s,chassis=%d,slot=0,x-speed=32,x-width=16,io-reserve=0", i, bus, hcaChassis+i),
			"-device", fmt.Sprintf("%s,id=hca%d,bus=hcarp%d,addr=0.0,vendor-id=0x15b3,device-id=0x%04x,subsystem-vendor-id=0x15b3,subsystem-id=0x0041,class-code=0x020700,revision=0x00,bar0=%d,bar1=0,bar3=0,dsn=%d",
				GPUDevice, i, i, f.cx.deviceID, 32<<20, f.guid))
		state, phys := 1, 2 // Down, Polling: a port without its link
		if f.up {
			state, phys = 4, 5 // Active, LinkUp
		}
		fmt.Fprintf(&lines, "guid=0x%016x sys_guid=0x%016x lid=%d sm_lid=%d state=%d phys_state=%d rate=%d hca_type=%s fw=%s port=%s\n",
			f.guid, f.sysGUID, f.lid, f.smLID, state, phys, f.cx.rate, f.cx.hcaType, f.cx.fw, f.port)
	}
	idir := filepath.Join(dir, "ib")
	if err := os.MkdirAll(idir, 0o700); err != nil {
		return nil, err
	}
	file := filepath.Join(idir, "ports")
	if err := os.WriteFile(file, []byte(lines.String()), 0o600); err != nil {
		return nil, err
	}
	return append(a, "-fw_cfg", "name="+FwCfgIBPorts+",file="+file), nil
}

// hcaConfig is the machine's HCA arguments as the model is now (called from config(), after
// gpuConfig, whose expander bridges they use): none when its QEMU lacks the twin's device.
func (m *machine) hcaConfig() []string {
	if !m.inst.HasDevice(GPUDevice) {
		return nil
	}
	var ports []*model.Port
	m.a.rt.Engine.Read(func(mm *model.Model) {
		if d := mm.DeviceBy[m.path]; d != nil {
			ports = append(ports, d.Ports...)
		}
	})
	var lidOf func(string) (int, int, bool)
	if m.a.rt.Peer != nil {
		if u, ok := m.a.rt.Peer("ufm").(interface {
			HCALID(guid string) (int, int, bool)
		}); ok {
			lidOf = u.HCALID
		}
	}
	fs := planHCAs(m.a.rt.Engine, ports, lidOf)
	m.mu.Lock()
	gpus := m.gpu.presented
	m.mu.Unlock()
	a, err := hcaArgs(fs, m.dir, gpus)
	if err != nil {
		m.a.rt.Log.Warn("vm: HCA ports not described", "device", m.path, "err", err)
		return nil
	}
	m.mu.Lock()
	m.hcas = len(fs)
	m.mu.Unlock()
	return a
}

// hcaReport is the fidelity report's InfiniBand HCA lines.
func (a *Adapter) hcaReport() (lines, isNot []string) {
	for _, path := range a.order {
		m := a.machines[path]
		m.mu.Lock()
		n := m.hcas
		m.mu.Unlock()
		if n > 0 {
			lines = append(lines, fmt.Sprintf("hca: %s: %d InfiniBand ports are ConnectX %s PCI functions; fw_cfg %s gives each its GUID, LID, SM LID and link state", path, n, GPUDevice, FwCfgIBPorts))
		}
	}
	if len(lines) > 0 {
		isNot = append(isNot, "A vm host's InfiniBand HCAs are PCI functions with ConnectX IDs and nothing behind them (D106): in an image carrying the twin's layer, a stand-in mlx5_core registers each as an RDMA device mlx5_<n> whose port reports what the fabric's subnet manager gave it, so ibstat, ibstatus and /sys/class/infiniband read as a host's; but no packet moves, no verbs object can be made (ibv_devices lists none: there is no userspace provider), no MAD reaches the subnet manager from the guest, and a link change reaches the guest at its next power-on, not live.")
	}
	return lines, isNot
}
