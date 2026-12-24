package web

import (
	"os/exec"
	"testing"
)

// The browser goes on sending a password of the gate that was changed, and five such requests
// close the panel to its owner. The computers of the CI have node.
func TestPagesStopAskingOnceTheGateRefusesThem(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if out, err := exec.CommandContext(t.Context(), node, "testdata/gate_test.js", "static/app.js").CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}
