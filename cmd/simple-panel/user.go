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
	return auth.New(db, time.Now, rand.Reader).CreateSetupToken(ctx, login)
}
