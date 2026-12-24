package apt

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Between a plan of apt and the real run, the lists of packages can change, or somebody else can
// install something, and then apt decides anew. So what counts is asked in the real run: right
// before dpkg begins, with the lock of dpkg in hand, apt gives a program the list of what it is
// going to do, and does nothing if that program fails. That is "simple-panel hook packages", which
// calls CheckPlan.

const (
	panelProgram = "/usr/bin/simple-panel"

	allowedFile = "allowed.json" // what may be installed
	refusedFile = "refused.json" // what apt wanted besides
)

// guardDir has a directory for each run. Replaced by tests.
var guardDir = "/run"

// allowance is what an apt-get may do besides installing again what is there in the same version.
type allowance struct {
	Updates []Update // with their versions, new packages included
	Removal bool     // it may remove packages
}

// guarded has run start apt-get with these arguments so that it does no more than is allowed.
// Otherwise nothing is changed, and the error is a MoreNeededError. That is wrapped in nothing, which
// tells it from one that run returns because something else has to be finished first.
func (w *waiter) guarded(allowed allowance, args []string, run func(args []string) error) error {
	dir, err := os.MkdirTemp(guardDir, "simple-panel-apt-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	data, err := json.Marshal(allowed)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, allowedFile), data, 0o600); err != nil {
		return err
	}
	i := slices.IndexFunc(args, func(arg string) bool { return arg == "install" || arg == "remove" }) + 1
	args = slices.Insert(slices.Clone(args), i,
		// apt puts this after those that it has in its files, and runs it with a shell.
		"-o", "DPkg::Pre-Install-Pkgs::="+panelProgram+" hook packages "+dir,
		"-o", "DPkg::Tools::Options::"+panelProgram+"::Version=3")
	err = run(args)
	if err == nil {
		return nil
	}
	var refused []Update
	data, readErr := os.ReadFile(filepath.Join(dir, refusedFile))
	if readErr != nil {
		return err // apt has failed for another reason
	}
	if err := json.Unmarshal(data, &refused); err != nil {
		return err
	}
	return &MoreNeededError{refused}
}

// Changes reports whether a program of this package can change packages and run their scripts, and
// does not only look, download or read lists.
func Changes(c sysrun.Cmd) bool {
	return c.Path == dpkg || c.Path == aptGet && !slices.ContainsFunc(c.Args, func(arg string) bool {
		return slices.Contains([]string{"-s", "--download-only", "update", "indextargets"}, arg)
	})
}

// CheckPlan reads what apt is going to do, in version 3 of the format of DPkg::Pre-Install-Pkgs, and
// returns an error if that is not what guarded has allowed in dir.
func CheckPlan(in io.Reader, dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, allowedFile))
	if err != nil {
		return err
	}
	var allowed allowance
	if err := json.Unmarshal(data, &allowed); err != nil {
		return err
	}
	plan, removed, err := readPlan(in)
	if err != nil {
		return err
	}
	if len(removed) > 0 && !allowed.Removal {
		return fmt.Errorf("apt would remove %s", strings.Join(removed, ", "))
	}
	more, ok := errors.AsType[*MoreNeededError](onlyThese(plan, allowed.Updates))
	if !ok {
		return nil
	}
	if data, err = json.Marshal(more.Updates); err != nil {
		return err
	}
	return errors.Join(more, os.WriteFile(filepath.Join(dir, refusedFile), data, 0o600))
}

// readPlan returns the packages whose files apt is going to install, and the names of those that it is
// going to remove.
func readPlan(in io.Reader) (plan []Update, removed []string, err error) {
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, 1<<20)
	if !lines.Scan() || lines.Text() != "VERSION 3" {
		return nil, nil, errors.Join(errors.New("apt does not say what it is going to do"), lines.Err())
	}
	native := ""
	for lines.Scan() && lines.Text() != "" { // its configuration
		if value, ok := strings.CutPrefix(lines.Text(), "APT::Architecture="); ok {
			native = value
		}
	}
	if native == "" {
		return nil, nil, errors.New("apt does not say for which architecture this is")
	}
	for lines.Scan() {
		// NAME OLD ARCHITECTURE MULTIARCH DIRECTION NEW ARCHITECTURE MULTIARCH FILE, with "-" for
		// what there is not, and a word such as **CONFIGURE** instead of the file.
		f := strings.SplitN(lines.Text(), " ", 9)
		if len(f) != 9 {
			return nil, nil, fmt.Errorf("apt says %q", lines.Text())
		}
		switch f[8] {
		case "**CONFIGURE**": // which is there already, or has a line of its own
			continue
		case "**REMOVE**":
			removed = append(removed, f[0])
			continue
		}
		u := Update{Name: f[0], From: strings.TrimPrefix(f[1], "-"), To: f[5]}
		if arch := f[6]; arch != native && arch != "all" {
			u.Name += ":" + arch
		}
		plan = append(plan, u)
	}
	return plan, removed, lines.Err()
}
