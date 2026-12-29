package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const userUsage = `usage: simple-panel user add LOGIN
       simple-panel user reset LOGIN
       simple-panel user delete LOGIN
       simple-panel user list

add prints a link with which somebody creates the panel account LOGIN, and reset one with which
the owner of the account chooses a new password and sets up the authenticator app again. Once
that link is used, the passkeys of the account are gone. Every account is a full administrator.
delete also ends the sessions of the account at once.`

func userCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	name, login := "", ""
	if len(args) > 0 {
		name = args[0]
	}
	if len(args) == 2 {
		login = args[1]
	}
	do, known := map[string]func(context.Context, *setup.Setup) error{
		"add":    func(ctx context.Context, s *setup.Setup) error { return s.AddUser(ctx, login) },
		"reset":  func(ctx context.Context, s *setup.Setup) error { return s.ResetUser(ctx, login) },
		"delete": func(ctx context.Context, s *setup.Setup) error { return s.DeleteUser(ctx, login) },
		"list":   func(ctx context.Context, s *setup.Setup) error { return s.ListUsers(ctx) },
	}[name]
	if !known || name == "list" && len(args) != 1 || name != "list" && login == "" {
		fmt.Fprintln(stderr, userUsage)
		return 2
	}
	return asRoot(ctx, "user "+name, stderr, func(ctx context.Context) error {
		return do(ctx, setup.New(sysrun.Exec{}, stdout))
	})
}

// setupLink prints the secret part of a link: for the account that is named, or
// with --new for a new account of that name, or with --first for one whose owner chooses the
// name, but nothing if there is an account already. Package
// setup runs it as the user of the panel, because files that root creates next to
// the database would keep the panel out.
func setupLink(ctx context.Context, uid int, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("simple-panel setup-link", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("db", defaultDB, "use the database at `path`")
	first := flags.Bool("first", false, "for the first account")
	add := flags.Bool("new", false, "for a new account")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *first != (flags.NArg() == 0) || flags.NArg() > 1 || *first && *add {
		fmt.Fprintln(stderr, "usage: simple-panel setup-link --first | [--new] LOGIN")
		return 2
	}
	if uid == 0 {
		fmt.Fprintln(stderr, "setup-link: refusing to run as root")
		return 1
	}
	token, err := createLink(ctx, *path, flags.Arg(0), *add)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, token)
	return 0
}

func createLink(ctx context.Context, path, login string, add bool) (string, error) {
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
	service := auth.New(db, time.Now, rand.Reader)
	create, target := service.CreateSetupToken, login
	switch {
	case add:
		create, target = service.CreateAccountToken, "the new account "+login
	case login == "":
		target = "a new account"
	}
	token, err := create(ctx, login)
	if errors.Is(err, auth.ErrHasAccounts) {
		return "", nil // since the look above
	}
	if err != nil {
		return "", err
	}
	return token, appendAudit(ctx, db, "account.link", target)
}

// accounts lists the accounts of the panel, or deletes one. Like setupLink it is for package
// setup and does not run as root.
func accounts(ctx context.Context, uid int, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("simple-panel accounts", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("db", defaultDB, "use the database at `path`")
	remove := flags.Bool("delete", false, "delete the account LOGIN")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != map[bool]int{true: 1}[*remove] {
		fmt.Fprintln(stderr, "usage: simple-panel accounts [--delete LOGIN]")
		return 2
	}
	if uid == 0 {
		fmt.Fprintln(stderr, "accounts: refusing to run as root")
		return 1
	}
	db, err := store.Open(*path)
	if err == nil {
		defer db.Close()
		service := auth.New(db, time.Now, rand.Reader)
		if *remove {
			err = deleteAccount(ctx, service, flags.Arg(0), stdout)
		} else {
			err = listAccounts(ctx, service, stdout)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func deleteAccount(ctx context.Context, service *auth.Service, login string, stdout io.Writer) error {
	existed, waiting, err := service.DeleteAccount(ctx, login, "root")
	switch {
	case errors.Is(err, auth.ErrLastAccount):
		return errors.New("this is the last account, without which nobody could use the panel. Create another one first: sudo simple-panel user add LOGIN")
	case err != nil:
		return err
	case !existed:
		fmt.Fprintln(stdout, "There was no such account yet. The link to create it no longer works.")
		return nil
	}
	fmt.Fprintln(stdout, "The account is deleted, and its sessions have ended.")
	if waiting > 0 {
		fmt.Fprintf(stdout, "Jobs that it has started and that are not finished yet go on: %d\n", waiting)
	}
	fmt.Fprintln(stdout, "SSH keys, cron jobs and firewall rules that it has added stay. The audit log of the panel names them.")
	fmt.Fprintln(stdout, "If the server asks for a password in front of the panel, its owner knew that, too. For a new one, run: sudo simple-panel access reset")
	fmt.Fprintln(stdout, "Passwords of databases and sites that he has seen go on working until somebody changes them.")
	return nil
}

func listAccounts(ctx context.Context, service *auth.Service, stdout io.Writer) error {
	list, links, err := service.Accounts(ctx)
	if err != nil {
		return err
	}
	const layout = "2006-01-02 15:04 UTC"
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "LOGIN\tCREATED\tSIGNED IN")
	for _, a := range list {
		seen := "no"
		if a.Sessions > 0 {
			seen = "yes, last seen " + a.LastSeen.UTC().Format(layout)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", a.Login, a.CreatedAt.UTC().Format(layout), seen)
	}
	for _, link := range links {
		fmt.Fprintf(w, "%s\tnot yet, the link works until %s\t\n", link.Login, link.ExpiresAt.UTC().Format(layout))
	}
	return w.Flush()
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
