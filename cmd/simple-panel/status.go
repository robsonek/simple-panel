package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/web"
)

const statusUsage = `usage: simple-panel status [DOMAIN] [--json]

Shows what needs attention on this server, as the dashboard of the panel does, and how the
server and its sites are. With DOMAIN it is about this site alone, and says more about it. The user
of the site can see that himself, without the domain. It changes nothing.

--json prints the same for other programs, such as a monitoring system.

The exit code is 0 if all is well, 1 if something needs attention, and 2 if no problem is known, but
something could not be found out, or if the command was used in a wrong way.`

const (
	// panelStatusLimit is how long the report itself can take. The unit behind the socket of a site has a limit of its own.
	panelStatusLimit = 22 * time.Second
	// rootStatusLimit is how long root waits for it.
	rootStatusLimit = 30 * time.Second
	// siteStatusLimit is how long the user of a site tries to get an answer: others can be before him.
	siteStatusLimit = 45 * time.Second
	siteStatusPause = time.Second
)

// statusArgs reads the arguments: at most one domain, and --json.
func statusArgs(args []string) (domain string, asJSON, ok bool) {
	for _, arg := range args {
		switch {
		case arg == "--json" && !asJSON:
			asJSON = true
		case arg != "" && !strings.HasPrefix(arg, "-") && domain == "":
			domain = arg
		default:
			return "", false, false
		}
	}
	return domain, asJSON, true
}

// statusCommand is run for root, who asks a process with the rights of the panel. Root itself reads no file for this.
func statusCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && isHelp(args[0]) {
		fmt.Fprintln(stdout, statusUsage)
		return 0
	}
	name, asJSON, ok := statusArgs(args)
	if !ok {
		fmt.Fprintln(stderr, statusUsage)
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(stderr, "simple-panel status: run this as root, for example with sudo")
		return 2
	}
	question, err := statusQuestion(name)
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel status: %v\n", err)
		return 2
	}
	uid, gid, err := lookupUser(api.PanelUser)
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel status: %v\n", err)
		return 2
	}
	return rootStatus{run: sysrun.Exec{}, as: sysrun.Cred{UID: uint32(uid), GID: uint32(gid)}}.report(ctx, question, asJSON, stdout, stderr)
}

// statusQuestion is what "panel-status" is asked for root. It does not look for the user of the site, as siteNamed does:
// a site without one is what the panel has to say something about.
func statusQuestion(name string) ([]string, error) {
	if name == "" {
		return []string{"server"}, nil
	}
	domain, err := ident.ParseDomain(name)
	return []string{"site", domain.String()}, err
}

type rootStatus struct {
	run sysrun.Runner
	as  sysrun.Cred
}

func (r rootStatus) report(ctx context.Context, question []string, asJSON bool, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(ctx, rootStatusLimit)
	defer cancel()
	var report status.Report
	res, err := r.run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/simple-panel", Args: append([]string{api.PanelStatus}, question...), As: &r.as})
	if err == nil {
		report, err = readReport([]byte(res.Stdout))
	}
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel status: %v\n", err)
		if exit, ok := errors.AsType[*sysrun.ExitError](err); ok {
			fmt.Fprint(stderr, exit.Stderr)
		}
		about := status.AboutServer
		if len(question) > 1 {
			about = question[1]
		}
		report = status.Nothing(about, "The program that looks at the server has failed.", time.Now())
	}
	if report.About == status.AboutServer {
		addUnits(ctx, r.run, &report)
	}
	return printReport(report, asJSON, stdout, stderr)
}

const webUnit = "simple-panel.service"

const agentUnit = "simple-panel-agent.service"

