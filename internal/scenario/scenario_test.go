package scenario

import (
	"context"
	"testing"
	"time"

	_ "github.com/BudEcosystem/dc-twin/internal/adapter/redfish"
	"github.com/BudEcosystem/dc-twin/internal/compile"
	"github.com/BudEcosystem/dc-twin/internal/schema"
	"github.com/BudEcosystem/dc-twin/internal/twin"
)

// Every step says how long it took, in the result and in the run's end event.
func TestStepsSayHowLongTheyTook(t *testing.T) {
	reg, err := compile.Registry()
	if err != nil {
		t.Fatal(err)
	}
	est, _, err := compile.LoadEstate("../../examples/estates/lab-model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	est.Spec.Clock = "virtual"
	tw, err := twin.UpEstate(est, "", reg, twin.Options{StateDir: t.TempDir(), Adapters: []string{"redfish"}})
	if err != nil {
		t.Fatal(err)
	}
	defer tw.Down()
	sc := &schema.Scenario{Metadata: schema.Metadata{Name: "took"}, Spec: schema.ScenarioSpec{Timeout: "1m", Steps: []schema.Step{
		{Act: &schema.ActStep{Clock: "5s"}},
		{Wait: &schema.WaitStep{For: "false", Within: "2s"}},
	}}}
	res := Run(context.Background(), tw, sc, Options{})
	if len(res.Steps) != 2 {
		t.Fatalf("steps: %+v", res.Steps)
	}
	for _, st := range res.Steps {
		if _, err := time.ParseDuration(st.Took); err != nil {
			t.Errorf("step %d (%s) took %q", st.Index, st.Kind, st.Took)
		}
	}
	ends := tw.Engine.Events(0, func(e schema.Event) bool { return e.Kind == "run" && e.Data["phase"] == "end" })
	if len(ends) != 1 {
		t.Fatalf("%d end events", len(ends))
	}
	for i, st := range ends[0].Data["steps"].([]any) {
		if got := st.(map[string]any)["took"]; got != res.Steps[i].Took {
			t.Errorf("the end event says step %d took %q, the result %q", i+1, got, res.Steps[i].Took)
		}
	}
}
