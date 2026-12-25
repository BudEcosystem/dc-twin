package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BudEcosystem/dc-twin/internal/mokka"
)

func host(n int) *mokka.GPUHost {
	h := &mokka.GPUHost{Format: "dctwin-gpu-host/v1", FabricManager: true, Host: mokka.Host{Path: "r/b01/server-01"}}
	for i := 0; i < n; i++ {
		h.Host.GPUs = append(h.Host.GPUs, mokka.GPU{Index: i, Name: "NVIDIA H100 80GB HBM3", UUID: "GPU-0000000" + string(rune('0'+i)),
			Serial: "123456789000" + string(rune('0'+i)), BusID: mokka.BusID(i), MemoryMiB: 81559})
	}
	return h
}

// fwTree writes a fw_cfg tree as the kernel lists it (<name>/raw).
func fwTree(t *testing.T, h *mokka.GPUHost, overrides string) string {
	t.Helper()
	d := t.TempDir()
	b, _ := json.Marshal(h)
	for name, body := range map[string][]byte{mokka.FwCfgGPUHost: b, mokka.FwCfgGPUOverrides: []byte(overrides)} {
		p := filepath.Join(d, name, "raw")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestRender(t *testing.T) {
	h := host(8)
	fw := fwTree(t, h, "devices:\n  \"2\":\n    failure: {mode: fallen_off_bus, xid: {code: 79}}\n")
	out := t.TempDir()
	fm := filepath.Join(out, "log", "fabricmanager.log")
	if err := renderTo(h, fw, "../../internal/mokka/testdata", out, fm, time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	cfg, _ := os.ReadFile(filepath.Join(out, "config.yaml"))
	for _, g := range h.Host.GPUs {
		if !strings.Contains(string(cfg), g.UUID) || !strings.Contains(string(cfg), g.BusID) {
			t.Errorf("config.yaml lacks GPU %d (%s at %s)", g.Index, g.UUID, g.BusID)
		}
	}
	if ov, _ := os.ReadFile(filepath.Join(out, "overrides.yaml")); !strings.Contains(string(ov), "fallen_off_bus") {
		t.Errorf("overrides.yaml: %s", ov)
	}
	if env, _ := os.ReadFile(filepath.Join(out, "agent.env")); string(env) != "GPU_COUNT=8\nDRIVER_VERSION=580.65.06\n" {
		t.Errorf("agent.env %q", env)
	}
	log, err := os.ReadFile(fm)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[Dec 11 2026 09:00:00] [INFO] [tid 1012] Fabric Manager version 580.65.06 is running",
		"GPU 7: NVIDIA H100 80GB HBM3 pci bus id 00000000:88:00.0", "Successfully configured all the available GPUs and NVSwitches to route NVLink traffic."} {
		if !strings.Contains(string(log), want) {
			t.Errorf("FM log lacks %q", want)
		}
	}
	// an NVL rack's tray has no host Fabric Manager
	h.FabricManager = false
	out2 := t.TempDir()
	if err := renderTo(h, fw, "../../internal/mokka/testdata", out2, filepath.Join(out2, "fm.log"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out2, "fm.log")); err == nil {
		t.Error("a Fabric Manager log for a host without one")
	}
	if err := renderTo(&mokka.GPUHost{}, fw, "", out2, "", time.Now()); err == nil {
		t.Error("rendered a host with no GPU")
	}
}

func TestDcgmi(t *testing.T) {
	h := host(8)
	var out strings.Builder
	if rc := dcgmiRun(&out, h, nil, []string{"discovery", "-l"}); rc != 0 || !strings.HasPrefix(out.String(), "8 GPUs found.") ||
		!strings.Contains(out.String(), "PCI Bus ID: 00000000:18:00.0") || !strings.Contains(out.String(), "Device UUID: "+h.Host.GPUs[3].UUID) {
		t.Errorf("discovery rc %d:\n%s", rc, out.String())
	}
	out.Reset()
	if rc := dcgmiRun(&out, h, nil, []string{"diag", "-r", "3"}); rc != 0 || strings.Contains(out.String(), "Fail") || !strings.Contains(out.String(), "targeted_stress") {
		t.Errorf("healthy diag rc %d:\n%s", rc, out.String())
	}
	fw := fwTree(t, h, "devices:\n  \"5\":\n    failure: {mode: fallen_off_bus}\n")
	failed := failedGPUs(fw, nil)
	if !failed[5] || len(failed) != 1 {
		t.Fatalf("failed %v", failed)
	}
	out.Reset()
	if rc := dcgmiRun(&out, h, failed, []string{"diag", "-r", "2", "-j"}); rc != 226 || !strings.Contains(out.String(), `"status": "Fail"`) {
		t.Errorf("failed diag rc %d:\n%s", rc, out.String())
	}
}
