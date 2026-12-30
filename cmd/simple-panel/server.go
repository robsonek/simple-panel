package main

import (
	"context"
	"fmt"
	"io"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const serverUsage = `usage: simple-panel server user-numbers

This has useradd give new accounts no number that is meant for sites. You can run
it again at any time.`

// serverCommand is for a setting of the server that the panel only recommends.
func serverCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "user-numbers" {
		fmt.Fprintln(stderr, serverUsage)
		return 2
	}
	return asRoot(ctx, "server user-numbers", stderr, alone(func(ctx context.Context) error {
		changed, err := operations.New(sysrun.Exec{}).SetUserNumbers(ctx, printTo(stdout))
		if changed {
			setup.Audit(context.WithoutCancel(ctx), sysrun.Exec{}, stdout, "server.user-numbers", "")
		}
		if err != nil {
			return reason(err)
		}
		if !changed {
			fmt.Fprintln(stdout, "Nothing was changed.")
		}
		return nil
	}))
}
