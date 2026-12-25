//go:build linux

package tap

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/engine"
	"github.com/BudEcosystem/dc-twin/internal/nos"
)

// D86: the design is written to stack-inputs/day0 for a fabric whose switches the twin
// configures itself, not only for a factory one: a fabric tool reads the same cabling, expected
// switches and address plan (plan: given) whoever configured the switches, and the substrate
// still reports no factory fabric.
func TestDay0FilesForTwinConfiguredFabric(t *testing.T) {
	est := loadDay0Estate(t, nos.NVUEFRR, "none")
	for i := range est.Spec.Fabrics {
		est.Spec.Fabrics[i].BringUp, est.Spec.Fabrics[i].Factory = "", nil
	}
	m := compileModel(t, est)
	p, err := BuildPlan(m, est, nil, compile.HostArch())
	if err != nil {
		t.Fatal(err)
	}
	if p.Factory() {
		t.Fatal("a fabric with bringUp: twin planned a factory switch")
	}
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(m, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	s := &Substrate{plan: p, eng: eng, stateDir: state}
	if err := s.writeDay0Files(); err != nil {
		t.Fatal(err)
	}
	if s.Factory() {
		t.Error("the substrate reports a factory fabric")
	}
	d := s.Design()
	if d.Plan != "given" || len(d.Switches) == 0 || len(d.Cables) == 0 {
		t.Fatalf("design: plan %q, %d switches, %d cables; want given with switches and cables", d.Plan, len(d.Switches), len(d.Cables))
	}
	dir := filepath.Join(state, "stack-inputs", day0Inputs)
	for _, f := range []string{"cabling.csv", "expected-switches.json", "plan.json", "topology.dot"} {
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || fi.Size() == 0 {
			t.Errorf("stack-inputs/day0/%s: %v", f, err)
		}
	}
}
