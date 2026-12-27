package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	// hookTimeout bounds how long the hook can hold up apt.
	hookTimeout = 30 * time.Second
	// refreshTimeout bounds the restarts, see simple-panel-refresh.service.
	refreshTimeout = 20 * time.Minute
	// renewedTimeout bounds how long the hook of certbot waits for the agent. The
	// agent finds what it has missed.
	renewedTimeout = 5 * time.Minute
	// forgetTimeout bounds how long a removal of the package waits.
	forgetTimeout = 2 * time.Minute
)

// hookCommand runs "hook post-dpkg", which apt calls after dpkg, see
// packaging/99simple-panel-apt, "hook refresh", which the timer that it arms
// starts, and "hook cert-renewed", which certbot calls after a renewal. The first
// two only fail if the call is wrong: apt must go on. "hook packages DIR" is the opposite: apt
// calls it in an installation from the panel, and installs nothing if it fails.
func hookCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 2 && args[0] == "packages" {
		if err := apt.CheckPlan(os.Stdin, args[1]); err != nil {
			fmt.Fprintln(stderr, "simple-panel:", err)
			return 1
		}
		return 0
	}
	if len(args) == 1 && args[0] == "forget-network" { // by prerm, before the package is removed
		ctx, cancel := context.WithTimeout(ctx, forgetTimeout)
		defer cancel()
		said, err := operations.ForgetNetwork(ctx, sysrun.Exec{})
		if said != "" {
			fmt.Fprintln(stdout, said)
		}
		if err != nil {
			fmt.Fprintln(stderr, "simple-panel:", err)
			return 1
		}
		return 0
	}
	if len(args) != 1 || args[0] != "post-dpkg" && args[0] != "refresh" && args[0] != "cert-renewed" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	a := operations.New(sysrun.Exec{})
	if args[0] == "cert-renewed" {
		ctx, cancel := context.WithTimeout(ctx, renewedTimeout)
		defer cancel()
		if err := a.CertRenewed(ctx, os.Getenv("RENEWED_LINEAGE")); err != nil {
			fmt.Fprintln(stderr, "simple-panel: nginx does not use the renewed certificate yet, the agent tries again within 15 minutes:", err)
			return 1
		}
		return 0
	}
	if args[0] == "post-dpkg" {
		ctx, cancel := context.WithTimeout(ctx, hookTimeout)
		defer cancel()
		if err := a.PostDpkg(ctx); err != nil {
			fmt.Fprintln(stderr, "simple-panel: services that use replaced files are not restarted:", err)
		}
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	a.Refresh(ctx, func(failed bool, message string) {
		// The journal takes the priority from the number.
		priority := 5
		if failed {
			priority = 3
		}
		fmt.Fprintf(stdout, "<%d>%s\n", priority, message)
	})
	return 0
}
