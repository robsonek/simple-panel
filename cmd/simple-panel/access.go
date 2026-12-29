package main

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const accessUsage = `usage: simple-panel access allow ADDRESS|NETWORK...  only these can reach the panel
       simple-panel access allow --any               everybody can reach its sign-in
       simple-panel access reset                     the server asks for a new password in front of the panel
       simple-panel access off                       it asks for none, only the panel itself does`

func accessCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	s := setup.New(sysrun.Exec{}, stdout)
	switch {
	case slices.Equal(args, []string{"reset"}):
		return asRoot(ctx, "access reset", stderr, alone(s.ResetGate))
	case slices.Equal(args, []string{"off"}):
		return asRoot(ctx, "access off", stderr, alone(s.RemoveGate))
	case len(args) >= 2 && args[0] == "allow":
		networks := args[1:]
		if slices.Equal(networks, []string{"--any"}) {
			networks = nil
		}
		parsed, err := setup.ParseNetworks(networks)
		if err != nil {
			fmt.Fprintf(stderr, "simple-panel access allow: %v\n%s\n", err, accessUsage)
			return 2
		}
		return asRoot(ctx, "access allow", stderr, alone(func(ctx context.Context) error { return s.AllowAccess(ctx, parsed) }))
	}
	fmt.Fprintln(stderr, accessUsage)
	return 2
}
