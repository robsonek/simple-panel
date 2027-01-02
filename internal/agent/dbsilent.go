package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A server of databases can run, as far as systemd knows, and give no answer. So the agent asks each one that has a database every
// minute, in a loop of its own: nothing waits for it, and it takes no lock. What it finds is in server.status. Whether the server runs
// at all says server.services, and the panel compares the two.

const (
	// silenceLook is how often KeepAsking asks.
	silenceLook = time.Minute

	// askMemory is what the program that asks the PostgreSQL of a site can have for its data. A site can have taken the place of its
	// PostgreSQL and answer without an end, and so can all of them at once.
	askMemory = 64 << 20
)

// Replaced by tests.
var (
	// askAtOnce is how many PostgreSQL are asked at the same time. Their programs start together, and on a slow server with many sites
	// they would take the time from each other until all seem silent.
	askAtOnce = 10

	// silentEnds is how long a server that is silent has to end by itself when somebody restarts it. What is left of databaseRestart is
	// for the repair of its data at the next start.
	silentEnds = time.Minute
)

// silence is what the looks so far have found.
type silence struct {
	at      time.Time // when the last look began, or zero if there was none that could tell
	first   bool      // that was the first one, so nobody knows what the agent before this one has told
	unknown bool      // the record of the databases cannot be read
	last    []api.SilentServer
	lasting []api.SilentServer // those at the last look and at the one before it
}

// KeepAsking asks the servers of databases whether they answer, when the agent starts and from then on.
func (a *Agent) KeepAsking(ctx context.Context) {
	for {
		a.lookForSilence(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(silenceLook):
		}
	}
}

