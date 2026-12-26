package vm

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/substrate/qemu"
)

// TestHGXHostPCIeFits starts (paused, no guest) the QEMU an HGX host with everything a site's
// server has is given: eight GPUs, eight InfiniBand HCAs, its NVMe bays, three NICs and the
// spare root ports of a BlueField that emulates NVMe (as a01 and b01 of NCP's validation site). QEMU
// places every device when it starts, so a machine whose devices do not fit its PCIe topology
// (pcie.0 has 32 slots) fails here as it would at power-on. It needs the twin's patched QEMU
// (DCTWIN_GPU_KVM_QEMU, as TestGPUGuestUnderKVM).
func TestHGXHostPCIeFits(t *testing.T) {
	qbin := os.Getenv("DCTWIN_GPU_KVM_QEMU")
	if qbin == "" {
		t.Skip("DCTWIN_GPU_KVM_QEMU is not set")
	}
	inst, err := qemu.Find("x86_64", qbin, true)
	if err != nil {
		t.Skip(err)
	}
	if !inst.HasDevice(GPUDevice) {
		t.Fatalf("%s has no %s device", inst.Binary, GPUDevice)
	}
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	// another estate's host may be named (DCTWIN_PCIE_ESTATE, DCTWIN_PCIE_HOST)
	file, host := "../../../examples/estates/supermicro-nico-dpu.yaml", hgxHost
	if f := os.Getenv("DCTWIN_PCIE_ESTATE"); f != "" {
		file, host = f, os.Getenv("DCTWIN_PCIE_HOST")
	}
	est, _, err := compile.LoadEstate(file)
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: "x86_64", AllowTCG: true})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	d := res.Model.DeviceBy[host]
	if d == nil {
		t.Fatalf("no %s in %s", host, file)
	}
	work := t.TempDir()
	run, err := os.MkdirTemp("/tmp", "dctwin-pcie-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(run)
	a := New()
	a.rt = &adapter.Runtime{Engine: eng, StateDir: work, Assets: work, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	p, err := planOf(d)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{a: a, path: d.Path, plan: p, cpus: 4, mem: 2048, dir: filepath.Join(work, "vm"), run: run, inst: inst}
	must(t, os.MkdirAll(m.dir, 0o700))
	m.dpuEmu = true
	must(t, m.planDrives(d)) // the model's NVMe bays, a root port each
	cfg := m.config()
	if m.gpu.presented != 8 || m.hcas != 8 || len(cfg.Drives) < 8 {
		t.Fatalf("the machine presents %d GPUs, %d HCAs and %d drives", m.gpu.presented, m.hcas, len(cfg.Drives))
	}
	for i := 0; i < 3; i++ {
		cfg.NICs = append(cfg.NICs, qemu.NIC{MAC: fmt.Sprintf("02:00:00:00:00:%02x", i), Netdev: "user"})
	}
	t.Logf("qemu: %s", cfg.CommandLine())
	pm, err := qemu.Start(cfg)
	if err != nil {
		t.Fatalf("QEMU did not start: %v\n%s", err, cfg.CommandLine())
	}
	pm.Quit(10 * time.Second)
}
