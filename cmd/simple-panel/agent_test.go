package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/rpc"
)

func TestAgentUsageErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		args []string
		code int
		want string
	}{
		"unknown flag":   {[]string{"--port", "1"}, 2, "port"},
		"extra argument": {[]string{"now"}, 2, "usage"},
		"no such user":   {[]string{"--user", "no-such-user"}, 1, "no-such-user"},
		"root":           {[]string{"--user", "root"}, 1, "root"},
	} {
		var stderr bytes.Buffer
		args := append([]string{"--socket", filepath.Join(socketDir(t), "s")}, tt.args...)
		if code := agent(t.Context(), args, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%s: exit code %d, stderr %q, want %d and %q", name, code, stderr.String(), tt.code, tt.want)
		}
	}
}

func TestAgentServesUntilStopped(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if me.Uid == "0" {
		t.Skip("the agent does not serve root")
	}
	path := filepath.Join(socketDir(t), "s")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logs, stderr := io.Pipe()
	code := make(chan int, 1)
	go func() {
		code <- agent(ctx, []string{"--socket", path, "--user", me.Username}, stderr)
		stderr.Close()
	}()
	lines := bufio.NewReader(logs)
	if line, err := lines.ReadString('\n'); err != nil || !strings.Contains(line, "listening") {
		t.Fatalf("first log line = %q, %v", line, err)
	}
	go io.Copy(io.Discard, lines)

	_, err = rpc.Call[struct{}, struct{}](t.Context(), rpc.NewClient(path), "none", struct{}{}, nil)
	var reported *rpc.Error
	if got := errors.As(err, &reported) && reported.Code == rpc.CodeUnknownOp; got != (runtime.GOOS == "linux") {
		t.Errorf("Call = %v; only Linux can tell who connects", err)
	}
	cancel()
	if c := <-code; c != 0 {
		t.Errorf("exit code = %d, want 0", c)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket was left behind: %v", err)
	}
}
