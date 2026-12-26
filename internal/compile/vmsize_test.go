package compile

import (
	"strings"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/schema"
)

// compileOverrides compiles the Supermicro DPU estate (one x86_64 HGX server and its
// BlueField-3) with its fidelity overrides replaced.
func compileOverrides(t *testing.T, ov ...schema.FidelityOverride) (*Result, error) {
	t.Helper()
	reg, err := Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := LoadEstate("../../examples/estates/supermicro-nico-dpu.yaml")
	if err != nil {
		t.Fatal(err)
	}
	est.Spec.Fidelity.Overrides = ov
	return Compile(est, reg, Options{HostArch: "x86_64"})
}

// D85: a fidelity override sizes the vm guests it selects; the last match that names a size
// wins, a later override that names none keeps it, and a device the overrides leave off vm has
// none. A BlueField below a sized server inherits the size only while it is at vm.
func TestFidelityOverrideSizesVMGuests(t *testing.T) {
	const host, dpu = "b01/server-01", "b01/server-01/bf3-0"
	res, err := compileOverrides(t,
		schema.FidelityOverride{Select: host, Level: "vm", OS: "stack", MemoryMB: 6144, CPUs: 4},
		schema.FidelityOverride{Select: host, Level: "vm", OS: "stack", CPUs: 2}, // names no memory: keeps 6144
		schema.FidelityOverride{Select: dpu, Level: "model"},
	)
	if err != nil {
		t.Fatal(err)
	}
	var sawHost, sawDPU bool
	for _, d := range res.Model.Devices {
		switch {
		case strings.HasSuffix(d.Path, "/"+host):
			sawHost = true
			if d.Fidelity != "vm" || d.VMMemoryMB != 6144 || d.VMCPUs != 2 {
				t.Errorf("%s: %s, %d MB, %d vCPU; want vm, 6144 MB, 2 vCPU", d.Path, d.Fidelity, d.VMMemoryMB, d.VMCPUs)
			}
		case strings.HasSuffix(d.Path, "/"+dpu):
			sawDPU = true
			if d.Fidelity != "model" || d.VMMemoryMB != 0 || d.VMCPUs != 0 {
				t.Errorf("%s: %s, %d MB, %d vCPU; want model and no size", d.Path, d.Fidelity, d.VMMemoryMB, d.VMCPUs)
			}
		case d.VMMemoryMB != 0 || d.VMCPUs != 0:
			t.Errorf("%s, which no override sizes: %d MB, %d vCPU", d.Path, d.VMMemoryMB, d.VMCPUs)
		}
	}
	if !sawHost || !sawDPU {
		t.Fatalf("the estate has no %s or no %s", host, dpu)
	}
}

func TestFidelityOverrideSizeRefused(t *testing.T) {
	for _, c := range []struct {
		ov   schema.FidelityOverride
		want string
	}{
		{schema.FidelityOverride{Select: "b01/server-01", Level: "model", MemoryMB: 4096}, "size vm guests"},
		{schema.FidelityOverride{Select: "b01/server-01", Level: "vm", MemoryMB: 128}, "at least 256"},
		{schema.FidelityOverride{Select: "b01/server-01", Level: "vm", CPUs: -1}, "not negative"},
	} {
		_, err := compileOverrides(t, c.ov)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v; want an error containing %q", c.ov, err, c.want)
		}
	}
}
