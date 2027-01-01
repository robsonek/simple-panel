package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// These tests interleave two operations by hand: the second one runs at the worst moment of
// the first. Backups and restores take hours, so everything can happen meanwhile.

// meanwhile runs f once, right before a program that has all of these words in its call. ran is true
// once f has ended. Some programs run at the same time, as two ends of a pipe.
func (s *server) meanwhile(f func(), words ...string) (ran *atomic.Bool) {
	ran = new(atomic.Bool)
	var begun atomic.Bool
	s.before = func(line string) {
		if slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(line, word) }) || !begun.CompareAndSwap(false, true) {
			return
		}
		f()
		ran.Store(true)
	}
	return ran
}

// ask is an operation as the agent runs it for the web process, with its locks.
func ask[Req, Resp any](s *server, h func(context.Context, Req, func(string)) (Resp, error), req Req) error {
	release, err := s.acquireWithin(s.t.Context(), changeLock, time.Second)
	if err != nil {
		return err
	}
	defer release()
	_, err = h(s.t.Context(), req, quiet)
	return err
}

func (s *server) newDB(site, name, user string) error {
	return ask(s, func(ctx context.Context, req api.DBCreate, p func(string)) (api.DBSecret, error) {
		return s.createDatabase(ctx, req, p)
	}, api.DBCreate{Site: domain(s.t, site), Name: dbName(s.t, name), User: dbName(s.t, user)})
}

func (s *server) dropDB(site, name string) error {
	dbs, err := s.loadDatabases()
	if err != nil {
		return err
	}
	return ask(s, func(ctx context.Context, req api.DBDrop, p func(string)) (struct{}, error) {
		return s.dropDatabase(ctx, req, p)
	}, api.DBDrop{Site: domain(s.t, site), Name: dbName(s.t, name), ID: dbs.Databases[name].ID})
}

// lostDatabase is a server whose site a.test had the database shop at its last backup, and
// has deleted it since. b.test is another site.
func lostDatabase(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	s, r, m := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	s.backUp(t)
	if err := s.dropDB("a.test", "shop"); err != nil {
		t.Fatal(err)
	}
	return s, r, m
}

// While a.test is restored, b.test wants the name of a database that a.test had.
func TestARestoreReservesItsDatabases(t *testing.T) {
	s, _, m := lostDatabase(t)
	ran := s.meanwhile(func() {
		for _, name := range [][2]string{{"shop", "other"}, {"other", "shop"}} {
			if err := s.newDB("b.test", name[0], name[1]); err == nil || !strings.Contains(err.Error(), "a.test") || !strings.Contains(err.Error(), "restore") {
				t.Errorf("the database %s with the user %s: %v", name[0], name[1], err)
			}
		}
		if err := s.newDB("b.test", "free", "free"); err != nil {
			t.Errorf("another name: %v", err)
		}
	}, " dump ", "/databases/shop.sql")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if !ran.Load() || s.recorded(t, "shop").Site != domain(t, "a.test") || m.tables["shop"]["orders"] != "one" {
		t.Errorf("ran %v, record %+v, tables %v", ran.Load(), s.recorded(t, "shop"), m.tables)
	}
	// The names are free again after the end, whatever that was.
	s.before = nil
	if err := s.dropDB("a.test", "shop"); err != nil {
		t.Fatal(err)
	}
	m.fail = "CREATE PROCEDURE p"
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet); err == nil {
		t.Fatal("no error")
	}
	m.fail = ""
	if err := s.newDB("b.test", "shop", "shop"); err != nil {
		t.Errorf("after a restore that has failed: %v", err)
	}
}

// takeOver gives a database to another site behind the back of a restore, as somebody could
// who edits the record.
func (s *server) takeOver(m *mariaServer, name, site string) {
	dbs, err := s.loadDatabases()
	if err != nil {
		s.t.Fatal(err)
	}
	dbs.Databases[name] = database{Site: domain(s.t, site), User: dbName(s.t, name), ID: "of-" + site, Complete: true}
	if err := s.saveDatabases(dbs); err != nil {
		s.t.Fatal(err)
	}
	if m.tables[name] == nil {
		m.tables[name] = map[string]string{}
	}
	m.tables[name]["theirs"] = "theirs"
}

