package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sshd"
)

func (s *server) accountIsOpen(user string) bool {
	s.t.Helper()
	day, err := s.expiryOf(user)
	if err != nil {
		s.t.Fatal(err)
	}
	return !s.expired(day)
}

// withoutRules makes sshd one that does not know the sites, and that the agent may not reload.
func (s *sshServer) withoutRules() (undo func()) {
	const other = "/etc/ssh/sshd_config.d/00-a.conf"
	s.write(other, "Match User sp_*\n ForceCommand none\n")
	s.readSSH()
	return func() { s.mustRemove(other); s.readSSH() }
}

// The panel closes accounts, but what the owner has decided about one comes back or stays.
func TestTheOwnerDecidesAboutAccountsToo(t *testing.T) {
	for name, tt := range map[string]struct {
		day         string
		during, end string
	}{
		"never":                         {"", closedDay, ""},
		"a day to come":                 {"40000", closedDay, "40000"},
		"closed by the owner":           {"1", "1", "1"},
		"closed by the owner last year": {"20000", "20000", "20000"},
	} {
		s := newSSHServer(t)
		s.now = func() time.Time { return time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC) }
		spec := staticSite(t, "a.test")
		user := spec.User.String()
		s.apply(spec)
		s.setExpiryOf(user, tt.day)
		undo := s.withoutRules()
		for range 2 { // once more changes nothing
			s.watchSSH(t.Context())
			if day, _ := s.expiryOf(user); day != tt.during {
				t.Errorf("%s: %q while sshd does not know the sites, want %q", name, day, tt.during)
			}
		}
		undo()
		s.watchSSH(t.Context())
		if day, _ := s.expiryOf(user); day != tt.end {
			t.Errorf("%s: %q in the end, want %q", name, day, tt.end)
		}
		if ok, _ := s.exists(expiryPath); ok {
			t.Errorf("%s: a record is left: %s", name, s.read(expiryPath))
		}
	}
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	s.setExpiryOf(spec.User.String(), "1")
	if status := s.keysStatus(spec); !strings.Contains(status.Problem, "somebody has closed the account") || status.Repairable {
		t.Errorf("%+v", status)
	}
	if drift := s.status(spec).Drift; len(drift) > 0 {
		t.Errorf("what the owner has done is no drift: %q", drift)
	}
	s.setExpiryOf(spec.User.String(), closedDay) // of a run that was cut off
	if drift := s.status(spec).Drift; len(drift) != 1 || !strings.Contains(drift[0], "still closed") {
		t.Errorf("drift %q", drift)
	}
	s.apply(spec)
	if !s.accountIsOpen(spec.User.String()) {
		t.Error("applying the site does not open the account")
	}
}

// If any step fails or is cut off, the next look finishes it: the marker says that sessions
// may still be open.
func TestShuttingOutIsFinished(t *testing.T) {
	const stop = systemctl + " stop user-20000.slice"
	for _, failing := range []string{"usermod --expiredate", "usermod --shell", stop} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		user := spec.User.String()
		s.apply(spec)
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
		s.withoutRules()
		s.fail[failing] = "no"
		s.watchSSH(t.Context())
		delete(s.fail, failing)
		s.reset()
		s.watchSSH(t.Context())
		if s.accountIsOpen(user) || s.shells[user] != noShell || !slices.Contains(s.lines(), stop) {
			t.Errorf("%s failed: open %v, shell %s, ran %q", failing, s.accountIsOpen(user), s.shells[user], s.lines())
		}
		s.reset()
		s.watchSSH(t.Context())
		if lines := s.lines(); slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "usermod") || line == stop }) {
			t.Errorf("%s: it goes on for ever: %q", failing, lines)
		}
	}
}