func (a *Agent) lookForSilence(ctx context.Context) {
	a.mu.Lock()
	before := a.silence // only this changes it
	a.mu.Unlock()
	now := silence{at: a.now(), first: before.at.IsZero()}
	var err error
	if now.last, err = a.silentServers(ctx); ctx.Err() != nil {
		return // the agent is about to end, and nobody has had the time to answer
	}
	if err != nil {
		if !before.unknown {
			slog.Error("cannot tell which servers of databases there are, so nobody asks whether they answer", "error", err)
		}
		now = silence{unknown: true}
	}
	for _, one := range now.last {
		same := func(other api.SilentServer) bool { return isSameServer(one, other) }
		if !slices.ContainsFunc(before.last, same) {
			continue // a restart takes a moment as well
		}
		one.Since = before.at
		now.lasting = append(now.lasting, one)
		if !slices.ContainsFunc(before.lasting, same) { // not each minute: a site decides how long it lasts
			slog.Warn("a server of databases does not answer", "server", one.Kind.String(), "sites", fmt.Sprint(one.Sites))
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.silence = now
}

// isSameServer compares two without the sites of MariaDB, which is there once for all.
func isSameServer(x, y api.SilentServer) bool {
	return x.Kind == y.Kind && (x.Kind == api.MariaDB || slices.Equal(x.Sites, y.Sites))
}

// silentServers asks each server that has a database which is complete. Each has postgresPatience from the moment when it is asked, so
// those that are silent, which a site decides, make a look longer and no other one silent.
func (a *Agent) silentServers(ctx context.Context) (silent []api.SilentServer, err error) {
	dbs, err := a.loadDatabases()
	if err != nil {
		return nil, err
	}
	var ofMariaDB []ident.Domain
	for _, name := range slices.Sorted(maps.Keys(dbs.Databases)) {
		switch db := dbs.Databases[name]; {
		case !db.Complete:
			delete(dbs.Databases, name)
		case db.Kind == api.MariaDB && !slices.Contains(ofMariaDB, db.Site):
			ofMariaDB = append(ofMariaDB, db.Site)
		}
	}
	all, err := a.postgresOutside(dbs)
	if err != nil {
		return nil, err
	}
	var each sync.WaitGroup
	var mariadb bool
	if len(ofMariaDB) > 0 {
		each.Go(func() { mariadb = a.isMariaDBSilent(ctx) })
	}
	postgres, room := make([]bool, len(all)), make(chan struct{}, askAtOnce)
	for i, o := range all {
		each.Go(func() {
			room <- struct{}{}
			defer func() { <-room }()
			ctx, cancel := context.WithTimeout(ctx, postgresPatience)
			defer cancel()
			ask := slices.Concat([]string{prlimit, fmt.Sprintf("--data=%d", askMemory)}, psqlAt(postgresData(o.user), o.uid, "postgres"))
			_, err := a.psql(ctx, besidePostgres(o.postgresOf, ask...), postgresPatience, "SELECT 1")
			postgres[i] = isSilence(err)
		})
	}
	each.Wait()
	if mariadb {
		silent = append(silent, api.SilentServer{Kind: api.MariaDB, Sites: ofMariaDB})
	}
	for i, o := range all {
		if postgres[i] {
			silent = append(silent, api.SilentServer{Kind: api.PostgreSQL, Sites: []ident.Domain{o.site}})
		}
	}
	return silent, nil
}

func (a *Agent) isMariaDBSilent(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, postgresPatience)
	defer cancel()
	_, err := a.runSQL(ctx, dbSetLockWait, "SELECT 1")
	return isSilence(err)
}

// endSilent is for a restart of MariaDB that is about to begin. If it does not answer now and has not ended after silentEnds, it is killed:
// its packagers have systemd wait for ever for that, and the job of the restart then goes on by itself. One that answers is never killed,
// because a slow end is a good one, and neither does anything else here kill one, such as an update. One without room for a connection is
// silent as well, and is killed if it then takes longer. stop ends the watch, once the restart has come to its end.
func (a *Agent) endSilent(ctx context.Context, s databaseServer, p rpc.Progress) (stop func()) {
	if s.kind != api.MariaDB || !a.isMariaDBSilent(ctx) {
		return func() {}
	}
	process := func() (processState, error) {
		states, err := a.mainProcesses(ctx, []string{s.unit})
		return states[s.unit], err
	}
	old, err := process()
	if err != nil {
		slog.Error("cannot tell which process a silent server is, so it is not killed", "server", s.name(), "error", err)
	}
	if old.pid == 0 || !old.running() && old.active != "deactivating" { // it does not run, or repairs its data at its start
		return func() {}
	}
	p(fmt.Sprintf("%s does not answer. If it has not ended after %d seconds, it is killed, and repairs its data when it starts again", s.name(), int(silentEnds.Seconds())))
	ctx, cancel := context.WithCancel(ctx)
	var watch sync.WaitGroup
	watch.Go(func() {
		for wait := silentEnds; ; wait = silentEnds / 20 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			// Only the old process, and only once systemd is ending it: the one after it has another number.
			switch now, err := process(); {
			case err != nil:
				slog.Warn("cannot tell whether a silent server has ended", "server", s.name(), "error", err)
				continue
			case now.pid != old.pid:
				return
			case now.active != "deactivating":
				continue
			}
			p(s.name() + " has not ended, so it is killed now")
			if err := a.systemctl(ctx, "kill", "--kill-whom=main", "--signal=KILL", s.unit); err != nil {
				slog.Error("cannot kill a silent server", "server", s.name(), "error", err)
				continue
			}
			return
		}
	})
	return func() {
		cancel()
		watch.Wait()
	}
}

// mariadbRefusal is an error of MariaDB itself. Those of its client begin with 2, such as 2002 if nobody is at the socket.
var mariadbRefusal = regexp.MustCompile(`ERROR [134]\d{3} \(`)

// isSilence tells whether a server lets the panel in and gets to the end, from what has become of SELECT 1. One that refuses the statement
// does answer. MariaDB also does if it refuses the account of the panel, but not if it has no room for another connection, not even in the
// place that it keeps for the administrator, or is going down. Of PostgreSQL nobody can tell why it has let nobody in, because psql gives
// no code for that: so it counts as silent in any case, also if the site has locked out the administrator, whom its backups need.
func isSilence(err error) bool {
	if err == nil {
		return false
	}
	if refused, ok := errors.AsType[postgresError](err); ok {
		return refused.state == "57014" // it has taken too long
	}
	said := mariadbRefusal.FindString(err.Error())
	return said == "" || strings.HasPrefix(said, "ERROR 1040 ") || strings.HasPrefix(said, "ERROR 1053 ")
}