// Even if somebody has the name nevertheless, nothing of him changes, and nothing of the site.
func TestARestoreLeavesTheDatabaseOfAnotherSiteAlone(t *testing.T) {
	for _, o := range []RestoreOptions{{}, {Files: true}} {
		s, _, m := backupServer(t)
		s.apply(staticSite(t, "b.test"))
		s.backUp(t)
		s.write("/var/www/a.test/public/index.html", "two")
		if !o.Files {
			if err := s.dropDB("a.test", "shop"); err != nil {
				t.Fatal(err)
			}
		}
		words := []string{" dump ", "--archive"}
		ran := s.meanwhile(func() { s.takeOver(m, "shop", "b.test") }, words...)
		users := func() string { return m.users["shop"] }
		var before string
		var once sync.Once
		s.context = func(_ context.Context, c sysrun.Cmd) {
			if ran.Load() {
				once.Do(func() { before = users() })
			}
		}
		o.Site, o.WithoutBackup = domain(t, "a.test"), true
		err := s.Restore(t.Context(), o, quiet)
		if err == nil || !strings.Contains(err.Error(), "b.test") {
			t.Errorf("%+v: error %v", o, err)
		}
		of := s.recorded(t, "shop")
		if !ran.Load() || of.Site != domain(t, "b.test") || of.ID != "of-b.test" || of.Passwords != 0 || m.tables["shop"]["theirs"] != "theirs" || users() != before {
			t.Errorf("%+v: ran %v, record %+v, tables %v", o, ran.Load(), of, m.tables)
		}
		if got := s.read("/var/www/a.test/public/index.html"); got != "two" {
			t.Errorf("%+v: the site has %q", o, got)
		}
	}
}

// Its own site cannot delete a database either that a restore is about to replace.
func TestADatabaseStaysDuringARestore(t *testing.T) {
	s, _, _ := backupServer(t)
	s.backUp(t)
	ran := s.meanwhile(func() {
		if err := s.dropDB("a.test", "shop"); err == nil || !strings.Contains(err.Error(), "restore") {
			t.Errorf("deletion: %v", err)
		}
	}, " dump ", "--archive")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if !ran.Load() {
		t.Error("nothing was tried")
	}
}

// Both sites had a database of this name, one after the other, and both are restored at once.
func TestTwoRestoresOfTheSameName(t *testing.T) {
	s, r, m := lostDatabase(t)
	if err := s.newDB("b.test", "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	m.tables["shop"]["orders"] = "of b.test"
	s.setClock(r, s.now().Add(time.Hour))
	s.backUp(t)
	if err := s.dropDB("b.test", "shop"); err != nil {
		t.Fatal(err)
	}
	// The newest backup of a.test does not have it any more.
	first := r.repos[localAddress].snapshots[0].ID
	var other error
	ran := s.meanwhile(func() {
		other = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "b.test"), WithoutBackup: true}, quiet)
	}, " dump ", "/databases/shop.sql")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Snapshot: first, WithoutBackup: true})
	if !ran.Load() || other == nil || !strings.Contains(other.Error(), "a.test") {
		t.Errorf("ran %v, the second restore: %v", ran.Load(), other)
	}
	if s.recorded(t, "shop").Site != domain(t, "a.test") || m.tables["shop"]["orders"] != "one" {
		t.Errorf("record %+v, tables %v", s.recorded(t, "shop"), m.tables)
	}
}

// The server loses power in the middle of a restore, and before that is undone, the name
// belongs to somebody else.
func TestUndoingLeavesTheDatabaseOfAnotherSiteAlone(t *testing.T) {
	s, _, m := lostDatabase(t)
	s.before = func(line string) {
		if strings.Contains(line, "sync --file-system") && m.tables["shop"] != nil {
			panic(cutOff{})
		}
	}
	if !crash(func() {
		s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
	}) {
		t.Fatal("not cut off")
	}
	s.before = nil
	afterCrash(s)
	s.takeOver(m, "shop", "b.test")
	if err := s.finishRestores(t.Context()); err != nil {
		t.Error(err)
	}
	if of := s.recorded(t, "shop"); of.Site != domain(t, "b.test") || m.tables["shop"]["theirs"] != "theirs" {
		t.Errorf("record %+v, tables %v", of, m.tables)
	}
	if err := s.checkRestored(t.Context(), domain(t, "a.test")); err != nil {
		t.Errorf("not undone: %v", err)
	}
}

