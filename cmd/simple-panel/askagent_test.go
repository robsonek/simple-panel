package main

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

func TestAskAgent(t *testing.T) {
	dir, err := os.MkdirTemp("", "sp") // the path of a socket must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	ask := func(uid int) (int, string) {
		var stderr strings.Builder
		code := askAgent(t.Context(), uid, []string{socket}, &stderr)
		return code, stderr.String()
	}
	if code, text := ask(1000); code != 1 || text == "" {
		t.Errorf("without an agent: %d %q", code, text)
	}
	if runtime.GOOS != "linux" {
		t.Skip("the agent can only tell on Linux who asks")
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := rpc.NewServer(uint32(os.Getuid()), slog.New(slog.DiscardHandler))
	rpc.HandleRead(server, api.OpServerStatus, func(context.Context, struct{}, rpc.Progress) (api.ServerStatus, error) {
		return api.ServerStatus{}, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, ln) }()
	if code, text := ask(1000); code != 0 {
		t.Errorf("with an agent: %d %q", code, text)
	}
	if code, text := ask(0); code != 1 || !strings.Contains(text, "root") {
		t.Errorf("as root: %d %q", code, text)
	}
	cancel()
	<-done
}
