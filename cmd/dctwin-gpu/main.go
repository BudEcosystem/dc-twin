// Command dctwin-gpu is the twin's GPU layer inside a `vm` host's guest (D93). It runs from a
// tenant image that carries the layer (scripts/gpu-overlay), never on the twin's side:
//
//	dctwin-gpu render [--fw DIR] [--base DIR] [--out DIR] [--fm-log FILE]
//	    reads what the twin handed the guest through fw_cfg (opt/dctwin/gpu/host and
//	    opt/dctwin/gpu/overrides, under DIR, default /sys/firmware/qemu_fw_cfg/by_name), renders
//	    the host's Mokka profile over Mokka's own profile of the same product (BASE/<base>.yaml),
//	    and writes OUT/config.yaml and OUT/overrides.yaml; for an HGX (GPUs in an NVLink domain
//	    of their own), the Fabric Manager's log as a healthy start writes it. Exit 3: no fw_cfg
//	    (not a twin guest, or a QEMU that gives none).
//	dctwin-gpu dcgmi …   (or invoked as dcgmi)
//	    a stand-in for DCGM's CLI, impersonated (D24): `discovery -l` lists the twin's GPUs, and
//	    `diag -r N` passes each healthy one and fails one Mokka is told has failed.
//
// Nothing here runs on a GPU. nvidia-smi in the guest is NVIDIA's own, from Mokka, over Mokka's
// mock NVML with the profile rendered here.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/BudEcosystem/dc-twin/internal/mokka"
)

// fwDefault is where the kernel's qemu_fw_cfg lists fw_cfg files by name; DCTWIN_GPU_FW
// replaces it (a copy of the files, for a test).
var fwDefault = "/sys/firmware/qemu_fw_cfg/by_name"

func init() {
	if d := os.Getenv("DCTWIN_GPU_FW"); d != "" {
		fwDefault = d
	}
}

func main() {
	args := os.Args[1:]
	if filepath.Base(os.Args[0]) == "dcgmi" {
		os.Exit(dcgmi(os.Stdout, args, fwDefault))
	}
	if len(args) == 0 {
		usage()
	}
	switch args[0] {
	case "render":
		os.Exit(render(args[1:]))
	case "dcgmi":
		os.Exit(dcgmi(os.Stdout, args[1:], fwDefault))
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: dctwin-gpu render [--fw DIR] [--base DIR] [--out DIR] [--fm-log FILE] | dctwin-gpu dcgmi …")
	os.Exit(2)
}

// readFw reads one fw_cfg file: <dir>/<name>/raw, as the kernel's qemu_fw_cfg exposes it (or a
// plain file <dir>/<name>, for a copy).
func readFw(dir, name string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(dir, name, "raw"))
	if err != nil {
		b, err = os.ReadFile(filepath.Join(dir, name))
	}
	return b, err
}

func readHost(dir string) (*mokka.GPUHost, error) {
	b, err := readFw(dir, mokka.FwCfgGPUHost)
	if err != nil {
		return nil, err
	}
	var h mokka.GPUHost
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("%s: %w", mokka.FwCfgGPUHost, err)
	}
	if h.Format != "dctwin-gpu-host/v1" {
		return nil, fmt.Errorf("%s: format %q, want dctwin-gpu-host/v1", mokka.FwCfgGPUHost, h.Format)
	}
	return &h, nil
}

func render(args []string) int {
	fs := flag.NewFlagSet("render", flag.ExitOnError)
	fw := fs.String("fw", fwDefault, "the fw_cfg tree")
	base := fs.String("base", "/usr/local/share/dctwin-gpu/profiles", "Mokka's own profiles (<base>.yaml)")
	out := fs.String("out", "/etc/nvml-mock", "where config.yaml and overrides.yaml are written")
	fmLog := fs.String("fm-log", "/var/log/fabricmanager.log", "the Fabric Manager's log (empty: none)")
	_ = fs.Parse(args)
	h, err := readHost(*fw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dctwin-gpu:", err)
		if errors.Is(err, os.ErrNotExist) {
			return 3
		}
		return 1
	}
	if err := renderTo(h, *fw, *base, *out, *fmLog, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "dctwin-gpu:", err)
		return 1
	}
	fmt.Printf("dctwin-gpu: %d GPU(s) of %s rendered to %s\n", len(h.Host.GPUs), h.Host.Path, *out)
	return 0
}

