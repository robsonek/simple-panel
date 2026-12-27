package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
)

// The agent sends no mails and never has the password of the mail server in a value: it shows how the mails go, and the
// commands of root change that.

// notifyMemories are where the sender keeps what it remembers, see Sender.Places.
var notifyMemories = []string{notify.MemoryPath, notify.SpareMemoryPath}

// NotifySettings returns the settings for the commands of root, or false if there are none.
func (a *Agent) NotifySettings() (notify.Settings, bool, error) {
	data, err := os.ReadFile(a.at(notify.SettingsPath))
	if errors.Is(err, fs.ErrNotExist) {
		return notify.Settings{}, false, nil
	}
	if err != nil {
		return notify.Settings{}, true, err
	}
	s, err := notify.ReadSettings(data)
	return s, true, err
}

// SetUpNotify saves settings and has the sender look from now on.
func (a *Agent) SetUpNotify(ctx context.Context, s notify.Settings) error {
	s.ID = rand.Text()
	panel, err := a.panelSetup()
	if err != nil {
		return err
	}
	s.Panel = panel.Domain
	data, err := s.Encode()
	if err != nil {
		return err
	}
	if there, err := a.exists(notify.SettingsPath); err != nil {
		return err
	} else if !there { // what was told before the mails were ended would count as told
		if err := a.forgetMails(); err != nil {
			return err
		}
	}
	if err := a.writeFile(file{path: notify.SettingsPath, data: data, mode: 0o600}); err != nil {
		return err
	}
	// The timer not only started: one that has nothing to wait for any more would never begin again. The first look
	// comes at once.
	for _, args := range [][]string{{"enable", notify.Timer}, {"restart", notify.Timer}, {"start", "--no-block", notify.Service}} {
		if err := a.systemctl(ctx, args...); err != nil {
			return fmt.Errorf("the settings are saved, but nobody looks for problems yet: %w", err)
		}
	}
	return nil
}

// forgetMails removes what the sender remembers.
func (a *Agent) forgetMails() error {
	for _, path := range notifyMemories {
		if err := a.remove(path); err != nil {
			return err
		}
	}
	return nil
}

// EndNotify ends the mails and deletes the password, with what was told before. It returns false if there was nothing.
// The settings go last: as long as they are there, it can be repeated after an error, and does all of it again.
func (a *Agent) EndNotify(ctx context.Context) (bool, error) {
	there, err := a.exists(notify.SettingsPath)
	if err != nil || !there {
		return false, err
	}
	for _, args := range [][]string{{"stop", notify.Timer, notify.Service, notify.LookUnit}, {"disable", notify.Timer}} {
		if err := a.systemctl(ctx, args...); err != nil {
			return true, err
		}
	}
	if err := a.forgetMails(); err != nil {
		return true, err
	}
	return true, a.remove(notify.SettingsPath)
}

// notifyStatus implements api.OpNotifyStatus.
func (a *Agent) notifyStatus(ctx context.Context, _ struct{}, _ rpc.Progress) (api.NotifyStatus, error) {
	return a.NotifyStatus(ctx)
}

// NotifyStatus says how the mails go.
func (a *Agent) NotifyStatus(ctx context.Context) (api.NotifyStatus, error) {
	data, err := os.ReadFile(a.at(notify.SettingsPath))
	if errors.Is(err, fs.ErrNotExist) {
		return api.NotifyStatus{}, nil
	}
	if err != nil {
		return api.NotifyStatus{}, err
	}
	s := api.NotifyStatus{On: true}
	known, err := notify.ReadKnown(data)
	if err != nil {
		slog.Warn("cannot tell where the notifications go", "path", notify.SettingsPath, "error", err)
		s.Broken = true
		return s, nil
	}
	s.Server, s.User, s.From, s.To = known.Server(), known.User, known.From.String(), known.To.String()
	var files [][]byte
	for _, path := range notifyMemories {
		data, err := a.readForeign(path, notify.MostMemory)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return api.NotifyStatus{}, err
		}
		files = append(files, data)
	}
	m := notify.Newest(files...)
	if s.Stopped, err = a.nobodyLooks(ctx, m); err != nil {
		return api.NotifyStatus{}, err
	}
	s.LastMail, s.Limited = m.LastMail, m.Limited()
	if f := m.Failing; f != nil {
		s.Failing, s.Since, s.Long = notify.Cut(status.Line(f.Reason), notify.MostReason), f.Since, f.For >= notify.FailingFor
	}
	return s, nil
}

// nobodyLooks reports whether the timer is off, or nothing has come of it for a long time.
func (a *Agent) nobodyLooks(ctx context.Context, m *notify.Memory) (bool, error) {
	units, err := a.showUnits(ctx, "Id,ActiveState,ActiveEnterTimestampMonotonic", []string{notify.Timer})
	if err != nil {
		return false, err
	}
	timer := units[notify.Timer]
	if timer["ActiveState"] != "active" {
		return true, nil
	}
	now, err := notify.ThisMoment(a.at("/proc"))()
	if err != nil {
		return false, err
	}
	began, err := strconv.ParseInt(timer["ActiveEnterTimestampMonotonic"], 10, 64)
	if err != nil {
		return false, fmt.Errorf("systemd does not say since when %s is on: %w", notify.Timer, err)
	}
	silent := now.At - time.Duration(began)*time.Microsecond
	if ago, same := now.Since(m.Moment); same {
		silent = min(silent, ago)
	}
	return silent > notify.SilentFor, nil
}

// readForeign reads a file in a directory of a user of the panel who is not root. Whatever he has put there instead, a
// link or something that never ends, this follows it nowhere and waits for nothing.
func (a *Agent) readForeign(path string, most int64) ([]byte, error) {
	f, err := os.OpenFile(a.at(path), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > most {
		return nil, fmt.Errorf("%s is not what the panel has put there", path)
	}
	return io.ReadAll(io.LimitReader(f, most))
}

// PanelEmail returns the address that the setup has asked for, or "" if there is none.
func (a *Agent) PanelEmail() string {
	s, err := a.panelSetup()
	if err != nil {
		return "" // whoever asks only has nothing to suggest
	}
	return s.Email
}
