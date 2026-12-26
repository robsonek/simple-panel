package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// siteReloadLimit is how long site-reload tries in all.
	siteReloadLimit = time.Minute

	// siteReloadPause is as long as the pause that systemd makes after a few calls, so that waiting
	// for the panel leaves room for others.
	siteReloadPause = 2 * time.Second
)

// siteReloadCommand is "simple-panel site-reload", which the script site-reload of a site starts as
// the user of the site. uid is that of the process.
func siteReloadCommand(ctx context.Context, uid int, args []string, stdout, stderr io.Writer) int {
	fail := func(code int, message any) int {
		fmt.Fprintf(stderr, "site-reload: %v\n", message)
		return code
	}
	if len(args) != 0 {
		return fail(2, "usage: site-reload")
	}
	if uid == 0 {
		return fail(1, "this is for the user of a site; root runs: systemctl reload sp-fpm-USER.service")
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return fail(1, err)
	}
	if _, err := ident.ParseSiteUser(u.Username); err != nil {
		return fail(1, u.Username+" is not the user of a site")
	}
	return reloadClient{socket: api.ReloadSocket(u.Username), programs: filepath.Join(api.ProgramDir, u.Username), limit: siteReloadLimit, pause: siteReloadPause}.report(ctx, stdout, stderr)
}

// reloadClient asks systemd at the socket of a site to reload its PHP and restart its programs.
type reloadClient struct {
	socket       string
	programs     string // the directory with the commands of the programs of the site, if it has any
	limit, pause time.Duration
}

func (c reloadClient) report(ctx context.Context, stdout, stderr io.Writer) int {
	if err := c.reload(ctx); err != nil {
		fmt.Fprintf(stderr, "site-reload: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "PHP of this site has been reloaded.")
	if commands, err := filepath.Glob(filepath.Join(c.programs, "*.command")); err == nil && len(commands) > 0 {
		fmt.Fprintln(stdout, "Its programs start again with the new files, each once it has finished what it is doing.")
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
// limit is over.
func (c reloadClient) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	var before error // why the last attempt that got an answer has failed
	for {
		err := c.ask(ctx)
		if before != nil && errors.Is(err, errNoReloadAnswer) {
			return fmt.Errorf("%w (%w)", before, err)
		}
		later, ok := errors.AsType[passing](err)
		if !ok {
			return err
		}
		before = later.error
		select {
		case <-ctx.Done():
			return later.error
		case <-time.After(c.pause):
		}
		if ctx.Err() != nil {
			return later.error
		}
	}
}

func isTimeout(err error) bool {
	timeout, ok := errors.AsType[net.Error](err)
	return ok && timeout.Timeout()
}

// ask makes one attempt. The answer is what reload.service.tmpl has its commands print: the state of
// PHP, what PHP says about its files, what systemctl complains about, and "ok" at the end.
func (c reloadClient) ask(ctx context.Context) error {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", c.socket)
	switch {
	// Nobody listens, or the queue is full. The latter also counts as a timeout, so it comes first.
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.EAGAIN):
		return errTooManyReloads
	case err != nil && (ctx.Err() != nil || isTimeout(err)): // the dialer can be ahead of ctx
		return errNoReloadAnswer
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("this site is disabled or has no PHP, so there is nothing to reload; its page in the panel shows which of both")
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("the socket %s belongs to somebody else; apply the site again in the panel", c.socket)
	case err != nil:
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return err
		}
	}
	// PHP can print hundreds of bytes for each extension that it does not find.
	data, err := io.ReadAll(io.LimitReader(conn, 1<<20))
	if isTimeout(err) {
		return errNoReloadAnswer
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	state, last := lines[0], lines[len(lines)-1]
	switch state {
	case "":
		return errTooManyReloads
	case "active", "reloading":
	case "activating":
		return passing{errors.New("PHP of this site does not start; its log in the panel says why")}
	default:
		return errors.New("PHP of this site is not running, so there is nothing to reload; if the panel is not just restoring the site, apply the site again in the panel")
	}
	if last == "ok" {
		return nil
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
		return fmt.Errorf("PHP cannot read its configuration and goes on with what it has read before: %s; apply the site again in the panel", refused)
	case failed != "":
		return passing{fmt.Errorf("PHP of this site could not be reloaded: %s", failed)}
	}
	return passing{errors.New("PHP was not reloaded, usually because the panel has not finished a change of this site; the page of the site in the panel says what to do")}
}
