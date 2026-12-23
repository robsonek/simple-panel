package main

import (
	"context"
	"fmt"
	"io"
	"log/syslog"
	"time"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// hookTimeout bounds how long the hook can hold up apt.
const hookTimeout = time.Minute

// hookCommand runs "hook post-dpkg", which apt calls after dpkg, see
// packaging/99simple-panel-apt. Only a wrong call makes it fail: apt must go on.
func hookCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "post-dpkg" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, hookTimeout)
	defer cancel()
	operations.New(sysrun.Exec{}).PostDpkg(ctx, func(message string) {
		// For whoever watches apt, and for the journal.
		fmt.Fprintln(stdout, "simple-panel: "+message)
		journal, err := syslog.New(syslog.LOG_NOTICE|syslog.LOG_DAEMON, "simple-panel-hook")
		if err != nil {
			fmt.Fprintln(stderr, "simple-panel: cannot write to the journal:", err)
			return
		}
		defer journal.Close()
		journal.Notice(message)
	})
	return 0
}