// "restore --all" takes hours. Somebody creates one of the missing sites by hand meanwhile.
func TestRestoreAllLeavesANewSiteAlone(t *testing.T) {
	s, _, _ := backupServer(t)
	s.apply(staticSite(t, "c.test"))
	s.write("/var/www/c.test/public/index.html", "old")
	s.backUp(t)
	for _, name := range []string{"a.test", "c.test"} {
		if err := s.DeleteSite(t.Context(), domain(t, name), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	ran := s.meanwhile(func() {
		s.apply(staticSite(t, "c.test"))
		s.write("/var/www/c.test/public/index.html", "new")
	}, " dump ", "--archive")
	restored, err := s.RestoreAll(t.Context(), "", quiet)
	if err != nil || !ran.Load() || len(restored) != 1 {
		t.Errorf("restored %v, %v", restored, err)
	}
	if got := s.read("/var/www/c.test/public/index.html"); got != "new" {
		t.Errorf("the site that somebody has just created has %q", got)
	}
}

func otherPlace() RemoteConfig {
	config := s3Config()
	config.S3.Prefix = "another"
	return config
}

// Root sets up another remote place while a site is backed up to the present one.
func TestTheRemotePlaceStaysWhileSomethingUsesIt(t *testing.T) {
	s, r, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	setUp := func(when string) {
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace(), Create: true}, quiet); err == nil || !strings.Contains(err.Error(), "running") {
			t.Errorf("%s: %v", when, err)
		}
	}
	r.during = func() { r.during = nil; setUp("during the backup of a site") }
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Fatal(err)
	}
	ran := s.meanwhile(func() { setUp("during a restore") }, " dump ", "--archive")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if !ran.Load() {
		t.Error("nothing was tried")
	}
	s.before = nil
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace(), Create: true}, quiet); err != nil {
		t.Errorf("after that: %v", err)
	}
	if list := s.backups(t, "a.test"); slices.ContainsFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == api.BackupRemote }) {
		t.Errorf("the new place shows the backups of the old one: %+v", list.Snapshots)
	}
}

// Whoever gives the remote place up keeps what is there, and can come back to it.
func TestForgettingTheRemotePlace(t *testing.T) {
	s, r, _ := backupServer(t)
	if err := s.ForgetRemote(t.Context()); err == nil || !strings.Contains(err.Error(), "there is no remote place") {
		t.Errorf("without one: %v", err)
	}
	address := s.remote(t)
	s.backUp(t)
	r.during = func() {
		r.during = nil
		if err := s.ForgetRemote(t.Context()); err == nil || !strings.Contains(err.Error(), "running") {
			t.Errorf("during a backup: %v", err)
		}
	}
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Fatal(err)
	}
	kept := count(r.repos[address], "a.test")
	if place, ok, err := s.RemotePlace(); err != nil || !ok || place != (ForgottenRemote{Address: address}) {
		t.Errorf("%+v, %v, %v", place, ok, err)
	}
	if err := s.ForgetRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	list := s.backups(t, "a.test")
	if len(list.Places) != 1 || slices.ContainsFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Place == api.BackupRemote }) {
		t.Errorf("it is still shown: %+v", list)
	}
	if ok, _ := s.exists(remotePath); ok {
		t.Error("the keys of S3 are still there")
	}
	s.backUp(t)
	if got := count(r.repos[address], "a.test"); got != kept || kept == 0 {
		t.Errorf("%d backups there before, %d now", kept, got)
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err != nil {
		t.Errorf("set up again: %v", err)
	}
	// Nobody has ever said for how long they are kept, and the place has come back with backups in it: nothing goes
	// until somebody does, also if it is given up and comes back.
	if list := s.backups(t, "a.test"); len(list.Places) != 2 || len(list.Snapshots) != kept+3 || !list.Places[1].AsksRetention {
		t.Errorf("afterwards: %d places, %d backups", len(list.Places), len(list.Snapshots))
	}
}

