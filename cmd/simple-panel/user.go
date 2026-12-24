package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const userUsage = `usage: simple-panel user reset LOGIN

Prints a link with which the owner of the panel account LOGIN chooses a new
password and sets up the authenticator app again.`

func userCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "reset" || args[1] == "" {
		fmt.Fprintln(stderr, userUsage)
		return 2
	}
	return asRoot(ctx, "user reset", stderr, func(ctx context.Context) error {
		return setup.New(sysrun.Exec{}, stdout).ResetUser(ctx, args[1])
	})
}

// setupLink prints the secret part of a link: for the account that is named, or
// with --first for a new account, but nothing if there is one already. Package
// setup runs it as the user of the panel, because files that root creates next to
// the database would keep the panel out.
func setupLink(ctx context.Context, uid int, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("simple-panel setup-link", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("db", defaultDB, "use the database at `path`")
	first := flags.Bool("first", false, "for the first account")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *first != (flags.NArg() == 0) || flags.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: simple-panel setup-link --first | LOGIN")
		return 2
	}
	if uid == 0 {
		fmt.Fprintln(stderr, "setup-link: refusing to run as root")
		return 1
	}
	token, err := createLink(ctx, *path, flags.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, token)
	return 0
}

func createLink(ctx context.Context, path, login string) (string, error) {
	db, err := store.Open(path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	if login == "" {
		if known, err := db.HasUsers(ctx); known || err != nil {
			return "", err
		}
	}
	token, err := auth.New(db, time.Now, rand.Reader).CreateSetupToken(ctx, login)
	if err != nil {
		return "", err
	}
	target := login
	if target == "" {
		target = "a new account"
	}
	return token, appendAudit(ctx, db, "account.link", target)
}

// audit adds an entry to the audit log of the panel: ACTION TARGET. Like setupLink it is
// for package setup, for what root does on the server, and does not run as root.
func audit(ctx context.Context, uid int, args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("simple-panel audit", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("db", defaultDB, "use the database at `path`")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 2 || flags.Arg(0) == "" {
		fmt.Fprintln(stderr, "usage: simple-panel audit ACTION TARGET")
		return 2
	}
	if uid == 0 {
		fmt.Fprintln(stderr, "audit: refusing to run as root")
		return 1
	}
	db, err := store.Open(*path)
	if err == nil {
		defer db.Close()
		err = appendAudit(ctx, db, flags.Arg(0), flags.Arg(1))
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// appendAudit records something that root has done on the server.
func appendAudit(ctx context.Context, db *store.Store, action, target string) error {
	return db.AppendAudit(ctx, store.AuditEntry{At: time.Now(), Actor: "root", Action: action, Target: target, Result: "ok"})
}
