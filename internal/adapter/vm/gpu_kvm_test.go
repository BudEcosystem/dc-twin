package vm

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/adapter"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/model"
	"github.com/BudEcosystem/dc-twin/internal/mokka"
	"github.com/BudEcosystem/dc-twin/internal/substrate/qemu"
)

// TestGPUGuestUnderKVM boots the HGX server's machine as the adapter derives it (m.config(): its
// SMBIOS, its eight dctwin-gpu functions behind their expander bridges, its NUMA nodes, the GPU
// fw_cfg files) with an Ubuntu 24.04 cloud image as its disk, installs the GPU layer's bundle
// (scripts/gpu-overlay/stage.sh) on first boot from a cloud-init seed, and reads back what the
// guest sees: lspci, the driver binding udev reports, nvidia-smi in the forms NICo's scout and
// NVIDIA's AI Cloud Validation run, and dcgmi. Not a unit test: it needs KVM, the patched QEMU,
// an image and the bundle, and the guest downloads its kernel's headers, so it is opt-in:
//
//	DCTWIN_GPU_KVM_QEMU=<prefix>/bin  a QEMU built by scripts/qemu/build.sh (with dctwin-gpu)
//	DCTWIN_GPU_KVM_IMAGE=<ubuntu-24.04-server-cloudimg-amd64.img>  (only read: a qcow2 overlay)
//	DCTWIN_GPU_KVM_BUNDLE=<dctwin-gpu-overlay-amd64.tar.gz>
//	DCTWIN_GPU_KVM_KEEP=<dir>  keep the console log and the guest's report there
//
// The machine has no NIC cabled to the twin's fabric here (no netsim): a QEMU user-mode NIC
// stands in for its provisioning port, for the guest's package downloads.
func TestGPUGuestUnderKVM(t *testing.T) {
	qbin, image, bundle := os.Getenv("DCTWIN_GPU_KVM_QEMU"), os.Getenv("DCTWIN_GPU_KVM_IMAGE"), os.Getenv("DCTWIN_GPU_KVM_BUNDLE")
	if qbin == "" || image == "" || bundle == "" {
		t.Skip("DCTWIN_GPU_KVM_QEMU, DCTWIN_GPU_KVM_IMAGE and DCTWIN_GPU_KVM_BUNDLE are not set")
	}
	inst, err := qemu.Find("x86_64", qbin, false)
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
	est, _, err := compile.LoadEstate("../../../examples/estates/supermicro-nico-dpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	res, err := compile.Compile(est, reg, compile.Options{HostArch: "x86_64"})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(res.Model, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	d := res.Model.DeviceBy[hgxHost]
	h, _ := mokka.HostOf(res.Model, d)

	work := t.TempDir()
	run, err := os.MkdirTemp("/tmp", "dctwin-gpu-kvm-")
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
	m := &machine{a: a, path: d.Path, plan: p, cpus: 4, mem: 3072, dir: filepath.Join(work, "vm"), run: run, inst: inst}
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := m.config()
	if m.gpu.presented != 8 || m.gpu.numa != 2 {
		t.Fatalf("the machine presents %+v", m.gpu)
	}

	// its disk: a qcow2 overlay over the image; the seed: a cidata ISO carrying the bundle
	disk := filepath.Join(work, "disk.qcow2")
	qimg := filepath.Join(filepath.Dir(inst.Binary), "qemu-img")
	if out, err := exec.Command(qimg, "create", "-q", "-f", "qcow2", "-b", image, "-F", "qcow2", disk, "20G").CombinedOutput(); err != nil {
		t.Fatalf("qemu-img: %v %s", err, out)
	}
	seed := filepath.Join(work, "seed")
	if err := os.MkdirAll(seed, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(seed, "bundle.tgz"), b, 0o600))
	must(t, os.WriteFile(filepath.Join(seed, "meta-data"), []byte("instance-id: dctwin-gpu-kvm\nlocal-hostname: b01-server-01\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(seed, "user-data"), []byte(guestUserData), 0o600))
	iso := filepath.Join(work, "seed.iso")
	if out, err := exec.Command("genisoimage", "-quiet", "-output", iso, "-volid", "cidata", "-joliet", "-rock", seed).CombinedOutput(); err != nil {
		t.Skipf("genisoimage: %v %s", err, out)
	}
	cfg.Disks = []qemu.Disk{{Path: disk, Format: "qcow2", Serial: "dctwin-gpu-kvm"}}
	cfg.Extra = append(cfg.Extra, "-drive", "file="+iso+",if=none,id=seed,media=cdrom,format=raw,readonly=on", "-device", "ide-cd,drive=seed,bus=ide.0",
		"-netdev", "user,id=up0", "-device", "virtio-net-pci,netdev=up0,romfile=,bus=pcie.0")
	t.Logf("qemu: %s", cfg.CommandLine())
	pm, err := qemu.Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pm.Quit(10 * time.Second)
	if err := pm.Cont(); err != nil {
		t.Fatal(err)
	}

	// the guest's report, between markers on its serial console
	var report string
	deadline := time.Now().Add(20 * time.Minute)
	for time.Now().Before(deadline) {
		c, _ := os.ReadFile(cfg.Console)
		con := strings.ReplaceAll(string(c), "\r", "") // the serial line's CRLF
		if i := strings.Index(con, "\nDCTWIN-GPU-REPORT-BEGIN\n"); i >= 0 {
			if j := strings.Index(con[i:], "\nDCTWIN-GPU-REPORT-END"); j >= 0 {
				report = con[i+1 : i+j]
				break
			}
		}
		time.Sleep(5 * time.Second)
	}
	if keep := os.Getenv("DCTWIN_GPU_KVM_KEEP"); keep != "" {
		_ = os.MkdirAll(keep, 0o755)
		c, _ := os.ReadFile(cfg.Console)
		_ = os.WriteFile(filepath.Join(keep, "console.log"), c, 0o644)
		_ = os.WriteFile(filepath.Join(keep, "report.txt"), []byte(report), 0o644)
		_ = os.WriteFile(filepath.Join(keep, "commandline.txt"), []byte(cfg.CommandLine()+"\n"), 0o644)
	}
	if report == "" {
		t.Fatal("no report from the guest within 20 minutes")
	}
	sec := sections(report)

	// lspci -d 10de: -nn: eight 3D controllers with H100 SXM5's IDs at the model's addresses
	var bdfs []string
	for _, l := range lines(sec["lspci"]) {
		if strings.Contains(l, "3D controller [0302]") && strings.Contains(l, "[10de:2330]") {
			bdfs = append(bdfs, strings.Fields(l)[0])
		}
	}
	if len(bdfs) != 8 {
		t.Errorf("lspci -d 10de: lists %d H100s:\n%s", len(bdfs), sec["lspci"])
	}
	for i, g := range h.GPUs {
		if i < len(bdfs) && "0000:"+bdfs[i] != g.BusID {
			t.Errorf("GPU %d at %s, the model's %s", i, bdfs[i], g.BusID)
		}
	}
	if !strings.Contains(sec["lspci-v"], "Subsystem: NVIDIA Corporation") && !strings.Contains(sec["lspci-v"], "Subsystem: NVIDIA Corporation Device 16c1") {
		t.Errorf("lspci -v: no NVIDIA subsystem:\n%s", sec["lspci-v"])
	}
	for _, want := range []string{"Kernel driver in use: nvidia", "[size=128G]", "Device Serial Number"} {
		if !strings.Contains(sec["lspci-v"], want) {
			t.Errorf("lspci -vv lacks %q", want)
		}
	}
	// what scout's udev gate counts: vendor 0x10de, driver nvidia
	if got := strings.TrimSpace(sec["udev-nvidia"]); got != "8" {
		t.Errorf("devices with vendor 0x10de and driver nvidia: %q", got)
	}
	if got := strings.Fields(sec["numa"]); strings.Join(got, " ") != "0 0 0 0 1 1 1 1" {
		t.Errorf("numa_node of the GPUs: %v", got)
	}
	// nvidia-smi -L lists the model's eight UUIDs
	smiL := lines(sec["smi-L"])
	if len(smiL) != 8 {
		t.Errorf("nvidia-smi -L:\n%s", sec["smi-L"])
	}
	for i, g := range h.GPUs {
		want := fmt.Sprintf("GPU %d: %s (UUID: %s)", i, g.Name, g.UUID)
		if i >= len(smiL) || smiL[i] != want {
			t.Errorf("nvidia-smi -L line %d: want %q", i, want)
		}
	}
	// scout's query: one row per GPU, the model's serial and bus id
	rows := lines(sec["smi-scout"])
	if len(rows) != 8 {
		t.Errorf("scout's query:\n%s", sec["smi-scout"])
	}
	for i, g := range h.GPUs {
		if i < len(rows) && (!strings.Contains(rows[i], ", "+g.Serial+", ") || !strings.Contains(rows[i], g.NVMLBusID())) {
			t.Errorf("scout row %d %q lacks %s / %s", i, rows[i], g.Serial, g.NVMLBusID())
		}
	}
	// ACV: BMAAS08-01's count, the driver, the default table, NVLink all active
	if strings.TrimSpace(sec["acv-count"]) != "8" || !regexp.MustCompile(`^\d+\.\d+`).MatchString(strings.TrimSpace(sec["acv-driver"])) {
		t.Errorf("ACV count %q driver %q", sec["acv-count"], sec["acv-driver"])
	}
	if !strings.Contains(sec["smi"], "NVIDIA-SMI") || !strings.Contains(sec["smi"], "CUDA Version:") {
		t.Errorf("nvidia-smi:\n%s", sec["smi"])
	}
	if n := len(regexp.MustCompile(`(?m)^GPU \d+:`).FindAllString(sec["nvlink"], -1)); n != 8 || strings.Contains(strings.ToLower(sec["nvlink"]), "inactive") {
		t.Errorf("nvidia-smi nvlink -s: %d GPUs\n%s", n, sec["nvlink"])
	}
	if !strings.Contains(sec["topo"], "NV18") {
		t.Errorf("nvidia-smi topo -m:\n%s", sec["topo"])
	}
	if !strings.HasPrefix(strings.TrimSpace(sec["dcgmi"]), "8 GPUs found.") {
		t.Errorf("dcgmi discovery -l:\n%s", sec["dcgmi"])
	}
	if !strings.Contains(sec["fm"], "Successfully configured all the available GPUs and NVSwitches") {
		t.Errorf("Fabric Manager log:\n%s", sec["fm"])
	}
	// the InfiniBand ports (D106): eight mlx5 CAs under the stand-in, with the ports' GUIDs; the
	// estate cables them to no fabric, so each is Down, Polling, LID 0
	var ib []*model.Port
	for _, p := range d.Ports {
		if p.Kind == "infiniband" {
			ib = append(ib, p)
		}
	}
	if n := strings.Count(sec["ibstat"], "CA 'mlx5_"); n != len(ib) || n == 0 {
		t.Errorf("ibstat: %d mlx5 CAs, the model's %d ports:\n%s", n, len(ib), sec["ibstat"])
	}
	// mlx5_<i> is port i (nic-0 is mlx5_0), as a host numbers its HCAs in PCI order
	for i, p := range ib {
		g := "Port GUID: 0x" + strings.TrimPrefix(strings.ToLower(p.GUID), "0x")
		block := sec["ibstat"]
		if j := strings.Index(block, fmt.Sprintf("CA 'mlx5_%d'", i)); j >= 0 {
			block = block[j:]
			if k := strings.Index(block[1:], "CA '"); k >= 0 {
				block = block[:k+1]
			}
		} else {
			block = ""
		}
		if !strings.Contains(block, g) {
			t.Errorf("ibstat: mlx5_%d is not %s (%s)", i, p.Name, g)
		}
	}
	if !strings.Contains(sec["ibstat"], "CA type: MT4129") || !strings.Contains(sec["ibstat"], "Physical state: Polling") {
		t.Errorf("ibstat:\n%s", sec["ibstat"])
	}
	if got := strings.TrimSpace(sec["ib-driver"]); got != fmt.Sprintf("%d mlx5_core", len(ib)) {
		t.Errorf("drivers of the 15b3 functions: %q", got)
	}
	t.Logf("guest report:\n%s", report)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimRight(l, "\r "); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// sections splits the report's "== name" sections.
func sections(report string) map[string]string {
	out := map[string]string{}
	name := ""
	for _, l := range strings.Split(strings.ReplaceAll(report, "\r", ""), "\n") {
		if n, ok := strings.CutPrefix(l, "== "); ok {
			name = strings.TrimSpace(n)
			continue
		}
		if name != "" {
			out[name] += l + "\n"
		}
	}
	return out
}

// guestUserData installs the bundle from the seed and writes the report to the serial console.
const guestUserData = `#cloud-config
runcmd:
  - |
    exec >/var/log/dctwin-gpu-kvm.log 2>&1
    mkdir -p /mnt/seed /opt/dctwin-gpu-bundle
    mount -o ro /dev/sr0 /mnt/seed || mount -o ro LABEL=cidata /mnt/seed
    tar -C /opt/dctwin-gpu-bundle -xzf /mnt/seed/bundle.tgz
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq pciutils >/dev/null 2>&1 || { apt-get update -qq; DEBIAN_FRONTEND=noninteractive apt-get install -y -qq pciutils; }
    sh /opt/dctwin-gpu-bundle/install.sh /opt/dctwin-gpu-bundle
    modprobe nvidia || true
    systemctl start dctwin-gpu.service dctwin-ib.service
    sleep 5
    {
      echo DCTWIN-GPU-REPORT-BEGIN
      echo "== overlay"; cat /etc/dctwin-gpu-overlay
      echo "== unit"; systemctl is-active dctwin-gpu.service; journalctl -b -u dctwin-gpu.service --no-pager | tail -15
      echo "== fwcfg"; ls /sys/firmware/qemu_fw_cfg/by_name/opt/dctwin/gpu/; lsmod | grep -E 'qemu_fw_cfg|^nvidia'
      echo "== install"; tail -5 /var/log/dctwin-gpu-kvm.log
      echo "== lspci"; lspci -d 10de: -nn
      echo "== lspci-v"; lspci -vv -s 18:00.0
      echo "== udev-nvidia"; for d in /sys/bus/pci/devices/*; do [ "$(cat $d/vendor)" = 0x10de ] && [ "$(basename "$(readlink $d/driver)")" = nvidia ] && echo x; done | wc -l
      echo "== numa"; for d in $(lspci -D -d 10de: | cut -d' ' -f1); do cat /sys/bus/pci/devices/$d/numa_node; done
      echo "== lsmod"; lsmod | grep -E '^nvidia'; cat /sys/module/nvidia/version
      echo "== smi-L"; nvidia-smi -L
      echo "== smi-scout"; nvidia-smi --format=csv,noheader --query-gpu=name,serial,driver_version,vbios_version,inforom.image,memory.total,clocks.applications.gr,pci.bus_id,platform.chassis_serial_number,platform.slot_number,platform.tray_index,platform.host_id,platform.module_id,platform.gpu_fabric_guid
      echo "== acv-count"; nvidia-smi --query-gpu=name --format=csv,noheader | wc -l
      echo "== acv-driver"; nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -1
      echo "== acv-pcie"; nvidia-smi --query-gpu=index,pci.bus_id,pcie.link.gen.current,pcie.link.gen.max,pcie.link.width.current,pcie.link.width.max --format=csv,noheader
      echo "== smi"; nvidia-smi
      echo "== smi-q"; nvidia-smi -q -i 0 | head -40
      echo "== nvlink"; nvidia-smi nvlink -s
      echo "== nvlink-e"; nvidia-smi nvlink -e -i 0 | head -8
      echo "== topo"; nvidia-smi topo -m
      echo "== dcgmi"; dcgmi discovery -l
      echo "== dcgmi-diag"; dcgmi diag -r 2; echo "exit $?"
      echo "== fm"; cat /var/log/fabricmanager.log
      echo "== ib-unit"; journalctl -b -u dctwin-ib.service -o cat --no-pager | tail -4
      echo "== ibstat"; ibstat
      echo "== ib-mods"; lsmod | grep -E '^(mlx5_core|ib_core)'; modinfo -F filename mlx5_core ib_core
      echo "== ib-driver"; for d in $(lspci -D -d 15b3: | cut -d' ' -f1); do basename "$(readlink /sys/bus/pci/devices/$d/driver)"; done | sort | uniq -c
      echo "== dmesg"; dmesg | grep -iE 'nvidia|dc-twin|nouveau|pxb|BAR' | tail -30
      echo DCTWIN-GPU-REPORT-END
    } >/dev/ttyS0 2>&1
`
