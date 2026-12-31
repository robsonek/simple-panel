package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const domainUsage = `usage: simple-panel domain NAME

The panel answers at this domain from then on, and still at the address of the
server. If the domain leads to this server, the panel gets a certificate from
Let's Encrypt for it. Run it again to try that again at once.`

func domainCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, domainUsage)
		return 2
	}
	name, err := parsePanelDomain(args[0])
	if err == nil && name == (ident.Domain{}) {
		err = errors.New("a domain name is required")
	}
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel domain: %v\n%s\n", err, domainUsage)
		return 2
	}
	return asRoot(ctx, "domain", stderr, alone(func(ctx context.Context) error {
		return setup.New(sysrun.Exec{}, stdout).SetDomain(ctx, name)
	}))
}
