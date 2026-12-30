package setup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
)

// What the sites depend on and Debian leaves open: something that sets the clock, and swap for a moment in which the
// memory is full. How much memory MariaDB and Redis get is in their files, see agent.MariaDBOptions and vm.overcommit_memory
// in kernel.go.

const (
	timedatectl = "/usr/bin/timedatectl"
	mkswap      = "/usr/sbin/mkswap"

	swapFile = agent.SwapFile
	swapUnit = agent.SwapUnit
	swapRoom = 6 << 30 // on the disk with /, of which the file takes 2 GB
)

func (s *Setup) machine(ctx context.Context) error {
	// The server works without either, and the rest of the setup protects it.
	if err := s.clock(ctx); err != nil {
		s.note("Warning: nothing sets the clock of this server: " + err.Error())
	}
	if err := s.swap(ctx); err != nil {
		s.note("Warning: this server has no swap: " + err.Error())
	}
	return ctx.Err()
}

// clock turns on the program that sets the clock, and installs one if there is none. Whether it gets the time from the
// internet, the dashboard says.
func (s *Setup) clock(ctx context.Context) error {
	turnOn := func() error {
		// timedated goes on with the programs that were there when it was started.
		if _, err := s.command(ctx, systemctl, "stop", "systemd-timedated.service"); err != nil {
			return err
		}
		_, err := s.command(ctx, timedatectl, "set-ntp", "true")
		return err
	}
	on, err := s.command(ctx, timedatectl, "show", "--property=NTP", "--value")
	if err == nil && strings.TrimSpace(on) == "yes" || turnOn() == nil {
		return nil
	}
	if err := s.packages(ctx, "systemd-timesyncd"); err != nil {
		return err
	}
	return turnOn()
}

// swap makes a file with 2 GB, unless the server has other swap or too little room.
func (s *Setup) swap(ctx context.Context) error {
	state, err := s.unitState(ctx, swapUnit)
	if err != nil {
		return err
	}
	on := state.active == "active"
	if !on && state.file == "enabled" { // somebody has turned it off until the next start of the server
		if s.onlyForRoot(swapFile) { // whoever else could read it would read what programs had in their memory
			_, err := s.command(ctx, systemctl, "start", swapUnit)
			on = err == nil
		}
		if !on { // or the unit would look for a file that is gone below
			if _, err := s.command(ctx, systemctl, "disable", swapUnit); err != nil {
				return err
			}
		}
	}
	if !on {
		present, err := os.ReadFile(s.at("/proc/swaps"))
		if err != nil || strings.Count(strings.TrimSpace(string(present)), "\n") > 0 { // the first line is a title
			return err
		}
		// Of a run that was cut off. It would count as room that is gone.
		if err := os.Remove(s.at(swapFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		free, err := s.room(s.at("/"))
		if err != nil {
			return err
		}
		if free < swapRoom {
			s.note("There is no swap, because the disk with / has less than 6 GB left. When there is more, run the setup again: with a full memory, the system ends programs of sites")
			return nil
		}
		if _, err := s.command(ctx, mkswap, "--size", "2G", "--file", swapFile); err != nil {
			return errors.Join(err, os.RemoveAll(s.at(swapFile)))
		}
	}
	changed, err := s.ensure(agent.SwapPath, agent.SwapConf(), 0o644, 0)
	if err != nil || on && !changed && state.file == "enabled" {
		return err
	}
	if _, err := s.command(ctx, systemctl, "daemon-reload"); err != nil {
		return err
	}
	_, err = s.command(ctx, systemctl, "enable", "--now", swapUnit)
	if err == nil || on {
		return err
	}
	// Or each start of the server would look for the file. The end of ctx may be the reason for the failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if _, undo := s.command(ctx, systemctl, "disable", "--now", swapUnit); undo != nil {
		return errors.Join(err, undo) // the kernel may use it
	}
	return errors.Join(err, os.RemoveAll(s.at(swapFile)))
}

// onlyForRoot reports whether a path is a file that belongs to root and that nobody else can open.
func (s *Setup) onlyForRoot(path string) bool {
	info, err := os.Lstat(s.at(path))
	if err != nil {
		return false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode() == 0o600 && int(owner.Uid) == os.Geteuid()
}