// Settings that nobody can read are no reason to keep the place.
func TestForgettingABrokenRemotePlace(t *testing.T) {
	s, _, _ := backupServer(t)
	s.remote(t)
	s.write(remotePath, "{")
	if place, ok, err := s.RemotePlace(); err != nil || !ok || place.Address != "" {
		t.Errorf("%+v, %v, %v", place, ok, err)
	}
	s.mustRemove(remoteKeyPath)
	if place, _, err := s.RemotePlace(); err != nil || !place.UnknownKey || place.OtherKey {
		t.Errorf("without its key: %+v, %v", place, err)
	}
	if err := s.ForgetRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list := s.backups(t, ""); len(list.Places) != 1 {
		t.Errorf("%+v", list.Places)
	}
}

// While a backup waits to note how it went, its site is deleted and another one gets the name. That one has a number of its own.
func TestTheStateOfABackupIsAboutTheSiteThatIsThereThen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		repos, err := s.repositories()
		if err != nil {
			t.Fatal(err)
		}
		site := domain(t, "a.test")
		release, err := s.acquire(t.Context(), backupStateLock)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- s.recordSiteBackup(repos[0], site, siteOutcome{err: errors.New("no"), busy: true}, quiet)
		}()
		synctest.Wait()
		accts, err := s.loadAccounts()
		if err != nil {
			t.Fatal(err)
		}
		next := accts.NextUID
		accts.Users[ident.DeriveSiteUser(site).String()] = account{site, next}
		accts.NextUID++
		if err := s.saveAccounts(accts); err != nil {
			t.Fatal(err)
		}
		release()
		if err := <-done; err == nil {
			t.Error("no error")
		}
		state, err := s.loadBackupState()
		if err != nil {
			t.Fatal(err)
		}
		if of := state.Places[api.BackupLocal].Sites["a.test"]; of.UID != next || of.Error != "no" {
			t.Errorf("noted for %d: %+v", next, of)
		}
	})
}

// Whatever comes late says nothing about the repository that is there now.
func TestALateResultIsNotRecorded(t *testing.T) {
	s, _, _ := backupServer(t)
	s.remote(t)
	s.backUp(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	old := repos[1]
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace(), Create: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.recordSiteBackup(old, domain(t, "a.test"), siteOutcome{}, quiet); err != nil {
		t.Errorf("a place that is gone is no failure: %v", err)
	}
	s.addSnapshot(old, snapshot{ID: strings.Repeat("e", 64), Host: "a.test", Time: s.now()})
	s.refreshSnapshots(t.Context(), old)
	s.tendRepository(t.Context(), old, true, s.now(), quiet)
	list := s.backups(t, "a.test")
	if remote := list.Places[1]; remote.Site != nil || !remote.Checked.IsZero() {
		t.Errorf("the new place has the state %+v, %+v", remote, remote.Site)
	}
	for _, snap := range list.Snapshots {
		if snap.Place == api.BackupRemote {
			t.Errorf("the new place shows %+v", snap)
		}
	}
}

// The notes about incomplete snapshots are about a repository, wherever that is used.
func TestNotesStayWithTheirRepository(t *testing.T) {
	s, r, _ := backupServer(t)
	remote := s.remote(t)
	s.backUp(t)
	good := r.repos[remote].snapshots[0]
	// A backup in the first repository breaks and is killed, so only the note tells.
	s.setClock(r, s.now().Add(time.Hour))
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.changeSuspects(repos[1], func(all []suspect) []suspect { return append(all, suspect{"a.test", s.now()}) }); err != nil {
		t.Fatal(err)
	}
	bad := madeAt("a.test", "", s.now().Add(time.Second))
	r.repos[remote].snapshots = append(r.repos[remote].snapshots, bad)

	// The other one has a good backup from after that.
	s.setClock(r, s.now().Add(time.Hour))
	other := otherPlace().Address()
	fine := madeAt("a.test", "", s.now())
	r.repos[other] = &fakeRepo{password: r.repos[remote].password, snapshots: []fakeSnapshot{fine}}
	ids := func() (all []string) {
		t.Helper()
		site := domain(t, "a.test")
		snaps, _, err := s.Snapshots(t.Context(), &site, api.BackupRemote)
		if err != nil {
			t.Fatal(err)
		}
		for _, snap := range snaps {
			all = append(all, snap.ID)
		}
		return all
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: otherPlace()}, quiet); err != nil {
		t.Fatal(err)
	}
	if got := ids(); !slices.Equal(got, []string{fine.ID}) {
		t.Errorf("in the other repository: %q", got)
	}
	s.backUp(t)
	if got := ids(); !slices.Contains(got, fine.ID) || len(got) != 2 {
		t.Errorf("a note about one repository has taken a backup from another: %q", got)
	}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err != nil {
		t.Fatal(err)
	}
	if got := ids(); !slices.Equal(got, []string{good.ID}) {
		t.Errorf("back in the first one: %q, want only %s", got, good.ID)
	}
}

