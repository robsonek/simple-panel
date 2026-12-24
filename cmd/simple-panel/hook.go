package main

import (
	"context"
	"fmt"
	"io"
	"time"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	// hookTimeout bounds how long the hook can hold up apt.
	hookTimeout = 30 * time.Second
	// refreshTimeout bounds the restarts, see simple-panel-refresh.service.
	refreshTimeout = 20 * time.Minute
)

// hookCommand runs "hook post-dpkg", which apt calls after dpkg, see
// packaging/99simple-panel-apt, and "hook refresh", which the timer that it arms
// starts. Only a wrong call makes it fail: apt must go on.
func hookCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "post-dpkg" && args[0] != "refresh" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	a := operations.New(sysrun.Exec{})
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
