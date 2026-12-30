package setup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// What the sites depend on and Debian leaves open: something that sets the clock, and swap for a moment in which the
// memory is full. How much memory MariaDB and Redis get is in their files, see agent.MariaDBOptions and vm.overcommit_memory
// in kernel.go.

const (
	timedatectl = "/usr/bin/timedatectl"
	mkswap      = "/usr/sbin/mkswap"
	swapon      = "/usr/sbin/swapon"
	fstab       = "/etc/fstab"

	swapFile = "/swapfile"
	swapLine = swapFile + " none swap nofail 0 0\n" // the server also starts without it
	swapRoom = 6 << 30                              // on the disk with /, of which the file takes 2 GB
)

func (s *Setup) machine(ctx context.Context) error {
	if err := s.clock(ctx); err != nil {
		return err
	}
	err := s.swap(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil { // the server works without it
		s.note("Warning: this server has no swap: " + err.Error())
	}
	return nil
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

// swap makes a file with 2 GB, unless the server has swap already or too little room.
func (s *Setup) swap(ctx context.Context) error {
	active, err := os.ReadFile(s.at("/proc/swaps"))
	if err != nil {
		return err
	}
	if strings.Count(strings.TrimSpace(string(active)), "\n") == 0 { // the first line is a title
		free, err := s.room(s.at("/"))
		if err != nil {
			return err
		}
		if free < swapRoom {
			s.note("There is no swap, because the disk with / has less than 6 GB left. When there is more, run the setup again: with a full memory, the system ends programs of sites")
			return nil
		}
		if err := os.Remove(s.at(swapFile)); err != nil && !errors.Is(err, fs.ErrNotExist) { // of a run that was cut off
			return err
		}
		if _, err := s.command(ctx, mkswap, "--size", "2G", "--file", swapFile); err != nil {
			return errors.Join(err, os.RemoveAll(s.at(swapFile)))
		}
		if _, err := s.command(ctx, swapon, swapFile); err != nil {
			return errors.Join(err, os.RemoveAll(s.at(swapFile)))
		}
	} else if !strings.Contains(string(active), swapFile) {
		return nil
	}
	table, err := os.ReadFile(s.at(fstab))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if slices.ContainsFunc(strings.Split(string(table), "\n"), func(line string) bool { return strings.HasPrefix(line, swapFile+" ") }) {
		return nil
	}
	if len(table) > 0 && table[len(table)-1] != '\n' {
		table = append(table, '\n')
	}
	uid, gid := s.owner(0, 0)
	return sysrun.WriteFile(s.at(fstab), append(table, swapLine...), 0o644, uid, gid)
}
