package critic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/BudEcosystem/dc-twin/internal/adapter/redfish"
	"github.com/BudEcosystem/dc-twin/internal/schema"
)

func TestExampleCampaignsParse(t *testing.T) {
	for _, f := range []string{"refstack-nightly", "refstack-smoke"} {
		c, err := LoadCampaign("../../examples/campaigns/" + f + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		if c.Spec.Stack == nil || len(c.Spec.Scenarios.Files) == 0 {
			t.Fatalf("%s: %+v", f, c.Spec)
		}
	}
}

func TestCriteria(t *testing.T) {
	base := 100.0
	for _, tc := range []struct {
		c    string
		v    float64
		want bool
	}{{"<=45s", 45, true}, {"<=45s", 45.1, false}, {"==0", 0, true}, {">=0.9", 0.95, true}, {"<=+10%", 110, true}, {"<=+10%", 111, false}, {"<2m", 119, true}} {
		c, err := parseCriterion(tc.c)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.holds(tc.v, &base); got != tc.want {
			t.Errorf("%s holds for %g: %v, want %v", tc.c, tc.v, got, tc.want)
		}
	}
}

// scenarioFile writes a twin-only scenario with the given steps and returns its path.
func scenarioFile(t *testing.T, dir, name, steps string) string {
	t.Helper()
	p := filepath.Join(dir, name+".yaml")
	text := "apiVersion: dc-twin/v1alpha1\nkind: Scenario\nmetadata: { name: " + name + " }\nspec:\n" +
		"  estate: { requires: { clock: virtual } }\n  stack: {}\n  timeout: 1m\n  steps:\n" + steps
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Each cell of a seed runs on an estate of its own (17 — Campaigns): the second scenario does not
// find the tray the first left off.
func TestEachCellStartsOnAFreshEstate(t *testing.T) {
	tmp, dir, out := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	const tray = "a01/compute-tray-01"
	isOn := "'model.select(\"" + tray + "\").all(d, d.power == \"On\")'"
	leaves := scenarioFile(t, dir, "leaves-a-tray-off",
		"    - wait: { for: "+isOn+", within: 2s }\n    - act: { power: ForceOff, select: "+tray+" }\n    - act: { clock: 30s }\n")
	fresh := scenarioFile(t, dir, "wants-the-tray-on", "    - wait: { for: "+isOn+", within: 2s }\n")
	c := &schema.Campaign{Spec: schema.CampaignSpec{
		Estates: []string{virtualEstate(t, dir)}, Adapters: []string{"redfish"},
		Scenarios: schema.CampaignScenarios{Files: []string{leaves, fresh}},
		Seeds:     &schema.CampaignSeeds{Count: 2, From: 1},
	}}
	res, err := RunCampaign(context.Background(), c, CampaignOptions{Out: out})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Cells) != 4 {
		t.Fatalf("2 seeds x 2 scenarios: %+v", res.Cells)
	}
	for _, cell := range res.Cells {
		if cell.Verdict != "passed" {
			t.Errorf("seed %d %s: %s %s", cell.Seed, cell.Scenario, cell.Verdict, cell.Error)
		}
	}
	noneLeft(t, tmp)
}

// An estate that does not come up is a cell not run, for each scenario, and leaves no state behind.
func TestACellThatDoesNotStartLeavesNothing(t *testing.T) {
	tmp, dir := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	c := &schema.Campaign{Spec: schema.CampaignSpec{
		Estates: []string{virtualEstate(t, dir)}, Adapters: []string{"no-such-adapter"},
		Scenarios: schema.CampaignScenarios{Files: []string{
			scenarioFile(t, dir, "one", "    - act: { clock: 1s }\n"), scenarioFile(t, dir, "two", "    - act: { clock: 1s }\n")}},
	}}
	res, err := RunCampaign(context.Background(), c, CampaignOptions{Out: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Cells) != 2 || res.Cells[0].Scenario != "one" || res.Cells[1].Scenario != "two" {
		t.Errorf("one cell for each scenario: %+v", res.Cells)
	}
	for _, cell := range res.Cells {
		if cell.Verdict != "not-run" || cell.Error == "" {
			t.Errorf("%s: %s %q", cell.Scenario, cell.Verdict, cell.Error)
		}
	}
	noneLeft(t, tmp)
}

// virtualEstate is the lab estate on the virtual clock.
func virtualEstate(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile("../../examples/estates/lab-model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "lab-virtual.yaml")
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), "clock: wall", "clock: virtual", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func noneLeft(t *testing.T, tmp string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(tmp, "dctwin-cell-*"))
	if err != nil || len(left) != 0 {
		t.Errorf("state directories left behind: %v %v", left, err)
	}
}
