package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestServerCommandReadsItsArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"clock", "now"}, {"swap", "4G"}, {"mariadb-memory"}, {"mariadb-memory", "1", "2"}, {"reboot"}, {"overcommit", "1"}, {"user-numbers", "1"}} {
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"server"}, args...), nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: simple-panel server clock") {
			t.Errorf("%q: %d %s", args, code, stderr.String())
		}
	}
	for _, size := range []string{"", "1152", "1.5G", "-1G", "M", "2 G", "2GB", "2T", "99999999M"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"server", "mariadb-memory", size}, nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "for example 1152M or 2G") {
			t.Errorf("%q: %d %s", size, code, stderr.String())
		}
	}
	for text, want := range map[string]int{"1152M": 1152, "896m": 896, "2G": 2048, "1g": 1024, "0M": 0} {
		if got, err := parseMegabytes(text); err != nil || got != want {
			t.Errorf("%s: %d, %v", text, got, err)
		}
	}
	if os.Geteuid() == 0 {
		t.Skip("this would change the server")
	}
	for _, args := range [][]string{{"clock"}, {"swap"}, {"mariadb-memory", "1G"}, {"overcommit"}, {"user-numbers"}} {
		var stdout, stderr bytes.Buffer
		if code := run(append([]string{"server"}, args...), nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "run this as root") {
			t.Errorf("%q: %d %s", args, code, stderr.String())
		}
	}
	for _, name := range []string{"clock", "swap", "mariadb-memory", "overcommit", "user-numbers"} {
		if _, line, _ := strings.Cut(usage, "simple-panel server "); !strings.Contains(strings.SplitN(line, "\n", 2)[0], name) {
			t.Errorf("the usage does not name server %s", name)
		}
	}
}
