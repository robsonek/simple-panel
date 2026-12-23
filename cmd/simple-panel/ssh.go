package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const sshUsage = `usage: simple-panel ssh confirm

Turns off passwords and logins of root for SSH. Run it with sudo in an SSH
session that you have opened with your key.`

func sshCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if !slices.Equal(args, []string{"confirm"}) {
		fmt.Fprintln(stderr, sshUsage)
		return 2
	}
	return asRoot(ctx, "ssh confirm", stderr, alone(func(ctx context.Context) error {
		return setup.New(sysrun.Exec{}, stdout).ConfirmSSH(ctx, os.Getenv)
	}))
}