func renderTo(h *mokka.GPUHost, fw, baseDir, out, fmLog string, now time.Time) error {
	if len(h.Host.GPUs) == 0 {
		return fmt.Errorf("the twin describes no GPU")
	}
	name := mokka.BaseFor(h.Host.GPUs[0].Name)
	if name == "" {
		return fmt.Errorf("Mokka has no profile for %q", h.Host.GPUs[0].Name)
	}
	b, err := os.ReadFile(filepath.Join(baseDir, name+".yaml"))
	if err != nil {
		return err
	}
	p, err := mokka.Render(h.Host, name, b)
	if err != nil {
		return err
	}
	ov, err := readFw(fw, mokka.FwCfgGPUOverrides)
	if err != nil {
		ov = mokka.Overrides(nil)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "config.yaml"), p.Config, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "overrides.yaml"), ov, 0o644); err != nil {
		return err
	}
	// the node agent's environment, as the nvml-mock DaemonSet sets it
	env := fmt.Sprintf("GPU_COUNT=%d\nDRIVER_VERSION=%s\n", len(h.Host.GPUs), driverOf(p.Config))
	if err := os.WriteFile(filepath.Join(out, "agent.env"), []byte(env), 0o644); err != nil {
		return err
	}
	notes := "# rendered by dctwin-gpu from the twin's fw_cfg over Mokka's " + name + " profile\n"
	for _, n := range p.Notes {
		notes += "# " + n + "\n"
	}
	_ = os.WriteFile(filepath.Join(out, "dctwin-notes.txt"), []byte(notes), 0o644)
	if fmLog != "" && h.FabricManager {
		if err := os.MkdirAll(filepath.Dir(fmLog), 0o755); err != nil {
			return err
		}
		return os.WriteFile(fmLog, []byte(fabricManagerLog(h, driverOf(p.Config), now)), 0o644)
	}
	return nil
}

func driverOf(config []byte) string {
	var doc struct {
		System struct {
			Driver string `yaml:"driver_version"`
		} `yaml:"system"`
	}
	_ = yaml.Unmarshal(config, &doc)
	return doc.System.Driver
}

// fabricManagerLog is what nv-fabricmanager writes on an HGX baseboard's healthy start: every
// GPU and the baseboard's NVSwitches configured, the fabric routing. Impersonated (D24): no
// Fabric Manager runs; the twin's model has the domain whole.
func fabricManagerLog(h *mokka.GPUHost, driver string, now time.Time) string {
	ts := func(s int) string {
		return now.Add(time.Duration(s) * time.Millisecond).Format("[Jan 02 2006 15:04:05]")
	}
	var b strings.Builder
	l := func(ms int, f string, a ...any) {
		fmt.Fprintf(&b, "%s [INFO] [tid 1012] "+f+"\n", append([]any{ts(ms)}, a...)...)
	}
	l(0, "Fabric Manager version %s is running with the following configuration options", driver)
	l(0, "Logging level = 4")
	l(0, "Logging file name/path = /var/log/fabricmanager.log")
	l(0, "Fabric Mode = 0")
	l(0, "Fabric Mode Restart = 0")
	l(0, "FM Library communication bind interface = 127.0.0.1")
	l(0, "Fabric Manager is running in single node mode")
	l(150, "Connected to 1 node.")
	l(300, "Getting fabric node FM version info")
	l(450, "detected %d GPUs on the baseboard (NVLink domain %s)", len(h.Host.GPUs), h.Host.Path)
	for _, g := range h.Host.GPUs {
		l(500, "GPU %d: %s pci bus id %s uuid %s", g.Index, g.Name, g.NVMLBusID(), g.UUID)
	}
	l(900, "Successfully configured all the available NVSwitches to route GPU NVLink traffic. NVLink Peer-to-Peer support will be enabled once the GPUs are successfully registered with the NVLink fabric.")
	l(1200, "Successfully configured all the available GPUs and NVSwitches to route NVLink traffic.")
	return b.String()
}

// ---------------------------------------------------------------- dcgmi

func dcgmi(w *os.File, args []string, fw string) int {
	h, err := readHost(fw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: Unable to connect to host engine (dctwin-gpu: "+err.Error()+")")
		return 255
	}
	failed := failedGPUs(fw, overridePaths)
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: dcgmi <subsystem> (discovery, diag)")
		return 2
	}
	var out strings.Builder
	rc := dcgmiRun(&out, h, failed, args)
	fmt.Fprint(w, out.String())
	return rc
}

