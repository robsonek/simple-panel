package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// siteReloadLimit is how long "simple-panel site reload" tries in all.
	siteReloadLimit = time.Minute

	// siteReloadPause is as long as the pause that systemd makes after a few calls, so that waiting
	// for the panel leaves room for others.
	siteReloadPause = 2 * time.Second
)

// newReloadClient is for "simple-panel site reload", for the user of a site and for root.
func newReloadClient(site siteAccount) reloadClient {
	paused := func(program ident.ProgramName) bool {
		info, err := os.Stat(api.ProgramPause(site.domain, program.String()))
		return err == nil && info.Size() > 0
	}
	return reloadClient{socket: api.ReloadSocket(site.user), paused: paused, limit: siteReloadLimit, pause: siteReloadPause}
}

// reloadClient asks systemd at the socket of a site to reload its PHP and restart its programs.
type reloadClient struct {
	socket       string
	paused       func(program ident.ProgramName) bool // whether the site has paused it, see programClient
	limit, pause time.Duration
}

func (c reloadClient) report(ctx context.Context, stdout, stderr io.Writer) int {
	programs, err := c.reload(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel site reload: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "PHP of this site has been reloaded.")
	var again, later []string
	for _, program := range programs {
		if c.paused != nil && c.paused(program) {
			later = append(later, program.String())
		} else {
			again = append(again, program.String())
		}
	}
	if len(again) > 0 {
		fmt.Fprintf(stdout, "Programs that start again with the new files, each once it has finished what it is doing: %s.\n", strings.Join(again, ", "))
	}
	if len(later) > 0 {
		fmt.Fprintf(stdout, "Programs that are paused, and start with the new files after \"simple-panel program start\": %s.\n", strings.Join(later, ", "))
	}
	return 0
}

var (
	errTooManyReloads = errors.New("too many requests, or the site has used up its processes; try again in some seconds")
	errNoReloadAnswer = errors.New("no answer in time, so it is not certain whether PHP was reloaded; try again")
)

// passing is the error of an attempt that may succeed a moment later.
type passing struct{ error }

// reload tries until PHP was reloaded, until it is certain that this is not possible, or until the
// limit is over. It returns the programs that start again.
func (c reloadClient) reload(ctx context.Context) ([]ident.ProgramName, error) {
	ctx, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	var before error // why the last attempt that got an answer has failed
	for {
		programs, err := c.ask(ctx)
		if before != nil && errors.Is(err, errNoReloadAnswer) {
			return nil, fmt.Errorf("%w (%w)", before, err)
		}
		later, ok := errors.AsType[passing](err)
		if !ok {
			return programs, err
		}
		before = later.error
		select {
		case <-ctx.Done():
			return nil, later.error
		case <-time.After(c.pause):
		}
		if ctx.Err() != nil {
			return nil, later.error
		}
	}
}

func isTimeout(err error) bool {
	timeout, ok := errors.AsType[net.Error](err)
	return ok && timeout.Timeout()
}

// ask makes one attempt. The answer is what reload.service.tmpl has its commands print: the state of
// PHP, what PHP says about its files, what systemctl complains about, the programs that start again, and "ok" at
// the end.
func (c reloadClient) ask(ctx context.Context) ([]ident.ProgramName, error) {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", c.socket)
	switch {
	// Nobody listens, or the queue is full. The latter also counts as a timeout, so it comes first.
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.EAGAIN):
		return nil, errTooManyReloads
	case err != nil && (ctx.Err() != nil || isTimeout(err)): // the dialer can be ahead of ctx
		return nil, errNoReloadAnswer
	case errors.Is(err, fs.ErrNotExist):
		return nil, errors.New("this site is disabled or has no PHP, so there is nothing to reload; its page in the panel shows which of both")
	case errors.Is(err, fs.ErrPermission):
		return nil, fmt.Errorf("the socket %s belongs to somebody else; apply the settings of the site again in the panel", c.socket)
	case err != nil:
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return nil, err
		}
	}
	// PHP can print hundreds of bytes for each extension that it does not find.
	data, err := io.ReadAll(io.LimitReader(conn, 1<<20))
	if isTimeout(err) {
		return nil, errNoReloadAnswer
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	state, last := lines[0], lines[len(lines)-1]
	switch state {
	case "":
		return nil, errTooManyReloads
	case "active", "reloading":
	case "activating":
		return nil, passing{errors.New("PHP of this site does not start; its log in the panel says why")}
	default:
		return nil, errors.New("PHP of this site is not running, so there is nothing to reload; if the panel is not just restoring the site, apply the settings of the site again in the panel")
	}
	if last == "ok" {
		return programsIn(lines[len(lines)-2]), nil
	}
	// "[25-Dec-2026 16:02:42] NOTICE: configuration file ... test is successful", or lines with ERROR,
	// and maybe warnings of PHP. What systemctl says names the service.
	var refused, failed string
	for _, line := range lines[1:] {
		if _, text, ok := strings.Cut(line, "] ERROR: "); ok {
			refused = cmp.Or(refused, text)
		} else if strings.Contains(line, ".service") && !strings.HasPrefix(line, "[") {
			failed = cmp.Or(failed, line)
		}
	}
	switch {
	case refused != "":
		return nil, fmt.Errorf("PHP cannot read its configuration and goes on with what it has read before: %s; apply the settings of the site again in the panel", refused)
	case failed != "":
		return nil, passing{fmt.Errorf("PHP of this site could not be reloaded: %s", failed)}
	}
	return nil, passing{errors.New("PHP was not reloaded, usually because the panel has not finished a change of this site; the page of the site in the panel says what to do")}
}

// programsIn reads the line with the programs, or returns nothing for another one.
func programsIn(line string) (programs []ident.ProgramName) {
	words := strings.Fields(line)
	if len(words) == 0 || words[0] != api.SiteReloadPrograms {
		return nil
	}
	for _, word := range words[1:] {
		if name, err := ident.ParseProgramName(word); err == nil {
			programs = append(programs, name)
		}
	}
	return programs
}
