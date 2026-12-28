//go:build vm

package vm

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// devEnv makes the test binary start the panel in this VM, for "make vm-dev".
// The value is the address that serve listens on. devLinkEnv makes it print a
// setup link; for that it runs as the user of the panel.
const (
	devEnv     = "SP_TEST_DEV"
	devLinkEnv = "SP_TEST_DEV_LINK"
)

const (
	devDB      = "/var/lib/simple-panel/panel/panel.db"
	devAgent   = "simple-panel-agent.service"
	devServe   = "simple-panel.service"
	devProgram = "/usr/bin/simple-panel"
	devACME    = "/etc/simple-panel/acme-server"
)

// devMain starts the agent and the web process, or starts them again with a new
// program. They are transient units, not those of the package: serve listens on
// TCP here, which its packaged unit does not allow.
func devMain(listen string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	exec.CommandContext(ctx, "cloud-init", "status", "--wait").Run()
	if err := agent.EnsureNginxBase(ctx, sysrun.Exec{}, nil); err != nil {
		return err
	}
	// Whatever domain somebody tries here, the real Let's Encrypt is not asked.
	if _, err := os.Stat(devACME); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(devACME, []byte("https://localhost:14000/dir\n"), 0o644); err != nil {
			return err
		}
	}
	// A new site is closed, and the setup of a server installs what that takes.
	if _, err := os.Stat(nft); err != nil {
		if out, err := exec.CommandContext(ctx, "apt-get", "-y", "-o", "DPkg::Lock::Timeout=60", "install", "nftables").CombinedOutput(); err != nil {
			return fmt.Errorf("install nftables: %w\n%s", err, out)
		}
	}
	if err := ensurePanelUser(); err != nil {
		return err
	}
	u, err := user.Lookup(api.PanelUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	dir := filepath.Dir(devDB)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		return err
	}

	exec.CommandContext(ctx, "systemctl", "stop", devServe, devAgent).Run() // fails if they never ran
	for _, args := range [][]string{
		{"--unit=" + devAgent, "--collect", devProgram, "agent"},
		{"--unit=" + devServe, "--collect", "--uid=" + api.PanelUser, "--gid=" + api.PanelUser,
			devProgram, "serve", "--listen", listen, "--db", devDB},
	} {
		if out, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemd-run %v: %w\n%s", args, err, out)
		}
	}
	for {
		res, err := http.Get("http://" + listen + "/login")
		if err == nil {
			res.Body.Close()
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the panel does not answer: %w", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// devCommand is what "make vm-dev" runs: it starts the panel and prints a link
// for a new account.
func devCommand(listen string) error {
	if err := devMain(listen); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := prepareBackups(ctx); err != nil {
		return err
	}
	u, err := user.Lookup(api.PanelUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	link := exec.Command("/proc/self/exe")
	link.Env = []string{devLinkEnv + "=1"}
	link.Dir = "/"
	link.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
	link.Stdout, link.Stderr = os.Stdout, os.Stderr
	return link.Run()
}

// devLinkMain prints the path of a setup link for a new account.
func devLinkMain() error {
	db, err := store.Open(devDB)
	if err != nil {
		return err
	}
	defer db.Close()
	token, err := auth.New(db, time.Now, rand.Reader).CreateSetupToken(context.Background(), "")
	if err != nil {
		return err
	}
	fmt.Println("/setup/" + token)
	return nil
}
