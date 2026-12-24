package main

import (
	"context"
	"fmt"
	"io"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// runUpdates installs the updates that the agent has recorded under an ID. The agent starts it
// in a service of its own, because the package of the panel restarts the agent.
func runUpdates(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: simple-panel run-updates ID")
		return 2
	}
	return asRoot(ctx, "run-updates", stderr, func(ctx context.Context) error {
		return operations.New(sysrun.Exec{}).RunUpdates(ctx, args[0], func(line string) { fmt.Fprintln(stdout, line) })
	})
}
