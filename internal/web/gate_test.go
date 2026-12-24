package web

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The browser goes on sending a password of the gate that was changed, and five such requests
// close the panel to its owner. The computers of the CI have node.
func TestPagesStopAskingOnceTheGateRefusesThem(t *testing.T) {
	var node string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(dir, "node")
		if info, err := os.Stat(path); err == nil && !info.IsDir() && filepath.IsAbs(path) {
			node = path
			break
		}
	}
	if node == "" {
		t.Skip("node is not installed")
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{filepath.Join(here, "testdata/gate_test.js"), filepath.Join(here, "static/app.js")}
	_, err = sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: node, Args: args})
	var exit *sysrun.ExitError
	if errors.As(err, &exit) {
		t.Fatal(exit.Stderr)
	} else if err != nil {
		t.Fatal(err)
	}
}