var overridePaths = []string{"/var/lib/nvml-mock/driver/config/overrides.yaml", "/etc/nvml-mock/overrides.yaml"}

// failedGPUs are the GPU indices whose override holds a failure block. The guest's overrides as
// Mokka's tree holds them win over fw_cfg's (a sync may have written them since power-on).
func failedGPUs(fw string, paths []string) map[int]bool {
	var b []byte
	for _, p := range paths {
		if x, err := os.ReadFile(p); err == nil {
			b = x
			break
		}
	}
	if b == nil {
		b, _ = readFw(fw, mokka.FwCfgGPUOverrides)
	}
	var doc struct {
		Devices map[string]struct {
			Failure map[string]any `yaml:"failure"`
		} `yaml:"devices"`
	}
	_ = yaml.Unmarshal(b, &doc)
	out := map[int]bool{}
	for k, v := range doc.Devices {
		var i int
		if _, err := fmt.Sscanf(k, "%d", &i); err == nil && v.Failure != nil {
			out[i] = true
		}
	}
	return out
}

func dcgmiRun(out *strings.Builder, h *mokka.GPUHost, failed map[int]bool, args []string) int {
	hr := "+--------+----------------------------------------------------------------------+\n"
	row := func(id, s string) { fmt.Fprintf(out, "| %-6s | %-68s |\n", id, s) }
	switch args[0] {
	case "discovery":
		fmt.Fprintf(out, "%d GPU%s found.\n", len(h.Host.GPUs), plural(len(h.Host.GPUs)))
		out.WriteString(hr)
		row("GPU ID", "Device Information")
		out.WriteString(hr)
		for _, g := range h.Host.GPUs {
			row(fmt.Sprint(g.Index), "Name: "+g.Name)
			row("", "PCI Bus ID: "+g.NVMLBusID())
			row("", "Device UUID: "+g.UUID)
			out.WriteString(hr)
		}
		out.WriteString("0 NvSwitches found.\n+-----------+\n| Switch ID |\n+-----------+\n+-----------+\n")
		return 0
	case "diag":
		level := "1"
		js := false
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "-r", "--run":
				if i+1 < len(args) {
					level = args[i+1]
					i++
				}
			case "-j", "--json":
				js = true
			}
		}
		tests := []string{"software"}
		switch level {
		case "2", "short":
			tests = append(tests, "pcie", "memory")
		case "3", "long", "4", "xlong":
			tests = append(tests, "pcie", "memory", "diagnostic", "targeted_stress", "targeted_power", "memory_bandwidth")
		}
		bad := false
		type res struct {
			Entity int    `json:"entity_id"`
			Status string `json:"status"`
		}
		var results []map[string]any
		if !js {
			out.WriteString("Successfully ran diagnostic for group.\n")
			fmt.Fprintf(out, "+---------------------------+------------------------------------------------+\n| Diagnostic                | Result                                         |\n+===========================+================================================+\n")
		}
		for _, t := range tests {
			var rs []res
			status := "Pass"
			for _, g := range h.Host.GPUs {
				st := "Pass"
				if failed[g.Index] && t != "software" {
					st, status, bad = "Fail", "Fail", true
				}
				rs = append(rs, res{Entity: g.Index, Status: st})
			}
			results = append(results, map[string]any{"name": t, "results": rs})
			if !js {
				fmt.Fprintf(out, "| %-25s | %-46s |\n", t, status)
				for _, r := range rs {
					if r.Status == "Fail" {
						fmt.Fprintf(out, "| %-25s | GPU%d: Fail - the twin holds this GPU failed       |\n", "", r.Entity)
					}
				}
			}
		}
		if js {
			b, _ := json.MarshalIndent(map[string]any{"DCGM Diagnostic": map[string]any{"test_categories": []any{map[string]any{"category": "Diagnostic", "tests": results}},
				"version": "4.4.1", "impersonated": "dc-twin: no kernel ran on any GPU (D93)"}}, "", "  ")
			out.Write(append(b, '\n'))
		} else {
			out.WriteString("+---------------------------+------------------------------------------------+\n")
		}
		if bad {
			return 226 // DCGM_ST_NVVS_ERROR's exit status, as dcgmi diag returns a failed run's
		}
		return 0
	}
	fmt.Fprintf(out, "dcgmi %s: not stood in for by the twin (discovery and diag are)\n", args[0])
	return 2
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