// Another repository lies where the known one was, for example from an old disk.
func TestAnotherRepositoryInTheSamePlace(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	key := r.repos[localAddress].password
	r.repos[localAddress] = &fakeRepo{password: key, snapshots: []fakeSnapshot{madeAt("old.test", "", s.now().AddDate(0, 0, -3))}}
	if err := s.RunBackups(t.Context(), quiet); err == nil || !strings.Contains(err.Error(), "sudo simple-panel setup") {
		t.Errorf("error %v", err)
	}
	if _, err := s.SetUpBackups(t.Context(), quiet); err != nil {
		t.Fatal(err)
	}
	list := s.backups(t, "")
	if len(list.Deleted) != 1 || list.Deleted[0].Domain != domain(t, "old.test") || !list.Places[0].LastSuccess.IsZero() {
		t.Errorf("after the setup: %+v", list)
	}
	s.backUp(t)
}

// The list for the panel is read from the repository, and written later.
func TestTheListMissesNothingThatHappensMeanwhile(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	local := repos[0]
	listed := func() (ids []string) {
		for _, snap := range s.backups(t, "a.test").Snapshots {
			ids = append(ids, snap.ID)
		}
		slices.Sort(ids)
		return ids
	}
	there := func() (ids []string) {
		for _, snap := range r.repos[localAddress].snapshots {
			if snap.host == "a.test" {
				ids = append(ids, snap.ID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	once := func(f func()) {
		r.listed = func() { r.listed = nil; f() }
	}
	once(func() {
		if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
			t.Error(err)
		}
	})
	if err := s.refreshSnapshots(t.Context(), local); err != nil {
		t.Fatal(err)
	}
	if got, want := listed(), there(); !slices.Equal(got, want) || len(got) != 2 {
		t.Errorf("after a backup in between: %q, the repository has %q", got, want)
	}
	// Nobody can delete anything while it is read, but right after that.
	found, err := s.contentsOf(t.Context(), local, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.forget(t.Context(), local, there()[:1]); err != nil {
		t.Fatal(err)
	}
	if stale, err := s.changeList(local, &found.notes, func([]snapshot) []snapshot { return found.good }); err != nil || !stale {
		t.Errorf("what was read before a deletion is written after it: %v", err)
	}
	if got, want := listed(), there(); !slices.Equal(got, want) || len(got) != 1 {
		t.Errorf("after a deletion in between: %q, the repository has %q", got, want)
	}
	// It is in the repository before it is in the list, so it must not be there twice.
	r.during = nil
	if err := s.addSnapshot(local, snapshot{ID: there()[0], Host: "a.test", Time: s.now()}); err != nil {
		t.Fatal(err)
	}
	if got := listed(); len(got) != 1 {
		t.Errorf("twice in the list: %q", got)
	}
}

// Somebody looks for the newest backup in the moment in which one breaks. Its snapshot is in
// what he has read, and the mark comes only after that.
func TestABrokenBackupIsNeverTheNewestOne(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	good := r.repos[localAddress].snapshots[0].ID
	s.setClock(r, s.now().Add(time.Hour))
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	local := repos[0]
	if _, err := s.probe(t.Context(), local); err != nil {
		t.Fatal(err)
	}
	inner := s.restic
	s.restic = func(c sysruntest.Call) (sysrun.Result, error) {
		if !slices.Contains(c.Args, "snapshots") {
			return inner(c)
		}
		s.restic = inner
		// Its snapshot is there, but not yet its mark.
		bad := madeAt("a.test", "", s.now())
		r.repos[localAddress].snapshots = append(r.repos[localAddress].snapshots, bad)
		res, err := inner(c)
		if err := s.discard(t.Context(), local, bad.ID); err != nil {
			t.Error(err)
		}
		return res, err
	}
	snaps, err := s.snapshotsIn(t.Context(), local, "a.test")
	if err != nil || len(snaps) != 1 || snaps[0].ID != good {
		t.Errorf("snapshots %+v, %v", snaps, err)
	}
}

// A site is created and backed up while the backup of everything runs.
func TestTheStateOfANewSiteStays(t *testing.T) {
	s, r, _ := backupServer(t)
	r.during = func() {
		r.during = nil
		s.apply(staticSite(t, "new.test"))
		if err := s.RunBackup(t.Context(), domain(t, "new.test"), "", quiet); err != nil {
			t.Error(err)
		}
	}
	s.backUp(t)
	if site := s.backups(t, "new.test").Places[0].Site; site == nil || site.LastSuccess.IsZero() {
		t.Errorf("the panel has forgotten the backup of the new site: %+v", site)
	}
}

// Between the look at the databases of a site and their dump, one is deleted, and another site
// takes its name. Its data must not get into the backup of the first site.
func TestABackupHasNoDatabaseOfAnotherSite(t *testing.T) {
	s, r, m := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	ran := s.meanwhile(func() {
		if err := s.dropDB("a.test", "shop"); err != nil {
			t.Error(err)
		}
		if err := s.newDB("b.test", "shop", "shop"); err != nil {
			t.Error(err)
		}
		m.tables["shop"]["orders"] = "secrets of b.test"
	}, mariadbDump, " shop")
	if err := s.RunBackup(t.Context(), domain(t, "a.test"), "", quiet); err != nil {
		t.Fatal(err)
	}
	snap := r.repos[localAddress].snapshots[0]
	for path, content := range snap.files {
		if strings.Contains(content, "secrets of b.test") {
			t.Errorf("%s of a.test has the data of b.test", path)
		}
	}
	if !ran.Load() || strings.Contains(snap.files["/site.json"], `"shop"`) {
		t.Errorf("ran %v, record %s", ran.Load(), snap.files["/site.json"])
	}
}

// Root sees that something is wrong and has the backups kept for longer, while the nightly run
// is about to delete some.
func TestALongerRetentionCountsAtOnce(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	repo.snapshots = daily(s, "a.test", 40, 1)
	r.listed = func() {
		r.listed = nil
		if err := s.writeFile(file{path: retentionPath, data: []byte("60 days 0 weeks 0 months\n"), mode: 0o600}); err != nil {
			t.Error(err)
		}
	}
	s.backUp(t)
	if n := count(repo, "a.test"); n != 41 {
		t.Errorf("%d backups are left, want all 41", n)
	}
	// And the command waits for a deletion that has begun by the previous rule.
	release, err := s.acquire(t.Context(), expiryLock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := s.SetRetention(ctx, forDays(90), quiet); err == nil || !strings.HasPrefix(s.read(retentionPath), "60 days") {
		t.Errorf("error %v, %s days", err, s.read(retentionPath))
	}
	release()
}

// Root says how many are to be kept while a run reads the place that waits for it. The run notes nothing over that.
func TestAnAnswerDuringARunCounts(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 60, 1)}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
		t.Fatal(err)
	}
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	r.listed = func() {
		r.listed = nil
		if err := s.SetRetention(t.Context(), forDays(14), quiet); err != nil {
			t.Error(err)
		}
	}
	if err := s.expire(t.Context(), repos[1], s.now(), quiet); err != nil {
		t.Fatal(err)
	}
	if of := s.backups(t, "").Places[1]; r.listed != nil || of.AsksRetention {
		t.Errorf("it asks again: %+v", of)
	}
}

// byHand is what root can make in MariaDB without the panel.
var byHand = map[string]func(*mariaServer){
	"a database with a table": func(m *mariaServer) {
		m.tables["shop"], m.definitions["shop"] = map[string]string{"theirs": "theirs"}, map[string]string{}
	},
	"a user for the socket": func(m *mariaServer) { m.accounts["shop@localhost"], m.users["shop"] = "of root", "of root" },
	"a user for 127.0.0.1":  func(m *mariaServer) { m.accounts["shop@127.0.0.1"], m.users["shop"] = "of root", "of root" },
}

// shop tells what MariaDB has with that name.
func (m *mariaServer) shop() string {
	tables, there := m.tables["shop"]
	return fmt.Sprint(there, tables, m.accounts["shop@localhost"], m.accounts["shop@127.0.0.1"])
}

// lostSite is lostDatabase, or a server that has lost all of a.test.
func lostSite(t *testing.T, whole bool) (*server, *mariaServer) {
	t.Helper()
	s, _, m := lostDatabase(t)
	if whole {
		if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
			t.Fatal(err)
		}
	}
	return s, m
}

// Root makes a database or a user by hand after the last look of a restore.
func TestARestoreLeavesAloneWhatRootHasMade(t *testing.T) {
	for _, whole := range []bool{false, true} {
		for what, make := range byHand {
			for _, at := range []string{"CREATE DATABASE `shop`", "CREATE USER `shop`"} {
				if strings.Contains(at, "USER") && strings.Contains(what, "database") {
					continue // it is there by then
				}
				s, m := lostSite(t, whole)
				ran, want := false, ""
				m.during = func(statement string) error {
					if !ran && strings.HasPrefix(statement, at) {
						ran = true
						only := &mariaServer{accounts: map[string]string{}, users: map[string]string{}, tables: map[string]map[string]string{}, definitions: map[string]map[string]string{}}
						make(only)
						want = only.shop()
						make(m)
					}
					return nil
				}
				name := fmt.Sprintf("%s at %q, the whole site: %v", what, at, whole)
				err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
				if err == nil || !strings.Contains(err.Error(), "which the panel has not created") || !ran {
					t.Errorf("%s: ran %v, error %v", name, ran, err)
				}
				if got := m.shop(); got != want {
					t.Errorf("%s: MariaDB has %s, want only what root has made, %s", name, got, want)
				}
				if dbs, _ := s.loadDatabases(); len(dbs.Databases) > 0 {
					t.Errorf("%s: the record has %v", name, dbs.Databases)
				}
				if left, _ := s.loadJournal(domain(t, "a.test")); left != nil {
					t.Errorf("%s: a journal is left", name)
				}
			}
		}
	}
}

// The server loses power at each statement with which a restore creates a database. Everything
// of the restore goes, and nothing that root makes before it is undone.
func TestACutOffRestoreRemovesOnlyItsOwn(t *testing.T) {
	statements := []string{"CREATE DATABASE `shop`", "CREATE USER `shop`@`localhost`", "CREATE USER `shop`@`127.0.0.1`", "GRANT ALL PRIVILEGES ON `shop`", "RENAME TABLE"}
	for _, whole := range []bool{false, true} {
		for i, at := range statements {
			for what, make := range byHand {
				s, m := lostSite(t, whole)
				m.during = func(statement string) error {
					if strings.HasPrefix(statement, at) {
						m.during = nil
						panic(cutOff{})
					}
					return nil
				}
				if !crash(func() {
					s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
				}) {
					t.Fatalf("not cut off at %s", at)
				}
				afterCrash(s)
				// Only what does not exist yet can be made by hand.
				free := i == 0 || i == 1 && what != "a database with a table" || i == 2 && what == "a user for 127.0.0.1"
				want := (&mariaServer{}).shop()
				if free {
					only := &mariaServer{accounts: map[string]string{}, users: map[string]string{}, tables: map[string]map[string]string{}, definitions: map[string]map[string]string{}}
					make(only)
					want = only.shop()
					make(m)
				}
				if err := s.finishRestores(t.Context()); err != nil {
					t.Errorf("cut off at %s: %v", at, err)
				}
				if got := m.shop(); got != want {
					t.Errorf("cut off at %s, then %s (%v), the whole site: %v: MariaDB has %s, want %s", at, what, free, whole, got, want)
				}
				if dbs, _ := s.loadDatabases(); len(dbs.Databases) > 0 {
					t.Errorf("cut off at %s: the record has %v", at, dbs.Databases)
				}
			}
		}
	}
}

// Whoever asks for the deletion of a site still gets rid of all of it.
func TestDeletionAfterACutOffRestore(t *testing.T) {
	s, m := lostSite(t, true)
	m.during = func(statement string) error {
		if strings.HasPrefix(statement, "RENAME TABLE") {
			m.during = nil
			panic(cutOff{})
		}
		return nil
	}
	if !crash(func() {
		s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
	}) {
		t.Fatal("not cut off")
	}
	afterCrash(s)
	if err := s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet); err != nil {
		t.Fatal(err)
	}
	if got := m.shop(); got != (&mariaServer{}).shop() || len(m.tables) > 0 {
		t.Errorf("left: %s, %v", got, m.tables)
	}
}

