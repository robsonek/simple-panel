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
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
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

// silentServers asks each server that has a database which is complete, all at once: a site decides how long its own takes. So all of
// it ends after postgresPatience, however many there are.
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
	mariadb := make(chan error, 1)
	go func() {
		if len(ofMariaDB) == 0 {
			mariadb <- nil
			return
		}
		ctx, cancel := context.WithTimeout(ctx, postgresPatience)
		defer cancel()
		_, err := a.runSQL(ctx, dbSetLockWait, "SELECT 1")
		mariadb <- err
	}()
	failed := eachPostgres(ctx, all, func(ctx context.Context, o outsidePostgres) error {
		ask := slices.Concat([]string{prlimit, fmt.Sprintf("--data=%d", askMemory)}, psqlAt(postgresData(o.user), o.uid, "postgres"))
		_, err := a.psql(ctx, besidePostgres(o.postgresOf, ask...), postgresPatience, "SELECT 1")
		return err
	})
	if isSilence(<-mariadb) {
		silent = append(silent, api.SilentServer{Kind: api.MariaDB, Sites: ofMariaDB})
	}
	for _, o := range all {
		if isSilence(failed[o.user]) {
			silent = append(silent, api.SilentServer{Kind: api.PostgreSQL, Sites: []ident.Domain{o.site}})
		}
	}
	return silent, nil
}

// mariadbRefusal is an error of MariaDB itself. Those of its client begin with 2, such as 2002 if nobody is at the socket.
var mariadbRefusal = regexp.MustCompile(`ERROR [134]\d{3} \(`)

// isSilence tells whether a server lets nobody in or does not get to the end, from what has become of SELECT 1. A server that refuses
// this statement or the account of the panel does answer. But one that has no room for another connection, not even in the place that it
// keeps for the administrator, or that is still repairing its data or going down, is of as little use to a site as one that says nothing.
func isSilence(err error) bool {
	if err == nil {
		return false
	}
	if refused, ok := errors.AsType[postgresError](err); ok {
		return slices.Contains([]string{"53300", "57P03", "57014"}, refused.state) // too many connections, not ready, took too long
	}
	said := mariadbRefusal.FindString(err.Error())
	return said == "" || strings.HasPrefix(said, "ERROR 1040 ") || strings.HasPrefix(said, "ERROR 1053 ")
}
