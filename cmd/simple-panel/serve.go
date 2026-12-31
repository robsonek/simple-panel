package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web"
)

const (
	defaultWebListen = "unix:/run/simple-panel-web/web.sock"
	defaultWebGroup  = "www-data" // nginx runs as this group

	// The directory holds nothing but the database: whoever can read it can
	// keep the panel from starting, see store.Open.
	defaultDB = "/var/lib/simple-panel/panel/panel.db"

	// Requests that are still running when the panel stops get this long.
	webShutdownGrace = 10 * time.Second

	// unfinishedLanguages is a variable of the environment with the tags of languages that the panel offers although they are
	// not finished, separated by spaces. Only somebody who tries a translation sets it: see docs/translating.md.
	unfinishedLanguages = "SIMPLE_PANEL_UNFINISHED_LANGUAGES"
)

type serveOptions struct {
	listen, group, db, agentSocket string
}

// serve runs the web interface and the job queue until SIGTERM, SIGINT or the
// end of ctx.
func serve(ctx context.Context, args []string, stderr io.Writer) int {
	var o serveOptions
	flags := flag.NewFlagSet("simple-panel serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.listen, "listen", defaultWebListen, "listen on `unix:PATH or HOST:PORT`")
	flags.StringVar(&o.group, "socket-group", defaultWebGroup, "let the group `name` connect to the Unix socket")
	flags.StringVar(&o.db, "db", defaultDB, "keep the state in the database at `path`")
	flags.StringVar(&o.agentSocket, "agent-socket", api.SocketPath, "reach the agent at the Unix socket `path`")
	if err := flags.Parse(args); err != nil {
		return 2 // Parse has printed the reason
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, nil)))
	if err := runServe(ctx, o, stderr); err != nil {
		fmt.Fprintf(stderr, "simple-panel serve: %v\n", err)
		return 1
	}
	return 0
}

func runServe(ctx context.Context, o serveOptions, stderr io.Writer) error {
	log := slog.Default()
	db, err := store.Open(o.db)
	if errors.As(err, new(*store.FullError)) {
		return serveFull(ctx, o, err)
	}
	if err != nil {
		return err
	}
	defer db.Close()
	// No other instance runs these jobs, wherever it listens.
	unlock, err := store.LockForPanel(o.db)
	if err != nil {
		return err
	}
	defer unlock()

	agent := rpc.NewClient(o.agentSocket)
	queue := jobs.New(db, agent)
	if err := queue.Recover(ctx); errors.As(err, new(*store.FullError)) {
		return serveFull(ctx, o, err)
	} else if err != nil {
		return err
	}
	ln, release, err := listen(o)
	if err != nil {
		return err
	}
	defer release()
	defer ln.Close()
	ctx, cancel := context.WithCancel(ctx)
	var background sync.WaitGroup
	background.Go(func() { queue.Run(ctx) })
	background.Go(func() { db.KeepTidy(ctx, log) })
	background.Go(func() { web.KeepHidden(ctx, web.Deps{Store: db, Agent: agent, Log: log, Version: version}) })
	defer func() {
		cancel()
		background.Wait()
	}()

	ownAddresses := ""
	if dir := os.Getenv("RUNTIME_DIRECTORY"); dir != "" { // from systemd, which keeps it while it restarts the panel
		ownAddresses = filepath.Join(dir, "own-addresses.json")
	}
	handler, finish := web.New(web.Deps{
		Store:        db,
		Auth:         auth.New(db, time.Now, rand.Reader),
		Agent:        agent,
		Queue:        queue,
		Log:          log,
		FailedLogins: stderr,
		Version:      version,
		OwnAddresses: ownAddresses,

		UnfinishedLanguages: strings.Fields(os.Getenv(unfinishedLanguages)),
	})
	defer finish()
	server := newServer(handler, log)
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(ln) }()
	log.Info("listening", "address", ln.Addr().String())

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("stopping")
	grace, done := context.WithTimeout(context.WithoutCancel(ctx), webShutdownGrace)
	defer done()
	if err := server.Shutdown(grace); errors.Is(err, context.DeadlineExceeded) {
		log.Warn("requests were cut off")
		return server.Close()
	} else if err != nil {
		return err
	}
	log.Info("stopped")
	return nil
}

func newServer(handler http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

// listen returns the listener that systemd has opened, or a new one. release is that of
// listenSocket.
func listen(o serveOptions) (ln net.Listener, release func(), err error) {
	if ln, err = inheritedListener(); ln != nil || err != nil {
		return ln, func() {}, err
	}
	return listenWeb(o.listen, o.group)
}

// listenWeb listens on "unix:PATH", for the group, or on "HOST:PORT". release is
// that of listenSocket.
func listenWeb(address, group string) (ln net.Listener, release func(), err error) {
	path, ok := strings.CutPrefix(address, "unix:")
	if !ok {
		ln, err := net.Listen("tcp", address)
		return ln, func() {}, err
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		return nil, nil, err
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return nil, nil, err
	}
	return listenSocket(path, gid)
}
