package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/robsonek/simple-panel/internal/docs"
)

// fullPage is all that the panel can say without its database, and has nothing about this server
// that a stranger may not know.
const fullPage = `<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>The disk is full</title>
<h1>The disk of the server is full</h1>
<p>The panel cannot start without some free space. The sites have services of their own, but they may not be able to store anything either.</p>
<p>Free some space over SSH. This deletes the backups on the server that are older than 7 days, and says how much room that has made. The remote place keeps what it has. If the disk also has the backups of a lost server that this one has taken over, the command counts for those too, so take a number that is large enough for them:</p>
<pre>sudo simple-panel backup retention --days 7 --only local</pre>
<p>This shows what needs the space:</p>
<pre>sudo du -xh --max-depth=1 /var/www /var/backups /var/log /var/lib/mysql /var/lib | sort -h | tail -n 20</pre>
<p>The panel starts by itself within a minute after that. More about this is in <a href="` + docs.SiteDiskFull + `">the documentation</a>.</p>
</html>
`

// fullFor is how long that page is there until the panel tries to start again. Replaced by tests.
var fullFor = 20 * time.Second

// serveFull answers every request with that page for a while. Its error ends the program, and
// systemd starts it again.
func serveFull(ctx context.Context, o serveOptions, reason error) error {
	reason = fmt.Errorf("the panel cannot start until there is some free space on the disk with %s; to make some, run: sudo simple-panel backup retention --days 7 --only local: %w", o.db, reason)
	log := slog.Default()
	log.Error("the disk is full", "error", reason)
	ln, release, err := listen(o)
	if err != nil {
		return fmt.Errorf("%w; and no page can say so: %w", reason, err)
	}
	defer release()
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, fullPage) // unless the visitor has left
	}), log)
	go server.Serve(ln) //nolint:errcheck // without the page, the log has the reason, and systemd starts the program again
	defer server.Close()
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(fullFor):
		return reason
	}
}
