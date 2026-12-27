package control

import (
	"os/exec"
	"testing"
)

// TestConsoleFlowsHoldStillWhereTheyCannotKeepUp runs the console's page in its demo mode on a
// browser of the test's making (testdata/flows_test.js): the flow lines move where frames keep up,
// hold still where they do not or where the system asks for reduced motion, and do as the user says.
func TestConsoleFlowsHoldStillWhereTheyCannotKeepUp(t *testing.T) {
	runPage(t, "testdata/flows_test.js")
}

// TestConsoleFloorComesToRestAfterAFlick lets go of the ISO floor while it turns
// (testdata/floor_test.js): it coasts, settles, and the page stops asking for frames.
func TestConsoleFloorComesToRestAfterAFlick(t *testing.T) {
	runPage(t, "testdata/floor_test.js")
}

// runPage runs a script of page tests on the console.
func runPage(t *testing.T, script string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	out, err := exec.Command(node, script, "../../console").CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}
