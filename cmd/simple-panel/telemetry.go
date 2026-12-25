package main

import (
	"context"
	"fmt"
	"io"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const telemetryUsage = `usage: simple-panel telemetry          says how it is
       simple-panel telemetry allow    lets PHP report its version
       simple-panel telemetry block    keeps these reports on this server, as the setup does

At every start, PHP of packages.sury.org sends its version to the author of these
packages, in a small, encrypted DNS query. The answer can bring a warning about a
security hole, which PHP writes to the system log. The panel leaves it to you
whether it may, and prevents it until then with one line in /etc/hosts.`

func telemetryCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	a, p := operations.New(sysrun.Exec{}), printTo(stdout)
	name, action := "telemetry", ""
	do := func(ctx context.Context) error { return a.ShowTelemetry(ctx, p) }
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "allow":
		action = "telemetry.allow"
		do = func(ctx context.Context) error { return a.AllowTelemetry(ctx, p) }
	case len(args) == 1 && args[0] == "block":
		action = "telemetry.block"
		do = func(ctx context.Context) error { return a.BlockTelemetry(ctx, p) }
	default:
		fmt.Fprintln(stderr, telemetryUsage)
		return 2
	}
	if len(args) > 0 {
		name += " " + args[0]
	}
	return asRoot(ctx, name, stderr, func(ctx context.Context) error {
		if err := do(ctx); err != nil || action == "" {
			return err
		}
		setup.Audit(ctx, sysrun.Exec{}, stdout, action, "")
		return nil
	})
}
