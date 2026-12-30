package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestServerCommandReadsItsArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"clock"}, {"user-numbers", "1"}} {
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"server"}, args...), nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: simple-panel server user-numbers") {
			t.Errorf("%q: %d %s", args, code, stderr.String())
		}
	}
	if os.Geteuid() == 0 {
		t.Skip("this would change the server")
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"server", "user-numbers"}, nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "run this as root") {
		t.Errorf("%d %s", code, stderr.String())
	}
}
