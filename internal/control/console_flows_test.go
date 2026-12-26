package control

import (
	"os/exec"
	"testing"
)

// TestConsoleFlowsHoldStillWhereTheyCannotKeepUp runs the console's page in its demo mode on a
// browser of the test's making (testdata/flows_test.js): the flow lines move where frames keep up,
// hold still where they do not or where the system asks for reduced motion, and do as the user says.
func TestConsoleFlowsHoldStillWhereTheyCannotKeepUp(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	out, err := exec.Command(node, "testdata/flows_test.js", "../../console").CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}
