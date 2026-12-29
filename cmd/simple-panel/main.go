// Command simple-panel is the hosting control panel.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/redis"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: simple-panel setup [--domain NAME] [--email ADDRESS] [--admin-key KEY] [--admin-user NAME] [--non-interactive]
       simple-panel status [DOMAIN] [--json]
       simple-panel domain NAME
       simple-panel email ADDRESS
       simple-panel ssh confirm
       simple-panel access allow ADDRESS|NETWORK... | --any
       simple-panel access reset | off
       simple-panel user add | reset | delete LOGIN
       simple-panel user list
       simple-panel site delete DOMAIN [--yes] [--without-backup]
       simple-panel site reload DOMAIN
       simple-panel program list DOMAIN
       simple-panel program stop | start | restart DOMAIN NAME
       simple-panel nginx reload
       simple-panel telemetry [allow | block]
       simple-panel notify setup | show | test | off
       simple-panel server clock | swap | mariadb-memory SIZE | overcommit | user-numbers
       simple-panel backup setup | forget-remote | retention | limit | unlock | run | list | restore
       simple-panel serve [--listen unix:PATH|HOST:PORT] [--db PATH] [--agent-socket PATH] [--socket-group NAME]
       simple-panel agent [--socket PATH] [--user NAME]
       simple-panel version

Under systemd, serve and agent use the socket that it passes to them instead.`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run dispatches to a subcommand and returns the process exit code.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || !byAgent[args[0]] {
		if site := siteOfUser(min(os.Getuid(), os.Geteuid())); site != nil {
			return site.ownCommand(context.Background(), args, stdout, stderr)
		}
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if isHelp(args[0]) {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, version)
		return 0
	case "serve":
		return serve(context.Background(), args[1:], stderr)
	case "agent":
		return agent(context.Background(), args[1:], stderr)
	case "setup":
		return setupServer(context.Background(), args[1:], stdout, stderr)
	case "status":
		return statusCommand(context.Background(), args[1:], stdout, stderr)
	case "domain":
		return domainCommand(context.Background(), args[1:], stdout, stderr)
	case "email":
		return emailCommand(context.Background(), args[1:], stdout, stderr)
	case "ssh":
		return sshCommand(context.Background(), args[1:], stdout, stderr)
	case "access":
		return accessCommand(context.Background(), args[1:], stdout, stderr)
	case "user":
		return userCommand(context.Background(), args[1:], stdout, stderr)
	case "site":
		return siteCommand(context.Background(), args[1:], stdout, stderr)
	case "program":
		return programCommand(context.Background(), args[1:], stdout, stderr)
	case "nginx":
		return nginxCommand(context.Background(), args[1:], stdout, stderr)
	case "telemetry":
		return telemetryCommand(context.Background(), args[1:], stdout, stderr)
	case "notify":
		return notifyCommand(context.Background(), args[1:], stdin, stdout, stderr)
	case "server":
		return serverCommand(context.Background(), args[1:], stdout, stderr)
	case "backup":
		return backupCommand(context.Background(), args[1:], stdout, stderr)
	case "panel-copy": // internal, started by a backup
		return panelCopy(context.Background(), min(os.Getuid(), os.Geteuid()), args[1:], stdout, stderr)
	case api.PanelStatus: // internal, started by "status" and by the socket of a site
		return panelStatus(context.Background(), min(os.Getuid(), os.Geteuid()), args[1:], stdout, stderr)
	case notify.Command: // internal, started by its timer and by "notify"
		return notifySend(context.Background(), min(os.Getuid(), os.Geteuid()), args[1:], stdin, stderr)
	case "run-updates": // internal, started by the agent
		return runUpdates(context.Background(), args[1:], stdout, stderr)
	case "guard": // internal, started by simple-panel-guard.service
		return guardCommand(args[1:], stderr)
	case "hook": // internal, started by apt and certbot
		return hookCommand(context.Background(), args[1:], stdout, stderr)
	case "setup-link": // internal, started by package setup
		return setupLink(context.Background(), min(os.Getuid(), os.Geteuid()), args[1:], stdout, stderr)
	case "accounts": // internal, started by package setup
		return accounts(context.Background(), min(os.Getuid(), os.Geteuid()), args[1:], stdout, stderr)
	case "cron-run": // internal, started by the unit of a cron job
		return cronRunCommand(min(os.Getuid(), os.Geteuid()), args[1:], stderr)
	case "audit": // internal, started by package setup
		return audit(context.Background(), min(os.Getuid(), os.Geteuid()), args[1:], stderr)
	case "ask-agent": // internal, started by package setup
		return askAgent(context.Background(), min(os.Getuid(), os.Geteuid()), args[1:], stderr)
	case "fsop": // internal, started by sysrun.SiteFS
		return fsop(min(os.Getuid(), os.Geteuid()), args[1:], stdin, stdout, stderr)
	case redis.Command: // internal, started by the agent
		return redis.Main(min(os.Getuid(), os.Geteuid()), args[1:], stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "simple-panel: unknown command %q\n%s\n", args[0], usage)
		return 2
	}
}
