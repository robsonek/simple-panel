package web

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The browser goes on sending a password of the gate that was changed, and five such requests
// close the panel to its owner.
func TestPagesStopAskingOnceTheGateRefusesThem(t *testing.T) { runScript(t, "gate_test.js") }

func TestTimesAreInTheZoneOfTheBrowser(t *testing.T) { runScript(t, "times_test.js") }

func TestMenusOpenAndClose(t *testing.T) { runScript(t, "menu_test.js") }

// Such requests do not keep the session alive. Whoever reads the log of a broken program must not end up
// at the login because of them.
func TestAPageThatWatchesSomethingStaysOpen(t *testing.T) { runScript(t, "watch_test.js") }

func TestAPartThatDoesNotLoadSaysSo(t *testing.T) { runScript(t, "load_test.js") }

func TestButtonsCopyWhatTheyAreFor(t *testing.T) { runScript(t, "copy_test.js") }

func TestALinkUnfoldsWhatItLeadsTo(t *testing.T) { runScript(t, "fold_test.js") }

func TestWhatIsNotAsUsualStaysUnfolded(t *testing.T) { runScript(t, "loaded_test.js") }

// runScript runs a test of app.js in testdata. The computers of the CI have node.
func runScript(t *testing.T, name string) {
	t.Helper()
	node := programInPath("node")
	if node == "" {
		t.Skip("node is not installed")
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{filepath.Join(here, "testdata", name), filepath.Join(here, "static/app.js")}
	_, err = sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: node, Args: args})
	var exit *sysrun.ExitError
	if errors.As(err, &exit) {
		t.Fatal(exit.Stderr)
	} else if err != nil {
		t.Fatal(err)
	}
}

// programInPath returns where a program of the developer is, or "".
func programInPath(name string) string {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() && filepath.IsAbs(path) {
			return path
		}
	}
	return ""
}