// Other sites are backed up all the time while somebody looks for a backup of this one.
func TestBackupsOfOtherSitesDoNotStopASearch(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	readings := 0
	r.listed = func() {
		readings++
		id := fmt.Sprintf("%064x", 5000+readings)
		if err := s.addSnapshot(repos[0], snapshot{ID: id, Host: "b.test", Time: s.now()}); err != nil {
			t.Error(err)
		}
	}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	if readings != 1 {
		t.Errorf("the repository was read %d times", readings)
	}
}

// Somebody has copied the local repository to the storage and uses both.
func TestNotesOfACopyAreItsOwn(t *testing.T) {
	s, r, _ := backupServer(t)
	s.backUp(t)
	local := r.repos[localAddress]
	r.repos[remoteAddress] = &fakeRepo{password: local.password, id: local.identity(), snapshots: slices.Clone(local.snapshots)}
	if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err != nil {
		t.Fatal(err)
	}
	repos, err := s.repositories()
	if err != nil {
		t.Fatal(err)
	}
	s.setClock(r, s.now().Add(time.Hour))
	if err := s.changeSuspects(repos[0], func(all []suspect) []suspect { return append(all, suspect{"a.test", s.now()}) }); err != nil {
		t.Fatal(err)
	}
	s.setClock(r, s.now().Add(time.Hour))
	good := madeAt("a.test", "", s.now())
	r.repos[remoteAddress].snapshots = append(r.repos[remoteAddress].snapshots, good)
	site := domain(t, "a.test")
	snaps, _, err := s.Snapshots(t.Context(), &site, api.BackupRemote)
	if err != nil || len(snaps) != 2 || snaps[1].ID != good.ID {
		t.Errorf("a note about the local repository hides backups in the remote one: %+v, %v", snaps, err)
	}
}