// Without PAM no session gets a slice of its own: forwardings and shells stay with sshd.
func TestSessionsWithoutPAMEnd(t *testing.T) {
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	s.apply(spec)
	s.write("/proc/uptime", "100.00 100.00\n")
	process := func(pid int, uid, exe, title, group string, start int) {
		t.Helper()
		dir := fmt.Sprintf("/proc/%d", pid)
		s.write(dir+"/status", fmt.Sprintf("Name:\tx\nState:\tS\nUid:\t%[1]s\t%[1]s\t%[1]s\t%[1]s\n", uid))
		s.write(dir+"/cmdline", title+"\x00")
		s.write(dir+"/cgroup", "0::"+group+"\n")
		s.write(dir+"/stat", fmt.Sprintf("%d (x) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", pid, start))
		if err := errors.Join(os.MkdirAll(filepath.Dir(s.at(dir+"/exe")), 0o755), os.Symlink(exe, s.at(dir+"/exe"))); err != nil {
			t.Fatal(err)
		}
	}
	user := spec.User.String()
	process(700, "0", sshd.SessionProgram, "sshd-session: "+user+" [priv]", "/system.slice/ssh.service", 100)
	process(701, "20000", sshd.SessionProgram, "sshd-session: "+user, "/system.slice/ssh.service", 100)
	process(702, "20000", "/usr/bin/dash", "sh x", "/system.slice/system-ssh.slice/ssh@1-2.service", 100)
	process(703, "20000", "/usr/sbin/php-fpm8.4", "php-fpm: pool "+user, "/sp.slice/sp-fpm-"+user+".service", 100)
	process(704, "20000", "/usr/bin/bash", "bash", "/sp.slice/sp-cron-"+user+"-1.service", 100)
	process(706, "20000", "/usr/bin/sleep", "sleep", "/system.slice/ssh.service", 20000)                        // a session that ends has started it
	process(705, "0", sshd.SessionProgram, "sshd-session: "+user+" [priv]", "/system.slice/ssh.service", 20000) // began later
	got, err := s.sshLogins(user, 20000, 10000)
	slices.Sort(got)
	if want := []string{"700", "701", "702", "706"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
}

// The owner has closed the account of a site without a key himself, which ends no session. Somebody is in who may have come past
// the rules for sites, and he has to go like everybody else, once.
func TestShuttingOutEndsSessionsOfAClosedAccount(t *testing.T) {
	const stop = systemctl + " stop user-20000.slice"
	for name, group := range map[string]string{"with PAM": "/user.slice/user-20000.slice/session-1.scope", "without PAM": sshdGroup, "nobody": ""} {
		s := newSSHServer(t)
		spec := staticSite(t, "a.test")
		s.apply(spec)
		s.setExpiryOf(spec.User.String(), "1")
		if group != "" {
			s.process("4242", "20000", "sshd-session: "+spec.User.String(), sshd.SessionProgram, group, 100)
		}
		s.before = func(line string) {
			if len(killed(line)) > 0 || line == stop {
				os.RemoveAll(s.at("/proc/4242"))
			}
		}
		s.withoutRules()
		s.reset()
		s.watchSSH(t.Context())
		if got := slices.Contains(s.lines(), stop); got != (group != "") || s.has("/proc/4242/status") {
			t.Errorf("%s: ended %t: %q", name, got, s.lines())
		}
		s.reset()
		s.watchSSH(t.Context())
		if slices.Contains(s.lines(), stop) {
			t.Errorf("%s: it goes on for ever", name)
		}
	}
}

// What cannot be found out about a site is no reason to leave it open while there is a doubt.
func TestADoubtCountsAlthoughSomethingElseIsNotKnown(t *testing.T) {
	const stop = systemctl + " stop user-20000.slice"
	for name, broken := range map[string]func(s *sshServer, user string){
		"when the account expires": func(s *sshServer, _ string) {
			s.mustRemove("/etc/shadow")
			s.write("/etc/shadow/x", "")
		},
		"whether it has keys": func(s *sshServer, _ string) {
			if err := os.RemoveAll(s.at(sshKeyDir)); err != nil {
				t.Fatal(err)
			}
			s.write(sshKeyDir, "")
		},
		"whether a session is in the sandbox": func(s *sshServer, _ string) {
			if err := errors.Join(os.MkdirAll(s.at("/proc/1/ns"), 0o755), os.Symlink("mnt:[1]", s.at("/proc/1/ns/mnt"))); err != nil {
				t.Fatal(err)
			}
			s.write("/proc/uptime", "x")
		},
		"which date the owner has set": func(s *sshServer, _ string) { s.write(expiryPath, "{") },
		"whether it is being deleted": func(s *sshServer, _ string) {
			if err := os.MkdirAll(s.at(markerPath("a.test")), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSSHServer(t)
			spec := staticSite(t, "a.test")
			user := spec.User.String()
			s.apply(spec)
			s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
			s.withoutRules()
			broken(s, user)
			s.reset()
			s.watchSSH(t.Context())
			if s.shells[user] != noShell || !slices.Contains(s.lines(), stop) && !strings.Contains(name, "sandbox") {
				t.Errorf("shell %s, ran %q", s.shells[user], s.lines())
			}
			if name != "when the account expires" && s.accountIsOpen(user) {
				t.Error("the account is open")
			}
		})
	}
}

// The namespace of the first process tells what is outside of the sandbox. While it cannot be read,
// no site that was shut out is opened.
func TestNoSiteIsOpenedWhileTheSandboxOfItsSessionsIsNotKnown(t *testing.T) {
	const namespace = "/proc/1/ns/mnt"
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	user := spec.User.String()
	s.apply(spec)
	s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla))
	undo := s.withoutRules()
	s.watchSSH(t.Context())
	undo()
	s.write("/proc/uptime", "100.00 100.00\n")
	s.write(namespace, "") // no link, so it cannot be read as one
	s.watchSSH(t.Context())
	if s.shells[user] != noShell || s.accountIsOpen(user) {
		t.Errorf("shell %s, open %v", s.shells[user], s.accountIsOpen(user))
	}
	s.mustRemove(namespace)
	if err := os.Symlink("mnt:[1]", s.at(namespace)); err != nil {
		t.Fatal(err)
	}
	s.watchSSH(t.Context())
	if s.shells[user] != sshShell || !s.accountIsOpen(user) {
		t.Errorf("once it is known: shell %s, open %v", s.shells[user], s.accountIsOpen(user))
	}
}

// Nobody opens an account whose date the panel cannot read, and the owner hears where that is.
func TestAnAccountStaysClosedWithoutTheDateOfTheOwner(t *testing.T) {
	s := newSSHServer(t)
	spec := staticSite(t, "a.test")
	user := spec.User.String()
	s.apply(spec)
	s.setExpiryOf(user, "40000")
	undo := s.withoutRules()
	s.write(expiryPath, "{")
	s.watchSSH(t.Context())
	undo()
	s.watchSSH(t.Context())
	if s.accountIsOpen(user) {
		t.Error("it is open")
	}
	if _, err := s.applyCertified(t.Context(), spec, quiet); err == nil || !strings.Contains(err.Error(), expiryPath) {
		t.Errorf("applying the site: %v", err)
	}
	// A site that is being deleted is left alone, whatever sshd does.
	s.mustRemove(expiryPath)
	s.setExpiryOf(user, "")
	s.withoutRules()
	s.write(markerPath("a.test"), markDelete)
	if s.watchSSH(t.Context()); !s.accountIsOpen(user) {
		t.Error("the deletion does not have the account for itself")
	}
}
