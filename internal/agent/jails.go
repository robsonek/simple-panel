package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// The jails of fail2ban. The setup writes them, and the agent brings them up to date after an
// upgrade.
const (
	GateJail  = "simple-panel-gate"
	LoginJail = "simple-panel-login"

	// jailConf: the last file wins, so this name has to sort after defaults-debian.conf.
	jailConf  = "/etc/fail2ban/jail.d/simple-panel.conf"
	filterDir = "/etc/fail2ban/filter.d"

	PanelPort = "8443"

	jailsMarker = "fail2ban"
)

// sshJailPorts finds the ports of the jail of SSH, which is the first one.
var sshJailPorts = regexp.MustCompile(`(?m)^port = ([0-9,]+)$`)

// JailFiles returns the files of fail2ban by their paths, given the ports of SSH.
func JailFiles(sshPorts []int) map[string][]byte {
	var ports []string
	for _, port := range sshPorts {
		ports = append(ports, strconv.Itoa(port))
	}
	return map[string][]byte{
		filterDir + "/" + GateJail + ".conf":  render("fail2ban-gate.conf", nil),
		filterDir + "/" + LoginJail + ".conf": render("fail2ban-login.conf", nil),
		jailConf: render("fail2ban-jails.conf", map[string]any{
			"AllPorts": strings.Join(append(ports, PanelPort), ","), "PanelPort": PanelPort, "GateLog": PanelGateLog,
		}),
	}
}

// jailFiles returns them for the present ports of SSH, or nothing if the setup has not made
// any: whether this server has fail2ban is its matter.
func (a *Agent) jailFiles(ctx context.Context) ([]file, error) {
	known, err := a.hashesOf(jailConf)
	if err != nil {
		return nil, err
	}
	if ok, err := a.exists(jailConf); err != nil || !ok && len(known) == 0 {
		return nil, err
	}
	if ok, err := a.exists(fail2banClient); err != nil || !ok {
		return nil, err
	}
	conf, err := sshd.Effective(ctx, a.run)
	if err != nil {
		return nil, fmt.Errorf("the ports of SSH for fail2ban are not known: %w", err)
	}
	// The setup also asks the running sshd, which can still have the port from before. So those
	// that are there stay, until the setup looks again.
	ports := conf.Ports()
	present, err := os.ReadFile(a.at(jailConf))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if m := sshJailPorts.FindSubmatch(present); m != nil {
		for port := range strings.SplitSeq(string(m[1]), ",") {
			if n, err := strconv.Atoi(port); err == nil && port != PanelPort {
				ports = append(ports, n)
			}
		}
	}
	slices.Sort(ports)
	var files []file
	contents := JailFiles(slices.Compact(ports))
	for _, path := range slices.Sorted(maps.Keys(contents)) {
		files = append(files, file{path: path, data: contents[path], mode: 0o644})
	}
	return files, nil
}

// renewJails writes the jails of this version. fail2ban keeps the present bans over the
// restart that it needs for that. One that is off stays off.
func (a *Agent) renewJails(ctx context.Context, p rpc.Progress) error {
	files, err := a.jailFiles(ctx)
	if err != nil || len(files) == 0 {
		return err
	}
	c, err := a.newChange(ctx, jailsMarker, files...)
	if err != nil || !c.pending() {
		return err
	}
	unit, err := a.unitState(ctx, fail2banService)
	if err != nil {
		return err
	}
	var before []string // the jails that have to come back
	if !unit.stopped() {
		if before, err = a.runningJails(ctx); err != nil {
			return fmt.Errorf("fail2ban does not say what it does: %w", err)
		}
	}
	restart := func(ctx context.Context) error {
		if unit.stopped() {
			return nil // it reads the files when somebody starts it
		}
		if err := a.restartCounted(ctx, fail2banService, restartLimit, false, p); err != nil {
			return err
		}
		return await(ctx, func() error {
			now, err := a.runningJails(ctx)
			for _, jail := range before {
				if err == nil && !slices.Contains(now, jail) {
					err = fmt.Errorf("fail2ban runs without the jail %s", jail)
				}
			}
			return err
		})
	}
	test := func(ctx context.Context) error {
		if err := a.testCommand(ctx, fail2banClient, "--test"); err != nil {
			return fmt.Errorf("fail2ban refuses the rules: %w", withStderr(err))
		}
		return nil
	}
	p("Writing the rules of fail2ban")
	restarted := false
	return c.commit(func() error {
		if err := test(ctx); err != nil {
			return err
		}
		restarted = true
		return restart(ctx)
	}, func() error { return nil }, func(ctx context.Context, restore func() error) error {
		err := restore()
		if !restarted {
			return err // it reads its files only when it starts
		}
		if now, unknown := a.unitState(ctx, fail2banService); unknown != nil || !now.stopped() {
			if refused := test(ctx); refused != nil {
				return errors.Join(err, refused)
			}
		}
		return errors.Join(err, restart(ctx))
	})
}

// runningJails returns the names of the jails that fail2ban has loaded.
func (a *Agent) runningJails(ctx context.Context) ([]string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: fail2banClient, Args: []string{"status"}})
	if err != nil {
		return nil, withStderr(err)
	}
	_, list, ok := strings.Cut(res.Stdout, "Jail list:")
	if !ok {
		return nil, errors.New("fail2ban-client status prints no list of jails")
	}
	return strings.FieldsFunc(list, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }), nil
}
