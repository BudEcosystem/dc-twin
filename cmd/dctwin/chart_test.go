package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The chart keeps the event log below the volume it shares with the twin's other state
// (state.sizeLimit): Kubernetes evicts a pod whose emptyDir is over its limit, and the twin's
// state goes with it. The log may be over --log-max by one segment before its oldest is removed.
func TestChartKeepsTheEventLogBelowItsVolume(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	// render is the twin's --log arguments under these values, or the chart's refusal
	render := func(values string) (args []string, refused string) {
		t.Helper()
		f := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(f, []byte(values), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(helm, "template", "t", "../../charts/dc-twin", "-s", "templates/deployment.yaml", "-f", f).CombinedOutput()
		if err != nil {
			return nil, string(out)
		}
		for _, l := range strings.Split(string(out), "\n") {
			if a, ok := strings.CutPrefix(strings.Trim(strings.TrimSpace(l), `-" `), "log-"); ok {
				args = append(args, a)
			}
		}
		return args, ""
	}
	// bounds are what dctwin up makes of them: a flag's last value, or its default
	bounds := func(args []string) (max, segment int64) {
		t.Helper()
		set := map[string]string{"max": "2G", "segment": "256M"}
		for _, a := range args {
			k, v, _ := strings.Cut(a, "=")
			set[k] = v
		}
		max, err := parseBytes(set["max"])
		if err != nil {
			t.Fatal(err)
		}
		if segment, err = parseBytes(set["segment"]); err != nil {
			t.Fatal(err)
		}
		return max, min(segment, max)
	}
	const gi = 1 << 30
	for _, c := range []struct {
		values string
		volume int64
		max    int64
	}{
		{"{}", 2 * gi, gi}, // the defaults
		{"state: {sizeLimit: 500Mi}", 500 << 20, 250 << 20},
		{"state: {sizeLimit: 2G}", 2e9, 1e9}, // a Kubernetes G is 10^9, dctwin's is 2^30
		{"state: {sizeLimit: 0.5Gi}", gi / 2, gi / 4},
		{"state: {sizeLimit: 2147483648}", 2 * gi, gi},
		{"state: {sizeLimit: 1e9}", 1e9, 5e8},
		{"state: {sizeLimit: 100Gi}", 100 * gi, 2 * gi},
	} {
		args, refused := render(c.values)
		if refused != "" {
			t.Errorf("%s: %s", c.values, refused)
			continue
		}
		max, segment := bounds(args)
		if max != c.max || max+segment > c.volume*3/5 {
			t.Errorf("%s: a log of %d and a segment of %d in a volume of %d, want a log of %d and two fifths of the volume free", c.values, max, segment, c.volume, c.max)
		}
	}
	// a volume without a limit leaves the log dctwin's own
	for _, v := range []string{"state: {sizeLimit: null}", "state: {sizeLimit: 0}"} {
		if args, refused := render(v); refused != "" || len(args) > 0 {
			t.Errorf("%s: %v %s", v, args, refused)
		}
	}
	// the user's own come last, so they win
	if max, segment := bounds(first(render("extraArgs: [--log-max=300M, --log-segment=30M]"))); max != 300<<20 || segment != 30<<20 {
		t.Errorf("the user's --log-max and --log-segment do not win: %d, %d", max, segment)
	}
	// a slip in the unit is refused by name
	for _, v := range []string{"state: {sizeLimit: 2}", "state: {sizeLimit: 2GB}", "state: {sizeLimit: lots}"} {
		if _, refused := render(v); !strings.Contains(refused, "state.sizeLimit") {
			t.Errorf("%s: not refused: %q", v, refused)
		}
	}
}

func first(args []string, _ string) []string { return args }
