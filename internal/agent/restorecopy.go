package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// "restic dump" asks for one small file after the other, and a remote place answers each time
// only after a while: a site with 50,000 files would take an hour. "restic copy" fetches whole
// packs, several at a time. So a restore from a remote place first copies the one snapshot into
// a repository on this server that is only for this, and reads that.
//
// It is only a short cut: if it cannot be taken, the remote place is read directly.
//
// The copy is in the directory of the journal. So nobody but root gets there, two restores have
// each its own, and whatever removes the journal after an interruption, removes the copy as well.
// Its password is only in the memory of this process: what a crash leaves is of no use to anybody.

const (
	copyName = "copy" // in journalDir

	// sandboxCopy is where restic finds it. In the messages of restic, this name tells a problem
	// of the copy from one of the remote place.
	sandboxCopy = "/copy"
)

func copyDir(domain ident.Domain) string { return filepath.Join(journalDir(domain), copyName) }

// damagedBackup is what restic says about data that is not as it should be, or not there.
var damagedBackup = regexp.MustCompile(`(?i)verification failed|does not exist|not found|invalid data|corrupt|mismatch`)

// copyError means that the copy of a backup cannot be read.
type copyError struct{ err error }

func (e *copyError) Error() string { return e.err.Error() }
func (e *copyError) Unwrap() error { return e.err }

// fetchAll brings everything of a snapshot that a restore needs to this server, next to what is
// there.
func (a *Agent) fetchAll(ctx context.Context, r *repository, snap snapshot, record *siteRecord, j *restoreJournal, uid int, p rpc.Progress) error {
	defer a.dropCopy(j.Site)
	var near *repository
	nearSnap := snap
	// A database is one large file, and restic reads that fast. If only databases are wanted, all
	// the files would come along for nothing.
	if r.remote != nil && j.Files {
		p("Fetching the backup from the remote place")
		id, copied, err := a.copySnapshot(ctx, r, snap, record, j, p)
		if err != nil {
			return fmt.Errorf("the backup could not be fetched: %w", err)
		}
		if copied != nil {
			near, nearSnap.ID = copied, id
		}
	}
	read := func(from func(*repository, snapshot) error) error {
		if near == nil {
			return from(r, snap)
		}
		err := from(near, nearSnap)
		if err == nil || ctx.Err() != nil {
			return err
		}
		_, unreadable := errors.AsType[*copyError](err)
		full, isFull := errors.AsType[*noSpace](err)
		if !unreadable && !isFull {
			return err
		}
		near = nil
		a.dropCopy(j.Site)
		if isFull && a.needSpace(full.path, 0) != nil {
			return err // it is not because of the copy
		}
		a.sayDirect(p, err)
		return from(r, snap)
	}
	if j.Files {
		p("Fetching the files")
		if err := read(func(r *repository, snap snapshot) error { return a.fetchFiles(ctx, r, snap, j, uid) }); err != nil {
			return fmt.Errorf("the files could not be restored: %w", err)
		}
	}
	for i := range record.Databases {
		db := &record.Databases[i]
		if db.Kind == api.PostgreSQL {
			continue
		}
		p("Fetching the database " + db.Name.String())
		if err := read(func(r *repository, snap snapshot) error { return a.fetchDatabase(ctx, r, snap, db, j) }); err != nil {
			return fmt.Errorf("the database %s could not be restored: %w", db.Name, err)
		}
	}
	spec, _, err := a.createdSite(j.Site)
	if err != nil {
		return err
	}
	// Whatever somebody has left in the one of the site goes with every restore of databases, also if the backup has none there
	// and the panel lists none: one with a database that it does not know stays when the last of the others is deleted.
	has, err := a.hasPostgres(spec)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(record.Databases, func(db databaseRecord) bool { return db.Kind == api.PostgreSQL }) || j.EmptyRedis && has {
		return a.fetchPostgres(ctx, record, j, read, p)
	}
	return nil
}

func (a *Agent) sayDirect(p rpc.Progress, why error) {
	slog.Warn("a restore reads the remote place directly", "error", why)
	p("The backup cannot be read from a copy on this server, so it is read directly from the remote place. With many files, this takes longer. The reason: " + plain(why))
}