// The command of the agent goes on if the agent is stopped, so it must not be the one that
// waits.
func TestARestoreFromThePanelDoesNotBeginLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		s.backUp(t)
		release, err := s.changePlaces(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		err = s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true, NoWait: true}, quiet)
		if err == nil || !strings.Contains(err.Error(), "being set up") || time.Since(began) > 2*restoreTurn {
			t.Errorf("after %s: %v", time.Since(began), err)
		}

		// The agent waits instead, as long as somebody waits for it.
		s.reset()
		time.AfterFunc(time.Minute, release)
		if _, err := s.restoreBackup(rpc.Attached(t.Context(), t.Context()), restoreRequest(t), quiet); err != nil {
			t.Errorf("once the place is free: %v", err)
		}
		if lines := strings.Join(s.lines(), "\n"); !strings.Contains(lines, "backup restore --no-wait") {
			t.Errorf("no restore was started: %s", lines)
		}
		if release, err = s.changePlaces(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer release()
		s.reset()
		client, leave := context.WithCancel(t.Context())
		time.AfterFunc(time.Minute, leave)
		if _, err := s.restoreBackup(rpc.Attached(t.Context(), client), restoreRequest(t), quiet); err == nil || len(s.lines()) > 0 {
			t.Errorf("the client has left: %v, %q", err, s.lines())
		}
	})
}

func TestAnUnreadableJournalIsNamed(t *testing.T) {
	s, _, _ := backupServer(t)
	s.apply(staticSite(t, "b.test"))
	path := filepath.Join(journalDir(domain(t, "gone.test")), journalFile)
	if err := os.MkdirAll(s.at(filepath.Dir(path)), 0o700); err != nil {
		t.Fatal(err)
	}
	s.write(path, "{")
	err := s.newDB("b.test", "free", "free")
	wantErr(t, err, rpc.CodeConflict)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("error %v", err)
	}
	if dbs, _ := s.loadDatabases(); len(dbs.Databases) != 1 {
		t.Errorf("it was created nevertheless: %v", dbs.Databases)
	}
}
