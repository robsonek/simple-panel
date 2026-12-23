package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestHook(t *testing.T) {
	var out, errOut strings.Builder
	// This machine is not set up, so there is nothing to do.
	if code := run([]string{"hook", "post-dpkg"}, nil, &out, &errOut); code != 0 || out.String()+errOut.String() != "" {
		t.Errorf("exit %d, %q %q", code, out.String(), errOut.String())
	}
	for _, args := range [][]string{{"hook"}, {"hook", "pre-dpkg"}, {"hook", "post-dpkg", "x"}} {
		if code := run(args, nil, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// apt must go on if the hook fails, and if the program is not there: after the
// removal of the package the file stays.
func TestAptRunsTheHook(t *testing.T) {
	data, err := os.ReadFile("../../packaging/99simple-panel-apt")
	if err != nil {
		t.Fatal(err)
	}
	const want = `DPkg::Post-Invoke { "if [ -x /usr/bin/simple-panel ]; then /usr/bin/simple-panel hook post-dpkg || true; fi"; };`
	if !strings.Contains(string(data), "\n"+want+"\n") {
		t.Errorf("%s", data)
	}
	config, err := os.ReadFile("../../packaging/nfpm.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), "dst: /etc/apt/apt.conf.d/99simple-panel\n") {
		t.Error("the package does not ship it")
	}
}