// copySnapshot copies a snapshot of a remote repository to this server, and returns where it is
// and its ID there. If that is not possible for a reason that has nothing to do with the remote
// place, it says so and returns nil. The caller has the lock of the site, and calls dropCopy in
// the end.
func (a *Agent) copySnapshot(ctx context.Context, r *repository, snap snapshot, record *siteRecord, j *restoreJournal, p rpc.Progress) (id string, to *repository, err error) {
	to, err = a.newCopy(ctx, r, snap, record, j)
	if err == nil {
		release, busy := a.lockRepository(ctx, r, syscall.LOCK_SH, repositoryLockWait)
		if busy != nil {
			return "", nil, busy
		}
		id, err = a.fillCopy(ctx, r, to, snap, p)
		release()
	}
	if err == nil {
		return id, to, nil
	}
	a.dropCopy(j.Site)
	if ctx.Err() != nil || r.damaged(err) {
		return "", nil, err
	}
	// Whatever restic says, this tells whether the place answers and the key is right.
	if _, gone := a.probe(ctx, r); gone != nil {
		return "", nil, gone
	}
	a.sayDirect(p, err)
	return "", nil, nil
}

// damaged reports whether a copy has failed because of the data in the remote place.
func (r *repository) damaged(err error) bool {
	message := err.Error()
	return strings.HasPrefix(message, r.title()) && damagedBackup.MatchString(message) && !strings.Contains(message, sandboxCopy+"/")
}

// newCopy makes an empty repository for a copy, if there is room.
func (a *Agent) newCopy(ctx context.Context, r *repository, snap snapshot, record *siteRecord, j *restoreJournal) (*repository, error) {
	if err := a.roomForCopy(record, snap); err != nil {
		return nil, err
	}
	dir := copyDir(j.Site)
	to := &repository{password: newRecoveryKey(), dir: filepath.Join(dir, "repository"), cache: filepath.Join(dir, "cache")}
	for _, path := range []string{dir, to.dir, to.cache, filepath.Join(resticCacheDir, r.id)} {
		if err := a.ensureDir(path, 0o700, 0, 0); err != nil {
			return nil, err
		}
	}
	_, err := a.restic(ctx, to, probeTimeout, "init")
	return to, err
}

// roomForCopy refuses a copy that would take the space which the files and tables need.
// Compressed it is smaller, but nobody knows by how much.
func (a *Agent) roomForCopy(record *siteRecord, snap snapshot) error {
	_, total, err := a.space(a.at(restoreDir))
	if err != nil {
		return err
	}
	files, dumps := roomOf(record, snap)
	need := uint64(max(0, snap.Size))
	for path, more := range map[string]uint64{webDir: files, "/var/lib": 2 * dumps} {
		_, other, err := a.space(a.at(path))
		if err != nil {
			return err
		}
		if other == total { // the same disk, or one as large, and then this is only too careful
			need += more
		}
	}
	return a.needSpace(restoreDir, need)
}

// fillCopy copies a snapshot and returns its ID in the copy. restic checks everything that it
// reads. It takes no lock in the remote place, as with every other command that only reads.
func (a *Agent) fillCopy(ctx context.Context, r, to *repository, snap snapshot, p rpc.Progress) (id string, err error) {
	watched, stop := a.watchSpace(ctx, reserve, backupVarDir)
	defer stop()
	c := a.resticCopy(r, to, snap.ID)
	c.Stdout = &lineWriter{line: tellProgress(p)}
	res, err := a.run.Run(watched, c)
	if err != nil {
		return "", spaceError(watched, r.explain(err, res.Stderr))
	}
	// restic is content if there is no such snapshot. The one that it makes has another ID.
	out, err := a.restic(ctx, to, probeTimeout, "snapshots", "--json", "--no-lock")
	if err != nil {
		return "", err
	}
	var found []struct{ ID string }
	if err := json.Unmarshal([]byte(out), &found); err != nil || len(found) != 1 || !resticID.MatchString(found[0].ID) {
		return "", fmt.Errorf("restic has not copied the backup: %w", cmp.Or(err, errors.New("it is missing")))
	}
	return found[0].ID, nil
}

var copyProgress = regexp.MustCompile(`^\[[0-9:]+\] +(\d+)\.\d+% `)

// tellProgress passes on how far restic has got, which it says three times a minute, at most
// once for every tenth.
func tellProgress(p rpc.Progress) func(line string) {
	last := 0
	return func(line string) {
		m := copyProgress.FindStringSubmatch(line)
		if m == nil {
			return
		}
		if percent, err := strconv.Atoi(m[1]); err == nil && percent >= last+10 && percent < 100 {
			last = percent
			p(fmt.Sprintf("Fetched %d %% of the backup", percent))
		}
	}
}

// dropCopy deletes the copy of a backup, which can be large. If that fails, it goes with the
// journal. The caller has the lock of the site.
func (a *Agent) dropCopy(domain ident.Domain) {
	if err := a.removeCopy(domain); err != nil {
		slog.Error("the copy of a backup is not deleted yet", "site", domain.String(), "error", err)
	}
}

func (a *Agent) removeCopy(domain ident.Domain) error {
	return os.RemoveAll(a.at(copyDir(domain)))
}
