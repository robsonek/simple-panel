package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const siteUsage = `usage: simple-panel site delete DOMAIN|--first-name DOMAIN [--yes] [--without-backup [--drop-previous-tables]]
       simple-panel site reload DOMAIN

"reload" has the PHP of a site and its programs use the new files, at the end of a
deployment. The user of the site can do that himself, without the domain.

"delete" deletes a site with its files, databases and settings, after a last backup of it.
If that backup fails, nothing is deleted, unless you give --without-backup.
Once that backup is older than backups are kept, all earlier ones of the site
are deleted together with it.
DOMAIN is what the site is called now. If that says nothing, for example because its
settings are damaged, --first-name means the name with which it was created.
It asks for the name of the site again. --yes leaves that out, for scripts.
--drop-previous-tables is only for a site whose restore was cut off and cannot be
undone; without it, the command says where the tables from before the restore are.`

// siteCommand is for what the panel cannot or must not do about a site.
func siteCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 2 && args[0] == "reload" {
		code := 0
		return max(asRootQuietly("site reload", stderr, func() error {
			site, err := siteNamed(args[1])
			if err == nil {
				code = newReloadClient(*site).report(ctx, stdout, stderr)
			}
			return err
		}), code)
	}
	if len(args) < 2 || args[0] != "delete" {
		fmt.Fprintln(stderr, siteUsage)
		return 2
	}
	flags := flag.NewFlagSet("simple-panel site delete", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, siteUsage) }
	var o operations.DeleteOptions
	sure := flags.Bool("yes", false, "")
	flags.BoolVar(&o.WithoutBackup, "without-backup", false, "")
	flags.BoolVar(&o.DropPreviousTables, "drop-previous-tables", false, "")
	args = args[1:]
	first := len(args) > 1 && args[0] == "--first-name"
	if first {
		args = args[1:]
	}
	domain, err := ident.ParseDomain(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel site delete: %v\n%s\n", err, siteUsage)
		return 2
	}
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if flags.NArg() > 0 || o.DropPreviousTables && !o.WithoutBackup {
		fmt.Fprintln(stderr, siteUsage)
		return 2
	}
	return asRoot(ctx, "site delete", stderr, func(ctx context.Context) error {
		a := operations.New(sysrun.Exec{})
		site := domain
		if first {
			// Its page and its backups say what it is called now, so the question does as well.
			if now, err := ident.ParseDomain(a.Called(site)); err == nil {
				domain = now
			}
		} else if site, err = a.SiteCalled(domain); err != nil {
			return reason(err)
		}
		if !*sure {
			if err := confirmDeletion(ctx, domain, o, openTerminal); err != nil {
				return err
			}
		}
		if err := a.DeleteSite(ctx, site, o, printTo(stdout)); err != nil {
			return reason(err)
		}
		setup.Audit(ctx, sysrun.Exec{}, stdout, "site.delete", domain.String())
		fmt.Fprintf(stdout, "%s is not on this server any more. If the panel still lists it, delete it there as well.\n", domain)
		return nil
	})
}

// confirmDeletion lets somebody at a terminal enter the name of the site, as the panel does.
func confirmDeletion(ctx context.Context, domain ident.Domain, o operations.DeleteOptions, terminal func() (io.ReadWriteCloser, error)) error {
	tty, err := terminal()
	if err != nil {
		return fmt.Errorf("there is no terminal to ask on whether %s is to be deleted; nothing was deleted. In a script, use --yes", domain)
	}
	defer tty.Close()
	question := fmt.Sprintf("This deletes %s with its files, databases, cron jobs, SSH keys and logs. A last backup is made first.", domain)
	if o.WithoutBackup {
		question = fmt.Sprintf("This deletes %s with its files, databases, cron jobs, SSH keys and logs, WITHOUT a last backup. What is not in an earlier backup is lost for good.", domain)
	}
	question += "\nEnter the name of the site to delete it, or press Ctrl-C to stop."
	_, err = untilStopped(ctx, func() (string, error) {
		return ask(bufio.NewReader(tty), tty, question, func(s string) (string, error) {
			if !strings.EqualFold(strings.TrimSpace(s), domain.String()) {
				return "", errors.New("this is not the name of the site; nothing was deleted yet")
			}
			return "", nil
		})
	})
	return err
}