// addUnits says what systemd knows: whether the web interface runs, about which it cannot warn itself, and whether an
// agent that gives no answer only finishes its work, such as an installation, before an update of the panel.
func addUnits(ctx context.Context, run sysrun.Runner, report *status.Report) {
	addWeb(report, stateOf(ctx, run, webUnit))
	i := slices.IndexFunc(report.Problems, func(p status.Problem) bool { return p.Key == "agent-stopped" })
	if i >= 0 && stateOf(ctx, run, agentUnit) == changing {
		report.Problems = slices.Delete(report.Problems, i, i+1)
		report.Unknown = append(report.Unknown, status.Missing{What: "whether the agent of the panel works", Reason: "It finishes its work before it ends or starts again.", Keys: []string{"agent-stopped"}})
	}
	report.Finish()
}

// changing is what stateOf returns for a unit that ends or starts, besides status.Running, status.Stopped and
// status.NotSure.
const changing = "changing"

func stateOf(ctx context.Context, run sysrun.Runner, unit string) string {
	res, err := run.Run(ctx, sysrun.Cmd{Path: "/usr/bin/systemctl", Args: []string{"show", "--property=ActiveState,SubState", unit}})
	if err != nil {
		return status.NotSure
	}
	lines := strings.Fields(res.Stdout)
	is := func(states ...string) bool {
		return slices.ContainsFunc(states, func(state string) bool { return slices.Contains(lines, "ActiveState="+state) })
	}
	again := slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "SubState=auto-restart") })
	switch {
	case is("active", "reloading"):
		return status.Running
	case is("activating", "deactivating") && !again:
		return changing
	case slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "ActiveState=") }):
		return status.Stopped
	}
	return status.NotSure
}

func addWeb(report *status.Report, state string) {
	switch state {
	case changing:
		state = status.Running
	case status.Stopped:
		report.Problems = slices.Insert(report.Problems, 0, status.Problem{Key: "panel-stopped", Level: status.Danger, Names: []string{webUnit}, Title: "The web interface of the panel does not run",
			Text: "Nobody can use the panel. The sites do not need it. To start it, and to see what is wrong if it fails, run on the server:", Command: "sudo systemctl restart simple-panel.service; sudo systemctl status simple-panel.service"})
	case status.NotSure:
		report.Unknown = append(report.Unknown, status.Missing{What: "whether the web interface of the panel runs", Reason: "systemd does not answer.", Keys: []string{"panel-stopped"}})
	}
	if report.Server != nil {
		report.Server.Web = state
	}
}

// readReport reads what "panel-status" has printed.
func readReport(data []byte) (status.Report, error) {
	var report status.Report
	if err := json.Unmarshal(data, &report); err != nil {
		return report, fmt.Errorf("the answer cannot be read: %w", err)
	}
	if report.Version != status.Version {
		return report, fmt.Errorf("the answer has version %d, and this program knows %d", report.Version, status.Version)
	}
	report.Finish() // whoever has written it
	return report, nil
}

func printReport(report status.Report, asJSON bool, stdout, stderr io.Writer) int {
	if !asJSON {
		report.Print(stdout)
		return report.ExitCode()
	}
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(report); err != nil {
		fmt.Fprintf(stderr, "simple-panel status: %v\n", err)
		return 2
	}
	fmt.Fprint(stdout, status.Plain(text.String()))
	return report.ExitCode()
}

// panelStatus prints a report as JSON. It runs as the user of the panel, for root or for the socket of a site. An
// exit code other than 0 means that there is none.
func panelStatus(ctx context.Context, uid int, args []string, stdout, stderr io.Writer) int {
	return panelStatusFrom(ctx, uid, defaultDB, api.SocketPath, args, stdout, stderr)
}

