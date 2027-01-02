package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// agent runs the root agent until SIGTERM, SIGINT or the end of ctx.
func agent(ctx context.Context, args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("simple-panel agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	socket := flags.String("socket", api.SocketPath, "listen on the Unix socket `path`")
	userName := flags.String("user", api.PanelUser, "answer only processes of the user `name`")
	if err := flags.Parse(args); err != nil {
		return 2 // Parse has printed the reason
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := runAgent(ctx, *socket, *userName, slog.New(slog.NewTextHandler(stderr, nil))); err != nil {
		fmt.Fprintf(stderr, "simple-panel agent: %v\n", err)
		return 1
	}
	return 0
}

func runAgent(ctx context.Context, socket, userName string, log *slog.Logger) error {
	uid, gid, err := lookupUser(userName)
	if err != nil {
		return err
	}
	if uid == 0 {
		return fmt.Errorf("the user %s is root, which the agent never answers", userName)
	}
	ln, release, err := agentListener(socket, gid)
	if err != nil {
		return err
	}
	// Serve closes the socket at once but waits for running operations. Until they
	// have ended, no other agent may start any.
	defer release()
	server := rpc.NewServer(uint32(uid), log)
	a := operations.New(sysrun.Exec{})
	a.GuardSites()
	a.Register(server)
	ctx, cancel := context.WithCancel(ctx)
	a.FollowTelemetry(ctx) // before anything here can reload PHP
	var background sync.WaitGroup
	background.Go(func() { a.KeepTelemetry(ctx) })
	background.Go(func() { a.ReserveTargets(ctx) })
	background.Go(func() { a.KeepGuards(ctx) })
	background.Go(func() { a.KeepNetwork(ctx) })
	background.Go(func() { a.KeepRestarts(ctx) })
	background.Go(func() { a.KeepUsage(ctx) })
	background.Go(func() { a.KeepRemote(ctx) })
	background.Go(func() { a.KeepAsking(ctx) })
	background.Go(func() {
		a.UpdateSSH(ctx) // first, because it closes what must not be open
		background.Go(func() { a.WatchSSH(ctx) })
		// To undo a restore applies the site, for which nginx has to be up to date. But it does
		// not wait for all other sites.
		done := a.RenewFilesAnd(ctx, func() { background.Go(func() { a.KeepRestores(ctx) }) })
		background.Go(func() { a.KeepFiles(ctx, done) })
		a.ShareConnections(ctx)
		background.Go(func() { a.KeepCloudflare(ctx) })
		background.Go(func() { a.KeepUpdates(ctx) })
		a.KeepCertificates(ctx)
	})
	log.Info("listening", "socket", ln.Addr().String(), "user", userName)
	err = server.Serve(ctx, ln)
	cancel()
	background.Wait()
	a.WaitForPackages(func(m string) { log.Info(m) })
	log.Info("stopped")
	return err
}

// agentListener returns the socket of systemd, or else listens at path for the
// group gid. release is that of listenSocket. For the socket of systemd it does
// nothing: systemd starts the service again only when the previous process has ended.
func agentListener(path string, gid int) (ln net.Listener, release func(), err error) {
	ln, err = inheritedListener()
	if err != nil {
		return nil, nil, err
	}
	if ln == nil {
		return listenSocket(path, gid)
	}
	// Whoever can write to the directory could put their own socket in place of
	// this one and pose as the agent.
	if err := checkSocketDir(filepath.Dir(ln.Addr().String())); err != nil {
		ln.Close()
		return nil, nil, err
	}
	return ln, func() {}, nil
}

func lookupUser(name string) (uid, gid int, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	if uid, err = strconv.Atoi(u.Uid); err != nil {
		return 0, 0, err
	}
	gid, err = strconv.Atoi(u.Gid)
	return uid, gid, err
}
