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
	ln, err := agentListener(socket, gid)
	if err != nil {
		return err
	}
	server := rpc.NewServer(uint32(uid), log)
	a := operations.New(sysrun.Exec{})
	a.Register(server)
	ctx, cancel := context.WithCancel(ctx)
	background := make(chan struct{})
	go func() {
		defer close(background)
		a.UpdateNginxBase(ctx)
		a.UpdateSSH(ctx)
		var loops sync.WaitGroup
		loops.Go(func() { a.KeepCertificates(ctx) })
		loops.Go(func() { a.KeepCloudflare(ctx) })
		loops.Go(func() { a.KeepRestores(ctx) })
		loops.Wait()
	}()
	log.Info("listening", "socket", ln.Addr().String(), "user", userName)
	err = server.Serve(ctx, ln)
	cancel()
	<-background
	log.Info("stopped")
	return err
}

// agentListener returns the socket of systemd, or else listens at path for the
// group gid.
func agentListener(path string, gid int) (net.Listener, error) {
	ln, err := inheritedListener()
	if err != nil {
		return nil, err
	}
	if ln == nil {
		return listenSocket(path, gid)
	}
	// Whoever can write to the directory could put their own socket in place of
	// this one and pose as the agent.
	if err := checkSocketDir(filepath.Dir(ln.Addr().String())); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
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