func panelStatusFrom(ctx context.Context, uid int, path, agentSocket string, args []string, stdout, stderr io.Writer) int {
	about, owner, whole := status.AboutServer, false, false
	var domain ident.Domain
	switch {
	case slices.Equal(args, []string{"server"}):
	case slices.Equal(args, []string{"server", "whole"}): // for whom nobody adds the rest
		whole = true
	case len(args) == 2 && (args[0] == "site" || args[0] == "own"):
		parsed, err := ident.ParseDomain(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", api.PanelStatus, err)
			return 2
		}
		domain, about, owner = parsed, parsed.String(), args[0] == "own"
	default:
		fmt.Fprintf(stderr, "usage: simple-panel %s server [whole] | site DOMAIN | own DOMAIN\n", api.PanelStatus)
		return 2
	}
	if uid == 0 {
		fmt.Fprintf(stderr, "%s: refusing to run as root\n", api.PanelStatus)
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, panelStatusLimit)
	defer cancel()
	log := slog.New(slog.NewTextHandler(stderr, nil))
	report, err := func() (status.Report, error) {
		db, err := store.Look(ctx, path)
		if err != nil {
			return status.Report{}, err
		}
		defer db.Close()
		d := web.Deps{Store: db, Agent: rpc.NewClient(agentSocket), Log: log, Version: version}
		if about == status.AboutServer {
			return web.ServerReport(ctx, d)
		}
		return web.SiteReport(ctx, d, domain, owner)
	}()
	if err != nil {
		log.Error("nothing can be said about how things are", "about", about, "error", err)
		report = status.Nothing(about, noReport(err), time.Now())
	}
	if whole {
		addUnits(ctx, sysrun.Exec{}, &report)
	}
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		log.Error("the answer has not arrived", "error", err)
		return 1
	}
	return 0
}

// noReport says why there is none, without what only the administrator may know.
func noReport(err error) string {
	switch {
	case errors.Is(err, web.ErrNotListed):
		return capitalized(err.Error()) + "."
	case errors.As(err, new(*store.OtherVersionError)):
		return "The database of the panel is that of another version. Usually the panel was just updated and has not started since."
	case errors.Is(err, fs.ErrNotExist):
		return "The panel has no database yet."
	case errors.Is(err, context.DeadlineExceeded):
		return "That took too long."
	}
	return "The database of the panel cannot be read. The reason is in the log of the server."
}

func capitalized(text string) string { return strings.ToUpper(text[:1]) + text[1:] }

// statusClient asks at the socket of a site how the site is.
type statusClient struct {
	socket       string
	about        string // status.AboutServer or a domain
	limit, pause time.Duration
}

func newStatusClient(site siteAccount) statusClient {
	return statusClient{socket: api.StatusSocket(site.user), about: site.domain.String(), limit: siteStatusLimit, pause: siteStatusPause}
}

func (c statusClient) report(ctx context.Context, asJSON bool, stdout, stderr io.Writer) int {
	report, err := c.ask(ctx)
	if err != nil {
		report = status.Nothing(c.about, capitalized(err.Error())+".", time.Now())
	}
	return printReport(report, asJSON, stdout, stderr)
}

var errNoStatus = errors.New("there was no answer. Usually others have asked too often, or the site has used up its processes or its memory. Try it again in a minute")

// ask tries until there is an answer, or until it is certain that there will be none, or until the limit is over. An
// answer that is cut off is none: systemd takes one question at a time and drops the others.
func (c statusClient) ask(ctx context.Context) (status.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	for {
		data, err := c.connect(ctx)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return status.Report{}, errors.New("this site cannot be asked yet. Apply its settings again in the panel")
		case errors.Is(err, fs.ErrPermission):
			return status.Report{}, fmt.Errorf("the socket %s belongs to somebody else. Apply the settings of the site again in the panel", c.socket)
		case err == nil:
			if report, err := readReport(data); err == nil && report.About == c.about {
				return report, nil
			}
		}
		select {
		case <-ctx.Done():
			return status.Report{}, errNoStatus
		case <-time.After(c.pause):
		}
	}
}

func (c statusClient) connect(ctx context.Context) ([]byte, error) {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return nil, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(conn, 4<<20))
	if errors.Is(err, syscall.ECONNRESET) { // systemd has dropped it
		return nil, nil
	}
	return data, err
}
