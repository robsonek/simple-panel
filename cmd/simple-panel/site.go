package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const siteUsage = `usage: simple-panel site delete DOMAIN [--without-backup]

Deletes a site with its files, databases and settings, after a last backup of it.
If that backup fails, nothing is deleted, unless you give --without-backup.`

// siteCommand is for what the panel cannot or must not do about a site.
func siteCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "delete" {
		fmt.Fprintln(stderr, siteUsage)
		return 2
	}
	flags := flag.NewFlagSet("simple-panel site delete", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, siteUsage) }
	withoutBackup := flags.Bool("without-backup", false, "")
	domain, err := ident.ParseDomain(args[1])
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel site delete: %v\n%s\n", err, siteUsage)
		return 2
	}
	if err := flags.Parse(args[2:]); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, siteUsage)
		return 2
	}
	return asRoot(ctx, "site delete", stderr, func(ctx context.Context) error {
		if err := operations.New(sysrun.Exec{}).DeleteSite(ctx, domain, *withoutBackup, printTo(stdout)); err != nil {
			return reason(err)
		}
		fmt.Fprintf(stdout, "%s is not on this server any more. If the panel still lists it, delete it there as well.\n", domain)
		return nil
	})
}
