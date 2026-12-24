package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// askAgent finds out if the agent answers, with an operation that changes nothing. The
// agent only talks to the user of the panel, so this must run as him.
func askAgent(ctx context.Context, uid int, args []string, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintln(stderr, "usage: simple-panel ask-agent [SOCKET]")
		return 2
	}
	if uid == 0 {
		fmt.Fprintln(stderr, "ask-agent: refusing to run as root")
		return 1
	}
	socket := api.SocketPath
	if len(args) == 1 {
		socket = args[0]
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := rpc.Call[struct{}, api.ServerStatus](ctx, rpc.NewClient(socket), api.OpServerStatus, struct{}{}, nil); err != nil {
		fmt.Fprintf(stderr, "ask-agent: %v\n", err)
		return 1
	}
	return 0
}
