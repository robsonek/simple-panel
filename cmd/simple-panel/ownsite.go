package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/redis"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Two kinds of people run this program on a server: root, and the user of a site, who logs in over SSH, or whose
// PHP, cron jobs and programs do it. What a command is about depends on that. The user of a site never names one:
// it is always his own. Everything runs with the rights of whoever has called it.

// ownUsage is what the user of a site can do.
const ownUsage = `usage: simple-panel site reload
       simple-panel program list
       simple-panel program stop | start | restart NAME
       simple-panel program start --if-paused NAME
       simple-panel status [--json]
       simple-panel version

All of this is about your own site.
  site reload      has PHP and the programs of the site use the new files, at the end of a deployment
  program list     shows the programs that run all the time, and how they are
  program stop     has one finish its work, and pauses it
  program start    starts one that is paused. With --if-paused, for scripts, it is no
                   error if there is nothing to start
  program restart  has one finish its work, and starts it with the present files
  status           shows how the site is, and what needs attention; --json is for other programs.
                   The exit code is 0 if all is well, 1 if something needs attention, and 2 if
                   no problem is known, but something could not be found out`

// byAgent are what the agent and cron start as the user of a site. No person does.
var byAgent = map[string]bool{"cron-run": true, "fsop": true, redis.Command: true}

// siteAccount is a site and its user.
type siteAccount struct {
	domain ident.Domain
	user   string
}

// siteOfUser returns the site whose user this is, or nil for everybody else.
func siteOfUser(uid int) *siteAccount {
	u, err := user.LookupId(strconv.Itoa(uid))
	if uid == 0 || err != nil {
		return nil
	}
	return accountOf(u)
}

func accountOf(u *user.User) *siteAccount {
	if _, err := ident.ParseSiteUser(u.Username); err != nil {
		return nil
	}
	domain, err := ident.ParseDomain(filepath.Base(u.HomeDir))
	if err != nil || ident.DeriveSiteUser(domain).String() != u.Username {
		return nil
	}
	return &siteAccount{domain, u.Username}
}

// siteNamed returns a site of this server for root.
func siteNamed(name string) (*siteAccount, error) {
	domain, err := ident.ParseDomain(name)
	if err != nil {
		return nil, err
	}
	called := domain
	if domain, err = operations.New(sysrun.Exec{}).SiteCalled(called); err != nil {
		return nil, reason(err)
	}
	u, err := user.Lookup(ident.DeriveSiteUser(domain).String())
	if _, unknown := errors.AsType[user.UnknownUserError](err); unknown {
		return nil, fmt.Errorf("there is no site %s on this server", called)
	} else if err != nil {
		return nil, err
	}
	if site := accountOf(u); site != nil {
		return site, nil
	}
	return nil, fmt.Errorf("the user %s is not that of the site %s", u.Username, domain)
}

// ownCommand is run for the user of a site.
func (site siteAccount) ownCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "simple-panel: "+format+"\n%s\n", append(a, ownUsage)...)
		return 2
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, ownUsage)
		return 2
	}
	word, rest := args[0], args[1:]
	does, names := programWord(rest)
	count, about := programWords[does]
	about = about && word == "program"
	switch {
	case isHelp(word):
		fmt.Fprintln(stdout, ownUsage)
		return 0
	case word == "version":
		fmt.Fprintln(stdout, version)
		return 0
	case word == "site" && len(rest) > 0 && rest[0] == "reload":
		if len(rest) > 1 {
			return refuse("this is always about your own site, so it takes no domain")
		}
		return newReloadClient(site).report(ctx, stdout, stderr)
	case word == "status":
		domain, asJSON, ok := statusArgs(rest)
		switch {
		case ok && domain != "":
			return refuse("this is always about your own site, so it takes no domain")
		case !ok:
			fmt.Fprintln(stderr, ownUsage)
			return 2
		}
		return newStatusClient(site).report(ctx, asJSON, stdout, stderr)
	case about && len(names) > 0 && strings.Contains(names[0], "."): // no name of a program has one
		return refuse("this is always about your own site, so it takes no domain")
	case about && len(names) == count:
		return newProgramClient(site, false).run(ctx, does, names, stdout, stderr)
	case word == "program", word == "site" && len(rest) == 0:
		fmt.Fprintln(stderr, ownUsage)
		return 2
	case strings.Contains(usage, "simple-panel "+word+" "):
		return refuse("only the administrator of the server can use %q", strings.Join(args[:min(2, len(args))], " "))
	}
	return refuse("unknown command %q", word)
}

func isHelp(word string) bool {
	return word == "help" || word == "--help" || word == "-help" || word == "-h"
}
