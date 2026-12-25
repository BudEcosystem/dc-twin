package vm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/mokka"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

const hgxHost = "site-1/hall-a/b01/server-01"

func compileHGX(t *testing.T) *model.Model {
	t.Helper()
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../../examples/estates/supermicro-nico-dpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: "x86_64", AllowTCG: true})
	if err != nil {
		t.Fatal(err)
	}
	return res.Model
}

func TestPCIIdentityFor(t *testing.T) {
	f, ok := PCIIdentityFor(&model.Component{Model: "NVIDIA H100 80GB HBM3", MemoryMiB: 81559})
	if !ok || f.VendorID != 0x10de || f.DeviceID != 0x2330 || f.SubsystemVendorID != 0x10de || f.SubsystemID != 0x16c1 || f.ClassCode != 0x030200 {
		t.Fatalf("H100: %+v %v", f, ok)
	}
	if f.Bar0 != 16<<20 || f.Bar1 != 128<<30 || f.Bar3 != 32<<20 {
		t.Errorf("H100 BARs %d %d %d", f.Bar0, f.Bar1, f.Bar3)
	}
	if f, _ := PCIIdentityFor(&model.Component{Model: "NVIDIA H200", MemoryMiB: 143771}); f.DeviceID != 0x2335 || f.Bar1 != 256<<30 {
		t.Errorf("H200: %+v", f)
	}
	// the profile's block wins over the table
	f, ok = PCIIdentityFor(&model.Component{Model: "NVIDIA H100 80GB HBM3", PCI: &schema.PCIIdentity{DeviceID: "0x2324", SubsystemID: "0x17a6"}})
	if !ok || f.DeviceID != 0x2324 || f.SubsystemID != 0x17a6 || f.SubsystemVendorID != 0x10de || f.Bar1 != 1<<30 {
		t.Errorf("profile pci: %+v %v", f, ok)
	}
	if _, ok := PCIIdentityFor(&model.Component{Model: "NVIDIA GB300"}); ok {
		t.Error("a product the table does not know has an identity")
	}
	if _, ok := PCIIdentityFor(&model.Component{Model: "x", PCI: &schema.PCIIdentity{DeviceID: "zz"}}); ok {
		t.Error("a malformed device id was accepted")
	}
}

// An HGX H100 server's eight GPUs are eight functions at the addresses the rest of the twin gives
// them, four on each socket's NUMA node, and the guest is told the model's identities.
func TestHGXServerGPUs(t *testing.T) {
	mm := compileHGX(t)
	d := mm.DeviceBy[hgxHost]
	if d == nil || d.ProfileName != "oem-supermicro/sys-821ge-tnhr-bf3" {
		t.Fatalf("estate has no HGX server at %s", hgxHost)
	}
	p := planGPUs(mm, d, 4, true)
	if p == nil || p.absent != "" || len(p.doc.PCI) != 8 || p.doc.NUMANodes != 2 || !p.doc.FabricManager {
		t.Fatalf("plan %+v", p)
	}
	h, _ := mokka.HostOf(mm, d)
	for i, f := range p.doc.PCI {
		if f.BusID != mokka.BusID(i) || f.Bus != 0x18+0x10*i || f.DeviceID != 0x2330 || f.NUMANode != i/4 || f.DSN == 0 {
			t.Errorf("gpu %d: %+v", i, f)
		}
		if p.doc.Host.GPUs[i].UUID != h.GPUs[i].UUID || !strings.HasPrefix(h.GPUs[i].UUID, "GPU-") {
			t.Errorf("gpu %d UUID %s, mokka %s", i, p.doc.Host.GPUs[i].UUID, h.GPUs[i].UUID)
		}
	}
	if p.doc.PCI[0].DSN == p.doc.PCI[1].DSN {
		t.Error("two GPUs share a serial number")
	}

	dir := t.TempDir()
	args, err := gpuArgs(p, 4, 2049, dir, []byte("devices: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(args, " ")
	for _, want := range []string{
		"-object memory-backend-ram,id=numamem0,size=1024M -numa node,nodeid=0,cpus=0-1,memdev=numamem0",
		"-object memory-backend-ram,id=numamem1,size=1025M -numa node,nodeid=1,cpus=2-3,memdev=numamem1",
		"-device pxb-pcie,id=gpupxb0,bus=pcie.0,bus_nr=23,numa_node=0",
		"-device pcie-root-port,id=gpurp0,bus=gpupxb0,chassis=112,slot=0,x-speed=32,x-width=16,io-reserve=0",
		"-device dctwin-gpu,id=gpu0,bus=gpurp0,addr=0.0,vendor-id=0x10de,device-id=0x2330,subsystem-vendor-id=0x10de,subsystem-id=0x16c1,class-code=0x030200,bar0=16777216,bar1=137438953472,bar3=33554432,dsn=",
		"-device pxb-pcie,id=gpupxb7,bus=pcie.0,bus_nr=135,numa_node=1",
		"name=opt/ovmf/X-PciMmio64Mb,string=4194304",
		"name=opt/dctwin/gpu/host,file=" + filepath.Join(dir, "gpu", "host.json"),
		"name=opt/dctwin/gpu/overrides,file=" + filepath.Join(dir, "gpu", "overrides.yaml"),
	} {
		if !strings.Contains(line, want) {
			t.Errorf("args lack %q", want)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "gpu", "host.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc GPUHost
	if err := json.Unmarshal(b, &doc); err != nil || doc.Format != "dctwin-gpu-host/v1" || len(doc.Host.GPUs) != 8 || doc.Host.GPUs[7].BusID != "0000:88:00.0" || doc.Host.UUID != d.Identity.UUID {
		t.Fatalf("host.json %v %+v", err, doc)
	}

	// one vCPU: no NUMA nodes, no numa_node on the bridges
	p1 := planGPUs(mm, d, 1, true)
	args, _ = gpuArgs(p1, 1, 1024, t.TempDir(), nil)
	if line := strings.Join(args, " "); strings.Contains(line, "-numa") || strings.Contains(line, "numa_node") {
		t.Errorf("one vCPU: %s", line)
	}
	// a QEMU without the device: fw_cfg only, and the report says so
	p0 := planGPUs(mm, d, 4, false)
	if len(p0.doc.PCI) != 0 || !strings.Contains(p0.absent, "no dctwin-gpu device") {
		t.Errorf("no device: %+v", p0)
	}
	args, _ = gpuArgs(p0, 4, 2048, t.TempDir(), nil)
	if line := strings.Join(args, " "); strings.Contains(line, GPUDevice) || !strings.Contains(line, FwCfgGPUHost) {
		t.Errorf("no device: %s", line)
	}
	// a host with no NVIDIA accelerator has no plan
	for _, dd := range mm.Devices {
		if dd.IsHost() && dd.Path != hgxHost {
			if _, ok := mokka.HostOf(mm, dd); !ok && planGPUs(mm, dd, 4, true) != nil {
				t.Errorf("%s has a GPU plan", dd.Path)
			}
		}
	}
}

func TestPow2(t *testing.T) {
	for in, want := range map[uint64]uint64{0: 1, 1: 1, 2: 2, 3: 4, 81559 << 20: 128 << 30, 128 << 30: 128 << 30} {
		if got := pow2(in); got != want {
			t.Errorf("pow2(%d) = %d, want %d", in, got, want)
		}
	}
}
