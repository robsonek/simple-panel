package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// Without its rules for sites, sshd takes the keys that a site has written into its own
// ~/.ssh. Without a shell nobody can start a program with them, but forward ports to every
// service of this server. So the account of a site is expired as long as sshDoubt has a
// doubt: sshd asks PAM about that before it opens anything, and looks itself with "UsePAM no".
// PHP and the cron jobs of the panel do not ask: systemd starts them.

const (
	// closedDay is the date of the panel, in days since 1970. 1 is what everybody else uses to
	// close an account, and 0 means different things to different programs.
	closedDay = "2"

	// expiryPath has the dates that owners had set themselves for accounts that the panel has
	// closed since. They come back when it opens them.
	expiryPath = stateDir + "/expiry.json"
)

// expiryOf returns the day on which an account expires as it is in /etc/shadow, "" for never.
func (a *Agent) expiryOf(user string) (string, error) {
	data, err := os.ReadFile(a.at("/etc/shadow"))
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Split(strings.TrimSpace(line), ":"); fields[0] == user && len(fields) == 9 {
			return fields[7], nil
		}
	}
	return "", nil // useradd of an agent that was killed has not got there yet, and usermod adds it
}

// expired reports whether nobody can log in to an account with this date.
func (a *Agent) expired(day string) bool {
	n, err := strconv.ParseInt(day, 10, 64)
	return err == nil && a.now().Unix()/int64((24*time.Hour)/time.Second) > n
}

func (a *Agent) setExpiry(ctx context.Context, user, day string) error {
	return a.changePasswd(ctx, "/etc/shadow", func() (bool, error) {
		now, err := a.expiryOf(user)
		return now == day, err
	}, "/usr/sbin/usermod", "--expiredate", day, user)
}

// closeAccount keeps everybody from logging in to an account, whatever sshd accepts. closed is
// false if it was closed before. It also does that if the date of the owner cannot be kept.
func (a *Agent) closeAccount(ctx context.Context, user string) (closed bool, err error) {
	day, err := a.expiryOf(user)
	if err != nil || a.expired(day) {
		return false, err // also by the owner
	}
	if err := a.keepExpiry(user, day); err != nil { // a day to come is the owner's
		slog.Error("the date on which an account expires is lost, because the panel has to close it now and cannot keep the date", "user", user, "days since 1970", day, "error", err)
	}
	return true, a.setExpiry(ctx, user, closedDay)
}

// openAccount undoes closeAccount. What the owner has closed stays closed.
func (a *Agent) openAccount(ctx context.Context, user string) error {
	day, err := a.expiryOf(user)
	if err != nil || day != closedDay {
		return err
	}
	kept, err := a.keptExpiry()
	if err != nil {
		return rpc.Failed(fmt.Sprintf("the account %s stays closed, because the panel cannot read %s, where it keeps the dates that somebody has set for accounts. Repair that file, or delete it if there are none", user, expiryPath), err)
	}
	if err := a.setExpiry(ctx, user, kept[user]); err != nil {
		return err
	}
	return a.keepExpiry(user, "")
}

func (a *Agent) keptExpiry() (map[string]string, error) {
	kept := map[string]string{}
	_, err := a.readJSON(expiryPath, &kept)
	return kept, err
}

// keepExpiry records the date of an account, or forgets it if day is "".
func (a *Agent) keepExpiry(user, day string) error {
	kept, err := a.keptExpiry()
	if err != nil || kept[user] == day {
		return err
	}
	if kept[user] = day; day == "" {
		delete(kept, user)
	}
	if len(kept) == 0 {
		return a.remove(expiryPath)
	}
	return a.writeJSON(expiryPath, kept)
}

// shutOutSites returns the sites with keys of the panel that shutOut keeps everybody out of at present.
func (a *Agent) shutOutSites() (sites []ident.Domain, err error) {
	accts, err := a.loadAccounts()
	if err != nil || len(accts.Users) == 0 {
		return nil, err
	}
	data, err := os.ReadFile(a.at("/etc/shadow"))
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) != 9 || fields[7] != closedDay {
			continue
		}
		acct, ours := accts.Users[fields[0]]
		if !ours {
			continue
		}
		if keys, err := a.exists(sshKeysPath(fields[0])); err != nil {
			return nil, err
		} else if keys {
			sites = append(sites, acct.Domain)
		}
	}
	slices.SortFunc(sites, func(a, b ident.Domain) int { return strings.Compare(a.String(), b.String()) })
	return sites, nil
}

// closedByOwner says that somebody else than the panel has closed an account, or returns "".
func (a *Agent) closedByOwner(user string) (string, error) {
	day, err := a.expiryOf(user)
	if err != nil || day == closedDay || !a.expired(day) {
		return "", err
	}
	return fmt.Sprintf("somebody has closed the account %s on the server, so nobody can log in to this site over SSH. To open it, run: sudo chage -E -1 %s", user, user), nil
}

// accountDrift says that an account is closed or open although it should not be, or returns "".
func (a *Agent) accountDrift(user, doubt string) (string, error) {
	day, err := a.expiryOf(user)
	switch {
	case err != nil:
		return "", err
	case doubt == "" && day == closedDay:
		return fmt.Sprintf("the account %s is still closed for logins", user), nil
	case doubt != "" && !a.expired(day):
		return fmt.Sprintf("the account %s is open, although a key of the site itself could let somebody in: %s", user, doubt), nil
	}
	return "", nil
}

// shutOut keeps everybody out of a site while there is a doubt about the sandbox: it has no
// shell, its account is closed, and its sessions and forwardings end, because nobody knows
// how they were let in. It can be repeated and does nothing if all of that is so. If one of these
// does not work, the others happen nevertheless.
func (a *Agent) shutOut(ctx context.Context, user string, uid int, end func()) error {
	shell, unknown := a.shellOf(user)
	day, err := a.expiryOf(user)
	// The owner can have closed the account himself, which ends no session.
	open, looking := a.sshProcesses(uid)
	if unknown = errors.Join(unknown, err, looking); unknown == nil && shell == noShell && a.expired(day) && len(open) == 0 {
		return nil
	}
	// The marker first: if this is cut off, the sessions still end.
	marked := a.mark(sshSessionsMarker(user), markApply)
	_, closing := a.closeAccount(ctx, user)
	err = errors.Join(marked, closing, a.ensureShell(ctx, user, noShell))
	end()
	return err
}
