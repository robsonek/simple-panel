package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const serverUsage = `usage: simple-panel server clock
       simple-panel server swap
       simple-panel server mariadb-memory SIZE
       simple-panel server overcommit
       simple-panel server user-numbers

These change settings of the server that the page Server recommends:

  clock           has a program set the clock by the time of the internet
  swap            makes the file /swapfile with 2 GB, for when the memory is full
  mariadb-memory  gives MariaDB so much memory for its data, for example 1152M or
                  2G, and restarts it: for some seconds, sites have no database
  overcommit      lets Redis write its data to the disk, however much memory it uses
  user-numbers    has useradd give new accounts no number that is meant for sites

You can run each of them again at any time. If one fails or you press Ctrl-C, it
takes back what it has done. Only a program for the clock stays on.`

// serverCommand is for settings of the server that the panel only recommends.
func serverCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var change func(context.Context, *operations.Agent, rpc.Progress) (bool, error)
	name, target := "", ""
	switch {
	case len(args) == 1 && args[0] == "clock":
		name = "clock"
		change = func(ctx context.Context, a *operations.Agent, p rpc.Progress) (bool, error) {
			return a.SetClock(ctx, p)
		}
	case len(args) == 1 && args[0] == "swap":
		name = "swap"
		change = func(ctx context.Context, a *operations.Agent, p rpc.Progress) (bool, error) {
			return a.MakeSwap(ctx, p)
		}
	case len(args) == 2 && args[0] == "mariadb-memory":
		size, err := parseMegabytes(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "simple-panel server mariadb-memory: %v\n", err)
			return 2
		}
		name, target = "mariadb-memory", strconv.Itoa(size)+"M"
		change = func(ctx context.Context, a *operations.Agent, p rpc.Progress) (bool, error) {
			return a.SetDatabaseMemory(ctx, size, p)
		}
	case len(args) == 1 && args[0] == "overcommit":
		name = "overcommit"
		change = func(ctx context.Context, a *operations.Agent, p rpc.Progress) (bool, error) {
			return a.SetOvercommit(ctx, p)
		}
	case len(args) == 1 && args[0] == "user-numbers":
		name = "user-numbers"
		change = func(ctx context.Context, a *operations.Agent, p rpc.Progress) (bool, error) {
			return a.SetUserNumbers(ctx, p)
		}
	default:
		fmt.Fprintln(stderr, serverUsage)
		return 2
	}
	return asRoot(ctx, "server "+name, stderr, alone(func(ctx context.Context) error {
		changed, err := change(ctx, operations.New(sysrun.Exec{}), printTo(stdout))
		if changed {
			setup.Audit(context.WithoutCancel(ctx), sysrun.Exec{}, stdout, "server."+name, target)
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

var megabytesPattern = regexp.MustCompile(`^([0-9]{1,7})([MmGg])$`)

// parseMegabytes reads a size such as 1152M or 2G.
func parseMegabytes(text string) (int, error) {
	m := megabytesPattern.FindStringSubmatch(text)
	if m == nil {
		return 0, errors.New("the size has to be a whole number with M or G, for example 1152M or 2G")
	}
	n, err := strconv.Atoi(m[1])
	if m[2] == "G" || m[2] == "g" {
		n *= 1024
	}
	return n, err
}
