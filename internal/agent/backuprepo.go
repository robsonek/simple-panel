package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	resticProgram = "/usr/bin/restic"
	sshKeygen     = "/usr/bin/ssh-keygen"
	sshKeyscan    = "/usr/bin/ssh-keyscan"

	// Where restic finds things in its sandbox.
	sandboxRepository = "/repository"
	sandboxFiles      = "/files"
	sandboxDatabases  = "/databases"
	sandboxRecord     = "/site.json"

	// probeTimeout is how long a repository may take for a small answer. restic
	// itself would try again for 15 minutes, also if the credentials are wrong.
	probeTimeout = time.Minute

	// listTimeout is for everything that reads only what is about snapshots.
	listTimeout = 15 * time.Minute

	// Every change of a repository on the way needs its turn, and restic asks again.
	retryLock = "20m"
)

// repositoryLockWait is how long a command waits for its turn. Replaced by tests.
var repositoryLockWait = 10 * time.Minute

// RemoteConfig says where the remote repository is. Exactly one of S3 and SFTP is
// set. It has secrets.
type RemoteConfig struct {
	S3   *S3Config   `json:",omitempty"`
	SFTP *SFTPConfig `json:",omitempty"`
	// AppendOnly: this server must not and maybe cannot delete anything there.
	AppendOnly bool
	// Repository is the ID of the repository that was there when it was set up.
	Repository string `json:",omitempty"`
}

type S3Config struct {
	Endpoint, Bucket, Prefix, Region string
	AccessKey, SecretKey             string
}

type SFTPConfig struct {
	User, Host, Path string
	Port             int
}

var (
	bucketName  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	keyPrefix   = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
	regionName  = regexp.MustCompile(`^[A-Za-z0-9-]{1,50}$`)
	sftpUser    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	hostName    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)
	sftpPath    = regexp.MustCompile(`^/?[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
	accessKeyID = regexp.MustCompile(`^[!-~]{1,256}$`)
)

// Check says what is wrong with the address of a repository. It does not repeat
// secrets.
func (c RemoteConfig) Check() error {
	switch {
	case (c.S3 == nil) == (c.SFTP == nil):
		return errors.New("choose either S3 or SFTP")
	case c.S3 != nil:
		return c.S3.check()
	}
	return c.SFTP.check()
}

func (c *S3Config) check() error {
	u, err := url.Parse(c.Endpoint)
	switch {
	case err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "":
		return errors.New("the endpoint must be an address such as https://s3.eu-central-1.amazonaws.com, without the bucket")
	case !bucketName.MatchString(c.Bucket):
		return errors.New("this is not the name of a bucket")
	case c.Prefix != "" && !keyPrefix.MatchString(c.Prefix):
		return errors.New("the prefix can have letters, digits, . _ - and / between its parts")
	case c.Region != "" && !regionName.MatchString(c.Region):
		return errors.New("this is not the name of a region")
	case !accessKeyID.MatchString(c.AccessKey):
		return errors.New("the access key is missing or has characters that it cannot have")
	case !accessKeyID.MatchString(c.SecretKey):
		return errors.New("the secret key is missing or has characters that it cannot have")
	}
	return nil
}

func (c *SFTPConfig) check() error {
	switch {
	case !sftpUser.MatchString(c.User):
		return errors.New("this is not a user name")
	case !hostName.MatchString(c.Host) && net.ParseIP(c.Host) == nil:
		return errors.New("this is not the name or address of a server")
	case c.Port < 1 || c.Port > 65535:
		return errors.New("the port must be a number from 1 to 65535")
	case !sftpPath.MatchString(c.Path):
		return errors.New("the directory can have letters, digits, . _ - and / between its parts")
	}
	return nil
}

// repository is a place for backups together with everything that opens it.
type repository struct {
	place    string // api.BackupLocal or api.BackupRemote
	password string
	remote   *RemoteConfig // nil for one on this server
	// dir and cache are set for the copy of a backup, see restorecopy.go.
	dir, cache string
	// For SFTP, files of root.
	key, knownHosts string
	// id is the ID that restic gave it, as far as it is known. See backuprecords.go.
	id string
	// broken is why nothing can be done there, because the settings cannot be read.
	broken error
}

// Address is where the backups go, in the notation of restic. It has nothing secret.
func (c RemoteConfig) Address() string {
	return (&repository{place: api.BackupRemote, remote: &c}).address()
}

func (r *repository) address() string {
	switch {
	case r.dir != "":
		return sandboxCopy
	case r.remote == nil:
		return sandboxRepository
	case r.remote.S3 != nil:
		c := r.remote.S3
		return "s3:" + strings.TrimRight(c.Endpoint, "/") + "/" + path.Join(c.Bucket, c.Prefix)
	}
	c := r.remote.SFTP
	// The second slash belongs to an absolute path. Others begin at the home directory.
	return "sftp://" + c.User + "@" + net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) + "/" + c.Path
}

// title is how messages call the repository.
func (r *repository) title() string {
	if r.dir != "" {
		return "the copy on this server"
	}
	return "the " + r.place + " repository"
}

func (r *repository) appendOnly() bool { return r.remote != nil && r.remote.AppendOnly }

func (r *repository) lock() string { return "/run/simple-panel-backup-" + r.place + ".lock" }

// hide takes everything secret about a repository out of a message.
func (r *repository) hide(message string) string {
	secrets := []string{r.password}
	if r.remote != nil && r.remote.S3 != nil {
		secrets = append(secrets, r.remote.S3.SecretKey, r.remote.S3.AccessKey)
	}
	for _, secret := range secrets {
		message = strings.ReplaceAll(message, secret, "[hidden]")
	}
	return message
}

func (a *Agent) readKey(path string) (string, error) {
	data, err := os.ReadFile(a.at(path))
	// Somebody may have typed it, to use the repository of an earlier server.
	key := NormalizeRecoveryKey(string(data))
	if err == nil && key == "" {
		err = fmt.Errorf("%s is empty", path)
	}
	return key, err
}

func (a *Agent) localRepository() (*repository, error) {
	r := &repository{place: api.BackupLocal}
	var err error
	if r.password, err = a.readKey(localKeyPath); err != nil {
		return r, err
	}
	state, err := a.loadBackupState()
	if err != nil {
		slog.Error("the state of the backups cannot be read", "error", err)
		return r, nil
	}
	r.id = state.place(api.BackupLocal).Repository
	return r, nil
}

// remoteRepository returns nil if none is set up. If its settings cannot be read, it is
// broken, and everything that opens it says so: that must not stop the local backups.
func (a *Agent) remoteRepository() *repository {
	config := new(RemoteConfig)
	r := &repository{place: api.BackupRemote, remote: config, key: sftpKeyPath, knownHosts: sftpHostsPath}
	if state, err := a.loadBackupState(); err == nil {
		r.id = state.place(api.BackupRemote).Repository // if the settings do not tell
	}
	ok, err := a.readJSON(remotePath, config)
	if err == nil && !ok {
		return nil
	}
	if err == nil {
		if err = config.Check(); err != nil {
			err = fmt.Errorf("%s: %w", remotePath, err)
		}
	}
	if err == nil {
		r.id = cmp.Or(config.Repository, r.id)
		r.password, err = a.readKey(remoteKeyPath)
	}
	if err != nil {
		r.broken = fmt.Errorf("its settings cannot be read. Run \"sudo simple-panel backup setup\" again: %w", err)
	}
	return r
}

// repositories returns the local repository and, if there is one, the remote one. The caller
// holds placesLock, see usePlaces.
func (a *Agent) repositories() ([]*repository, error) {
	if err := a.backupsReady(); err != nil {
		return nil, err
	}
	local, err := a.localRepository()
	if err != nil {
		return nil, err
	}
	if remote := a.remoteRepository(); remote != nil {
		return []*repository{local, remote}, nil
	}
	return []*repository{local}, nil
}

// repositoriesAt returns the repository in one place, or all if that is empty.
func (a *Agent) repositoriesAt(place string) ([]*repository, error) {
	repos, err := a.repositories()
	if err != nil || place == "" {
		return repos, err
	}
	repos = slices.DeleteFunc(repos, func(r *repository) bool { return r.place != place })
	if len(repos) == 0 {
		return nil, rpc.Conflict("no remote repository is set up on this server; run \"sudo simple-panel backup setup\" there")
	}
	return repos, nil
}

// emptySandbox are the options of bubblewrap for a program of root that is to see nothing
// of the server but the programs, and to have no rights over the files of others.
func emptySandbox() []string {
	return []string{
		"--unshare-ipc", "--unshare-pid", "--unshare-uts", "--unshare-cgroup-try",
		"--die-with-parent", "--new-session",
		"--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--dev", "/dev", "--cap-drop", "ALL",
	}
}

// source is a file or directory of this server that a backup reads.
type source struct{ path, as string }

// resticCommand returns the call of restic in its sandbox.
//
// restic runs as root, because it has to read everything of a site, and opens files
// by their paths, which the site can change at the same time: with a link in the
// place of a directory, root would read files from elsewhere into the backup, and
// the site would get them with a restore. So restic sees nothing but the directory
// of the site, read-only, and what it needs itself. It has no /proc, which would
// show the environment of processes of root, and it can read every file, but not
// write to any that belongs to somebody else.
//
// The password and the keys are in the environment, which nothing in the sandbox can
// read. ssh wants its key in a file. It is in a directory with a name that nobody can
// guess, and the parent of that cannot be listed through a link, because restic does
// not follow one at the end of a path.
func (a *Agent) resticCommand(r *repository, sources []source, args ...string) sysrun.Cmd {
	return a.resticCall(r, nil, sources, args...)
}

// resticCopy returns the call of restic that copies a snapshot from a remote repository into
// one on this server. What restic keeps in its cache about that one goes with it, and the cache of
// the other one is used as always.
func (a *Agent) resticCopy(from, to *repository, id string) sysrun.Cmd {
	return a.resticCall(from, to, nil, "copy", "--no-lock", id)
}

// resticCall is resticCommand, or resticCopy if to is not nil.
func (a *Agent) resticCall(r, to *repository, sources []source, args ...string) sysrun.Cmd {
	sandbox := append(emptySandbox(), "--hostname", a.lockName(), "--cap-add", "CAP_DAC_READ_SEARCH", "--bind", a.at(resticTempDir), "/tmp")
	env := []string{"TMPDIR=/tmp", "HOME=/tmp", "RESTIC_PROGRESS_FPS=0.05"}
	run := []string{resticProgram}
	if to == nil {
		env = append(env, "RESTIC_PASSWORD="+r.password)
		run = append(run, "-r", r.address())
	} else {
		env = append(env, "RESTIC_PASSWORD="+to.password, "RESTIC_FROM_PASSWORD="+r.password)
		run = append(run, "-r", to.address(), "--from-repo", r.address())
		sandbox = append(sandbox, "--bind", a.at(to.dir), to.address())
	}
	run = append(run, "--retry-lock", retryLock)
	if r.remote == nil {
		sandbox = append(sandbox, "--unshare-net", "--bind", a.at(cmp.Or(r.dir, localRepository)), r.address())
		run = append(run, "--no-cache")
	} else {
		for _, file := range []string{"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/passwd", "/etc/ssl/certs", "/etc/ssl/openssl.cnf"} {
			sandbox = append(sandbox, "--ro-bind-try", file, file)
		}
		if to == nil {
			sandbox = append(sandbox, "--bind", a.at(resticCacheDir), "/cache")
		} else {
			sandbox = append(sandbox, "--bind", a.at(to.cache), "/cache", "--bind", a.at(filepath.Join(resticCacheDir, r.id)), "/cache/"+r.id)
		}
		run = append(run, "--cache-dir", "/cache", "--cleanup-cache")
	}
	if r.remote != nil && r.remote.S3 != nil {
		s3 := r.remote.S3
		env = append(env, "AWS_ACCESS_KEY_ID="+s3.AccessKey, "AWS_SECRET_ACCESS_KEY="+s3.SecretKey)
		if s3.Region != "" {
			env = append(env, "AWS_DEFAULT_REGION="+s3.Region)
		}
	}
	if r.remote != nil && r.remote.SFTP != nil {
		dir := "/" + rand.Text()
		sandbox = append(sandbox, "--ro-bind", a.at(r.key), dir+"/key", "--ro-bind", a.at(r.knownHosts), dir+"/known_hosts")
		run = append(run, "-o", "sftp.args=-F none -i "+dir+"/key -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes"+
			" -o UserKnownHostsFile="+dir+"/known_hosts -o ConnectTimeout=20 -o ServerAliveInterval=30")
	}
	for _, s := range sources {
		sandbox = append(sandbox, "--ro-bind", a.at(s.path), s.as)
	}
	return sysrun.Cmd{Path: bubblewrap, Args: slices.Concat(sandbox, []string{"--"}, run, args), Env: env}
}

// restic runs a command that answers with little text. A failure tells what restic
// complained about, without secrets.
func (a *Agent) restic(ctx context.Context, r *repository, limit time.Duration, args ...string) (string, error) {
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	res, err := a.run.Run(limited, a.resticCommand(r, nil, args...))
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		err = fmt.Errorf("no answer within %s", strings.TrimSuffix(limit.String(), "0s"))
	}
	return res.Stdout, r.explain(err, res.Stderr)
}

// explain adds the last thing that restic has said to an error.
func (r *repository) explain(err error, said string) error {
	if err == nil {
		return nil
	}
	lines := strings.Split(tail(said), "\n")
	// The last line may be a hint, such as the address of the repository.
	last := lines[len(lines)-1]
	for _, line := range lines {
		if strings.HasPrefix(line, "Fatal: ") {
			last = strings.TrimPrefix(line, "Fatal: ")
		}
	}
	last = retrying.ReplaceAllString(last, "")
	var exit *sysrun.ExitError
	if last == "" {
		return fmt.Errorf("%s: %w", r.title(), err)
	}
	if errors.As(err, &exit) {
		return fmt.Errorf("%s: %s%w", r.title(), r.hide(last), quietly{exit})
	}
	return fmt.Errorf("%s: %w: %s", r.title(), err, r.hide(last))
}

// retrying is what restic says before the reason of a failure that it does not give up on.
var retrying = regexp.MustCompile(`^\w+\([^)]*\) returned error, retrying after [^:]+: (\w+: )?`)

// quietly keeps an error in the chain without saying anything about it. A program
// that is wrapped by the sandbox has an exit status that means nothing to a user.
type quietly struct{ err error }

func (quietly) Error() string   { return "" }
func (q quietly) Unwrap() error { return q.err }

// repositoryState is what probe finds.
type repositoryState int

const (
	repositoryUnknown  repositoryState = iota // it does not answer as expected
	repositoryOpen                            // the password is right
	repositoryMissing                         // there is none, but one could be made
	repositoryOtherKey                        // the password is wrong
	repositoryAnother                         // it is not the one that was set up
)

// anotherRepository means that somebody has put another repository in the place of the one that
// was set up. What is recorded here says nothing about it.
type anotherRepository struct{ r *repository }

func (e *anotherRepository) Error() string {
	command := "simple-panel setup"
	if e.r.remote != nil {
		command = "simple-panel backup setup"
	}
	return "in the place of " + e.r.title() + " there is another one now than the one that was set up. If that is right, run: sudo " + command
}

// probe finds out whether a repository can be opened. The error is nil only if it can. A
// lock is no obstacle, see backuplocks.go.
func (a *Agent) probe(ctx context.Context, r *repository) (repositoryState, error) {
	if r.broken != nil {
		return repositoryUnknown, r.broken
	}
	out, err := a.restic(ctx, r, probeTimeout, "cat", "config", "--no-lock")
	var exit *sysrun.ExitError
	switch {
	case err == nil:
		var config struct{ ID string }
		if err := json.Unmarshal([]byte(out), &config); err != nil || !resticID.MatchString(config.ID) {
			return repositoryUnknown, fmt.Errorf("%s does not tell its ID: %w", r.title(), cmp.Or(err, errors.New("it is missing")))
		}
		if r.id != "" && r.id != config.ID {
			return repositoryAnother, &anotherRepository{r}
		}
		r.id = config.ID
		return repositoryOpen, nil
	case errors.As(err, &exit) && exit.Code == 10:
		return repositoryMissing, err
	case errors.As(err, &exit) && exit.Code == 12:
		return repositoryOtherKey, err
	}
	return repositoryUnknown, err
}

// lockRepository takes the lock of a repository, see backup.go. how is
// syscall.LOCK_SH or syscall.LOCK_EX.
func (a *Agent) lockRepository(ctx context.Context, r *repository, how int, wait time.Duration) (release func(), err error) {
	if r.dir != "" {
		return func() {}, nil // only the restore that has made it knows its password
	}
	limited, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	release, err = a.acquireAs(limited, r.lock(), how)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		err = fmt.Errorf("%s is busy with something else", r.title())
	}
	return release, err
}

// snapshot is a backup of a site or of the panel.
type snapshot struct {
	ID     string
	Host   string // the domain of the site, or panelHost
	Time   time.Time
	Size   int64
	Added  int64  `json:",omitempty"` // what the repository has got by it, compressed; 0 also if not known
	Reason string `json:",omitempty"` // api.BackupBeforeRestore, api.BackupBeforeDeletion or ""
	Server string `json:",omitempty"` // of the panel's own: which server made it, see serverID
	// Lacking: it has everything of the site but a database that MariaDB did not have any more.
	Lacking bool `json:",omitempty"`
}

// deleted reports whether the site was about to be deleted.
func (s snapshot) deleted() bool { return s.Reason == api.BackupBeforeDeletion }

const (
	reasonTag  = "reason="
	serverTag  = "server="
	lackingTag = "lacking=database"

	// A snapshot that lacks files, and that maybe cannot be deleted, is marked by another
	// one: with this host, which is no domain, and a tag with its ID. That only adds
	// data, which also an append-only repository allows, and every server that ever uses
	// the repository sees it.
	incompleteHost = "simple-panel-incomplete"
	incompleteTag  = "incomplete="
)

// contents is what is in a repository.
type contents struct {
	good       []snapshot      // the oldest first
	incomplete []string        // IDs of snapshots that must not be used
	marks      []string        // IDs of the snapshots that say so
	unmarked   []string        // those of incomplete that nothing in the repository tells about
	notes      repositoryNotes // when this was read
}

// snapshotsIn asks a repository for its snapshots, the oldest first, without incomplete
// ones. host is "" for all.
func (a *Agent) snapshotsIn(ctx context.Context, r *repository, host string) ([]snapshot, error) {
	found, err := a.contentsOf(ctx, r, host)
	return found.good, err
}

// contentsOf reads a repository, and again if a note about it has changed meanwhile: a backup
// may have broken, whose snapshot is there already and whose mark is not.
func (a *Agent) contentsOf(ctx context.Context, r *repository, host string) (contents, error) {
	if r.id == "" {
		if _, err := a.probe(ctx, r); err != nil {
			return contents{}, err
		}
	}
	for range mostReads {
		state, err := a.loadBackupState()
		if err != nil {
			return contents{}, err
		}
		before := *state.notes(r)
		found, err := a.readContents(ctx, r, host, before)
		if err != nil {
			return contents{}, err
		}
		if state, err = a.loadBackupState(); err != nil {
			return contents{}, err
		}
		if state.notes(r).Changes == before.Changes {
			found.notes = before
			return found, nil
		}
	}
	return contents{}, fmt.Errorf("the backups in %s change all the time", r.title())
}

func (a *Agent) readContents(ctx context.Context, r *repository, host string, notes repositoryNotes) (contents, error) {
	none := contents{}
	bad := map[string]bool{} // also those that could not be marked yet
	for _, id := range notes.Unmarked {
		bad[id] = true
	}
	suspects := notes.Suspects
	release, err := a.lockRepository(ctx, r, syscall.LOCK_SH, repositoryLockWait)
	if err != nil {
		return none, err
	}
	defer release()
	args := []string{"snapshots", "--json", "--no-lock"}
	if host != "" {
		args = append(args, "--host", host, "--host", incompleteHost)
	}
	limited, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	// Hundreds of sites with hourly backups are more than Run captures.
	var out bytes.Buffer
	c := a.resticCommand(r, nil, args...)
	c.Stdout = &out
	res, err := a.run.Run(limited, c)
	if err != nil {
		return none, r.explain(err, res.Stderr)
	}
	var found []struct {
		ID       string
		Time     time.Time
		Hostname string
		Tags     []string
		Summary  struct {
			Size  int64 `json:"total_bytes_processed"`
			Added int64 `json:"data_added_packed"`
		}
	}
	if err := json.Unmarshal(out.Bytes(), &found); err != nil {
		return none, fmt.Errorf("%s: the list of snapshots: %w", r.title(), err)
	}
	all := contents{good: []snapshot{}}
	marked := map[string]bool{}
	for _, f := range found {
		if f.Hostname != incompleteHost {
			continue
		}
		all.marks = append(all.marks, f.ID)
		for _, tag := range f.Tags {
			if id, ok := strings.CutPrefix(tag, incompleteTag); ok {
				bad[id], marked[id] = true, true
			}
		}
	}
	for _, f := range found {
		switch {
		case f.Hostname == incompleteHost || host != "" && f.Hostname != host:
			continue
		case bad[f.ID] || slices.ContainsFunc(suspects, func(s suspect) bool { return s.Host == f.Hostname && !f.Time.Before(s.Since) }):
			all.incomplete = append(all.incomplete, f.ID)
			if !marked[f.ID] {
				all.unmarked = append(all.unmarked, f.ID)
			}
			continue
		}
		snap := snapshot{ID: f.ID, Host: f.Hostname, Time: f.Time.UTC(), Size: f.Summary.Size, Added: f.Summary.Added}
		for _, tag := range f.Tags {
			if reason, ok := strings.CutPrefix(tag, reasonTag); ok {
				snap.Reason = reason
			}
			if server, ok := strings.CutPrefix(tag, serverTag); ok {
				snap.Server = server
			}
			snap.Lacking = snap.Lacking || tag == lackingTag
		}
		all.good = append(all.good, snap)
	}
	slices.SortStableFunc(all.good, func(a, b snapshot) int { return a.Time.Compare(b.Time) })
	return all, nil
}

// discard keeps a snapshot that lacks files from ever being used. The notes that stood for
// it go in the same moment in which its ID is stored. The caller has the lock of the
// repository.
func (a *Agent) discard(ctx context.Context, r *repository, id string, notes ...suspect) error {
	// Noted here first, in case that nothing more can be written there.
	if err := a.changeNotes(r, func(n *repositoryNotes) {
		n.Unmarked = append(n.Unmarked, id)
		n.Suspects = slices.DeleteFunc(n.Suspects, func(s suspect) bool { return slices.Contains(notes, s) })
	}); err != nil {
		return err
	}
	return a.markIncomplete(ctx, r, id)
}

func (a *Agent) changeSuspects(r *repository, change func([]suspect) []suspect) error {
	return a.changeNotes(r, func(n *repositoryNotes) { n.Suspects = change(n.Suspects) })
}

// discardSuspects finds out which snapshots of a host were made by a backup that lacked
// files and was killed. It has to come before the next backup of the host, which would be
// taken for one. The caller has the lock of the repository.
func (a *Agent) discardSuspects(ctx context.Context, r *repository, host string) error {
	state, err := a.loadBackupState()
	if err != nil {
		return err
	}
	of := func(s suspect) bool { return s.Host == host }
	if !slices.ContainsFunc(state.notes(r).Suspects, of) {
		return nil
	}
	found, err := a.contentsOf(ctx, r, host)
	if err != nil {
		return err
	}
	for _, id := range found.unmarked {
		if err := a.discard(ctx, r, id); err != nil {
			return err
		}
	}
	return a.changeSuspects(r, func(all []suspect) []suspect { return slices.DeleteFunc(all, of) })
}

func (a *Agent) markIncomplete(ctx context.Context, r *repository, id string) error {
	limited, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	c := a.resticCommand(r, nil, "backup", "--host", incompleteHost, "--tag", incompleteTag+id, "--stdin", "--stdin-filename", "incomplete")
	c.Stdin = strings.NewReader("The snapshot " + id + " lacks files.\n")
	if res, err := a.run.Run(limited, c); err != nil {
		return fmt.Errorf("the incomplete snapshot %.8s could not be marked yet: %w", id, r.explain(err, res.Stderr))
	}
	return a.changeNotes(r, func(n *repositoryNotes) {
		n.Unmarked = slices.DeleteFunc(n.Unmarked, func(other string) bool { return other == id })
	})
}

// markIncompletes marks what could not be marked at its time.
func (a *Agent) markIncompletes(ctx context.Context, r *repository) error {
	state, err := a.loadBackupState()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range state.notes(r).Unmarked {
		release, err := a.lockRepository(ctx, r, syscall.LOCK_SH, repositoryLockWait)
		if err != nil {
			return err
		}
		errs = append(errs, a.markIncomplete(ctx, r, id))
		release()
	}
	return errors.Join(errs...)
}

// forgetIncomplete deletes the incomplete snapshots and then what marks them, so that none
// is ever without its mark.
func (a *Agent) forgetIncomplete(ctx context.Context, r *repository, found contents) error {
	if err := a.forget(ctx, r, found.incomplete); err != nil {
		return err
	}
	return a.forget(ctx, r, found.marks)
}

// resticOutput reads what "restic backup --json" writes.
type resticOutput struct {
	lineWriter
	id      string
	size    int64
	leftOut int
	broken  []string     // what could not be read although it is there
	moved   atomic.Int64 // changes whenever restic has got further
	done    [3]int64
	onBreak func()   // is called at the first of them
	said    []string // the last other lines
}

func (o *resticOutput) Write(p []byte) (int, error) {
	o.line = o.read
	return o.lineWriter.Write(p)
}

func (o *resticOutput) read(line string) {
	var m struct {
		Type     string `json:"message_type"`
		Item     string
		Error    struct{ Message string }
		Snapshot string `json:"snapshot_id"`
		Size     int64  `json:"total_bytes_processed"`
		// Of the status, which restic repeats also if it is stuck.
		Files     int64 `json:"total_files"`
		FilesDone int64 `json:"files_done"`
		BytesDone int64 `json:"bytes_done"`
	}
	if json.Unmarshal([]byte(line), &m) != nil {
		if o.said = append(o.said, line); len(o.said) > 20 {
			o.said = o.said[1:]
		}
		return
	}
	switch m.Type {
	case "status":
		if done := [3]int64{m.Files, m.FilesDone, m.BytesDone}; done != o.done {
			o.done = done
			o.moved.Add(1)
		}
	case "summary":
		o.id, o.size = m.Snapshot, m.Size
	case "error":
		text := m.Error.Message
		switch {
		// A site that works changes all the time. What went while restic was on its
		// way is not missing in the backup, and neither is what has become something else. If
		// that counted, a site could keep itself from being deleted.
		case strings.HasSuffix(text, "no such file or directory"), strings.HasSuffix(text, "not a directory"), strings.HasSuffix(text, "too many levels of symbolic links"),
			strings.HasSuffix(text, "changed type, refusing to archive"):
		// Longer than any program can use. A site must not be able to keep itself from
		// being deleted this way.
		case strings.HasSuffix(text, "file name too long"):
			o.leftOut++
		default:
			if o.broken = append(o.broken, tail(text)); len(o.broken) == 1 && o.onBreak != nil {
				o.onBreak()
			}
		}
	}
}

// savedBackup is a snapshot that has everything it should.
type savedBackup struct {
	ID      string
	Size    int64
	LeftOut int // files that nobody can read, because their paths are too long
}

// result says what became of a backup that ended with err.
func (o *resticOutput) result(err error) (savedBackup, error) {
	var exit *sysrun.ExitError
	switch {
	case err != nil && !(errors.As(err, &exit) && exit.Code == 3): // 3: not everything could be read
		return savedBackup{ID: o.id}, err
	case len(o.broken) > 0:
		return savedBackup{ID: o.id}, fmt.Errorf("%s could not be read, for example: %s", counted(len(o.broken), "file"), o.broken[0])
	case o.id == "":
		return savedBackup{}, cmp.Or(err, errors.New("restic has made no snapshot"))
	}
	return savedBackup{o.id, o.size, o.leftOut}, nil
}

// disks are the directories to which a backup in a repository writes on this server.
func (r *repository) disks() []string {
	if r.remote == nil {
		return []string{backupVarDir, localRepository}
	}
	return []string{backupVarDir}
}

// roomFor refuses to begin with a backup if a disk is too full for it.
func (a *Agent) roomFor(r *repository) error {
	for _, disk := range r.disks() {
		if err := a.needRoom(disk, 0, r.spareFor()); err != nil {
			return err
		}
	}
	return nil
}

// save makes a snapshot of sources. If that fails, there is none that anybody would take
// for a backup. spent is what its preparation has taken of the time that it may take.
func (a *Agent) save(ctx context.Context, spent time.Duration, r *repository, host string, tags []string, sources []source, exclude ...string) (savedBackup, error) {
	if err := a.roomFor(r); err != nil {
		return savedBackup{}, err
	}
	whole, stall, err := a.backupLimits()
	if err != nil {
		return savedBackup{}, err
	}
	args := []string{"backup", "--json", "--host", host}
	for _, tag := range tags {
		args = append(args, "--tag", tag)
	}
	for _, pattern := range exclude {
		args = append(args, "--exclude", pattern)
	}
	for _, s := range sources {
		args = append(args, s.as)
	}
	release, err := a.lockRepository(ctx, r, syscall.LOCK_SH, repositoryLockWait)
	if err != nil {
		return savedBackup{}, err
	}
	defer func() { release() }() // maybe another one by then

	if err := a.discardSuspects(ctx, r, host); err != nil {
		return savedBackup{}, err
	}
	// Noted while restic still runs: if this process is killed right after it has ended,
	// nobody else knows that the snapshot lacks files.
	this := suspect{host, a.now().UTC()}
	out := &resticOutput{onBreak: func() {
		if err := a.changeSuspects(r, func(all []suspect) []suspect { return append(all, this) }); err != nil {
			slog.Error("a backup that lacks files is not noted", "error", err)
		}
	}}
	limited, why, cancel := withinLimits(ctx, whole, stall, whole-spent, &out.moved)
	defer cancel()
	watched, stop := a.watchSpace(limited, r.spareFor(), r.disks()...)
	defer stop()
	c := a.resticCommand(r, sources, args...)
	c.Stdout, c.MergeStderr = out, true
	_, err = a.run.Run(watched, c)
	discard := func() error {
		if out.id == "" {
			return nil // the next backup of this host finds out, if this one is noted
		}
		return a.discard(context.WithoutCancel(ctx), r, out.id, this)
	}
	full := spaceError(watched, err)
	if full == err && err != nil && limited.Err() == nil { //nolint:errorlint // spaceError returns this very one if it knows of nothing else
		// restic may have filled the disk and failed since watchSpace has last looked.
		if tight, ok := errors.AsType[*noSpace](a.roomFor(r)); ok {
			// It need not be the reason, above all for a remote repository.
			full = fmt.Errorf("%w. Also, %w", r.explain(err, strings.Join(out.said, "\n")), tight)
		}
	}
	if full != err { //nolint:errorlint // as above: it can be around this one
		err := errors.Join(full, discard())
		release()
		release = func() {}
		return savedBackup{}, errors.Join(err, a.dropUnfinished(r))
	}
	if slow, ok := errors.AsType[*slowError](why(err)); ok {
		return savedBackup{}, errors.Join(slow, discard())
	}
	saved, err := out.result(err)
	if err != nil {
		err = r.explain(errors.Join(err, discard()), strings.Join(out.said, "\n"))
		if r.remote != nil && slices.ContainsFunc(out.said, storageIsFull.MatchString) {
			err = &fullStorage{err}
		}
		return savedBackup{}, err
	}
	return saved, nil
}

// fullStorage is a remote place without room, as noSpace is a disk of this server.
type fullStorage struct{ error }

func (e *fullStorage) Unwrap() error { return e.error }

// storageIsFull matches what restic says if it cannot write to a storage that is full. Other lines can have the name of a
// file of a site in them.
var storageIsFull = regexp.MustCompile(`(?i)^(Fatal: |Save\().*(no space left on device|disk quota exceeded|quota ?exceeded|storage ?full|insufficient ?storage)`)

// dropUnfinished removes what a backup has written that was stopped because the disk
// got too full. Otherwise the disk would stay that full. Snapshots are not touched.
func (a *Agent) dropUnfinished(r *repository) error {
	if r.remote != nil {
		return nil // only the cache was on this server
	}
	// If it is stopped, what it should remove stays.
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	if err := a.clearLocks(ctx, r); err != nil {
		return err
	}
	release, err := a.lockRepository(ctx, r, syscall.LOCK_EX, repositoryLockWait)
	if err != nil {
		return err
	}
	defer release()
	_, err = a.restic(ctx, r, checkTimeout, "prune", "--max-unused", "unlimited")
	return err
}

// forget deletes snapshots. Their data goes with the next prune.
func (a *Agent) forget(ctx context.Context, r *repository, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	release, err := a.lockRepository(ctx, r, syscall.LOCK_EX, repositoryLockWait)
	if err != nil {
		return err
	}
	defer release()
	return a.forgetLocked(ctx, r, ids)
}

// forgetLocked is forget for who has the lock of the repository.
func (a *Agent) forgetLocked(ctx context.Context, r *repository, ids []string) error {
	for some := range slices.Chunk(ids, 200) {
		if _, err := a.restic(ctx, r, listTimeout, append([]string{"forget"}, some...)...); err != nil {
			return err
		}
		// Somebody may have read them right before, and must not list them again.
		if err := a.removeSnapshots(r, some); err != nil {
			slog.Error("the panel still shows deleted backups", "error", err)
		}
	}
	return nil
}

// fromSnapshot has read get a file of a snapshot, or a directory as a tar archive,
// while restic writes it. read must return an error unless it got everything that it
// needs. If restic fails, so does reading.
func (a *Agent) fromSnapshot(ctx context.Context, r *repository, args []string, read func(context.Context, io.Reader) error) error {
	release, err := a.lockRepository(ctx, r, syscall.LOCK_SH, repositoryLockWait)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		c := a.resticCommand(r, nil, append([]string{"dump", "--no-lock"}, args...)...)
		c.Stdout = in
		res, err := a.run.Run(ctx, c)
		err = r.explain(err, res.Stderr)
		if err != nil && r.dir != "" {
			err = &copyError{err}
		}
		in.CloseWithError(err)
		done <- err
	}()
	readErr := read(ctx, out)
	if readErr != nil {
		cancel()
	}
	out.CloseWithError(cmp.Or(readErr, io.ErrClosedPipe))
	// What restic complains about is the reason, unless it was stopped because
	// reading had failed.
	if err := <-done; readErr == nil || err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return readErr
}

// RemoteOptions are what root says about a remote repository.
type RemoteOptions struct {
	Config RemoteConfig
	// RecoveryKey opens a repository that exists already. If it is empty, those that
	// this server knows are tried.
	RecoveryKey string
	// KeepAppendOnly: nobody has said anything about Config.AppendOnly, so it stays as it
	// was.
	KeepAppendOnly bool
	// Create makes a new repository if there is none. Without it, that is ErrNothingThere.
	Create bool
	// Unlock removes the locks of others, about which a LockedError has told.
	Unlock bool
	// HostKey is the line of known_hosts for SFTP, see SFTPHostKeys.
	HostKey string
}

// RemoteResult says what SetUpRemote has found.
type RemoteResult struct {
	Created    bool // the repository is new
	AppendOnly bool // see RemoteConfig
	// Elsewhere is what root has to know if another server has made backups there, which this one
	// may delete, see elsewhereNote.
	Elsewhere string
	Sites     []StoredSite
}

// StoredSite is a site that a repository has backups of.
type StoredSite struct {
	Domain  string
	Last    time.Time
	Deleted bool // its last backup was made because it was about to be deleted
}

var (
	// ErrOtherRecoveryKey means that the repository exists and needs another key.
	ErrOtherRecoveryKey = errors.New("there is a repository already, and it needs another recovery key")

	// ErrNothingThere means that there is no repository, and nobody has said that there is to
	// be a new one. In a recovery, a mistyped place would look like a success otherwise.
	ErrNothingThere = errors.New("there is no repository at this place yet")

	// ErrNoRepository means that a key was given for a repository that does not exist.
	ErrNoRepository = errors.New("there is no repository at this place. Check the bucket and prefix or the directory. To create a new repository, leave the recovery key out")
)

// SetUpRemote adds a remote repository or replaces the settings of the present one,
// after it has tested them. Only the command of root calls it.
func (a *Agent) SetUpRemote(ctx context.Context, o RemoteOptions, p rpc.Progress) (RemoteResult, error) {
	var none RemoteResult
	if err := o.Config.Check(); err != nil {
		return none, err
	}
	if err := a.backupsReady(); err != nil {
		return none, err
	}
	local, err := a.localRepository()
	if err != nil {
		return none, err
	}
	// Everything that uses the present place has to end first.
	release, err := a.changePlaces(ctx)
	if err != nil {
		return none, err
	}
	defer release()
	// It says about which place an answer is, and this can change that. So it has to be right before anything is changed.
	if _, err := a.answers(); err != nil {
		return none, fmt.Errorf("%w. Then run this again", damagedRetention(err))
	}
	before := new(RemoteConfig)
	known, err := a.readJSON(remotePath, before)
	if err != nil {
		if o.KeepAppendOnly {
			return none, fmt.Errorf("the present settings cannot be read, so it is not known whether this server may delete backups there. Say so with --append-only or --append-only=false: %w", err)
		}
		p("Warning: the present settings cannot be read and are replaced: " + plain(err))
	}
	if o.KeepAppendOnly {
		o.Config.AppendOnly = before.AppendOnly
	}
	passwords := []string{o.RecoveryKey}
	if o.RecoveryKey == "" {
		passwords = []string{local.password}
		if known {
			// It may be that of an earlier server.
			key, err := a.readKey(remoteKeyPath)
			if err == nil {
				passwords = append(passwords, key)
			} else {
				p("Warning: the present recovery key of the remote repository cannot be read: " + plain(err))
			}
		}
	}
	r := &repository{place: api.BackupRemote, remote: &o.Config, key: sftpKeyPath, knownHosts: sftpHostsPath + ".new"}
	if o.Config.SFTP != nil {
		if err := a.writeFile(file{path: r.knownHosts, data: []byte(strings.TrimSpace(o.HostKey) + "\n"), mode: 0o600}); err != nil {
			return none, err
		}
		defer func() { _ = a.remove(r.knownHosts) }() // the next setup replaces it
	}
	result := RemoteResult{AppendOnly: o.Config.AppendOnly}
	p("Opening the repository")
	var state repositoryState
	for _, r.password = range passwords {
		if state, err = a.probe(ctx, r); state != repositoryOtherKey {
			break
		}
	}
	switch {
	case state == repositoryOtherKey:
		return none, ErrOtherRecoveryKey
	case state == repositoryMissing && o.RecoveryKey != "":
		return none, ErrNoRepository
	case state == repositoryMissing && !o.Create:
		return none, ErrNothingThere
	case state == repositoryMissing: // seen with the first password, that of this server
		p("Creating the repository")
		if _, err := a.restic(ctx, r, 5*time.Minute, "init"); err != nil {
			if strings.Contains(err.Error(), "already contains keys") {
				// restic writes the key first and the config last.
				err = fmt.Errorf("there is a repository without its file config at %s. If its directories data and snapshots are empty, an earlier attempt to create it was interrupted: delete what is there, or choose another place, and run this again", r.address())
			}
			return none, err
		}
		if _, err := a.probe(ctx, r); err != nil { // for its ID
			return none, err
		}
		result.Created = true
	case err != nil:
		return none, err
	}
	if err := a.clearLocks(ctx, r); err != nil {
		if _, ok := errors.AsType[*LockedError](err); !ok || !o.Unlock {
			return none, err
		}
		if err := a.unlock(ctx, r, true, p); err != nil {
			return none, err
		}
	}
	// This makes a lock of restic, which shows that this server can write there. An
	// append-only account must be able to do that as well.
	if _, err := a.restic(ctx, r, probeTimeout, "list", "keys"); err != nil {
		return none, err
	}
	p("Reading what is in it")
	snaps, err := a.snapshotsIn(ctx, r, "")
	if err != nil {
		return none, err
	}
	sites := map[string]StoredSite{}
	for _, snap := range snaps { // the newest last
		if snap.Host != panelHost {
			sites[snap.Host] = StoredSite{snap.Host, snap.Time, snap.deleted()}
		}
	}
	for _, site := range sites {
		result.Sites = append(result.Sites, site)
	}
	slices.SortFunc(result.Sites, func(a, b StoredSite) int { return strings.Compare(a.Domain, b.Domain) })

	// The address goes last: without it there is no remote repository. It has the ID, by which
	// everybody sees from this moment on that the state is still about the previous one.
	o.Config.Repository = r.id
	// If it is not known which one was there, an answer from before is about none that is known, so this one waits.
	previous, err := a.repositoryAt(r.place)
	if err != nil {
		slog.Warn("cannot tell which repository the remote place has had", "error", err)
	}
	if err := a.bindAnswer(r, previous, snaps); err != nil {
		return none, err
	}
	var txn sysrun.Txn
	config, err := json.MarshalIndent(o.Config, "", "  ")
	if err != nil {
		return none, err
	}
	err = txn.Write(a.at(remoteKeyPath), []byte(r.password+"\n"), 0o600)
	if err == nil && o.Config.SFTP != nil {
		err = txn.Write(a.at(sftpHostsPath), []byte(strings.TrimSpace(o.HostKey)+"\n"), 0o600)
	}
	if err == nil {
		err = txn.Write(a.at(remotePath), append(config, '\n'), 0o600)
	}
	if err != nil {
		return none, errors.Join(err, txn.Rollback())
	}
	// What was known about the previous one says nothing about this one.
	if err := errors.Join(a.replacePlace(r, snaps), a.freeAnswer(r, snaps)); err != nil || o.Config.AppendOnly {
		return result, err
	}
	result.Elsewhere, err = a.elsewhereNote(r, snaps)
	return result, err
}

// ForgottenRemote is the remote place that ForgetRemote has given up.
type ForgottenRemote struct {
	Address string // "" if its settings could not be read
	SFTP    bool
	// OtherKey: its recovery key is not the one of the backups on this server. UnknownKey: that
	// cannot be told, because one of the two cannot be read.
	OtherKey, UnknownKey bool
	// AppendOnly: this server never deleted anything there.
	AppendOnly bool
}

// RemoteKeyPath has the recovery key of the remote place, until another one is set up.
const RemoteKeyPath = remoteKeyPath

// RemotePlace describes the remote place. ok is false if there is none.
func (a *Agent) RemotePlace() (place ForgottenRemote, ok bool, err error) {
	config := new(RemoteConfig)
	if known, err := a.exists(remotePath); err != nil || !known {
		return place, false, err
	}
	if _, err := a.readJSON(remotePath, config); err == nil && config.Check() == nil {
		place.Address, place.SFTP, place.AppendOnly = config.Address(), config.SFTP != nil, config.AppendOnly
	}
	local, err := a.readKey(localKeyPath)
	remote, remoteErr := a.readKey(remoteKeyPath)
	place.UnknownKey = err != nil || remoteErr != nil
	place.OtherKey = !place.UnknownKey && local != remote
	return place, true, nil
}

// ForgetRemote gives the remote place up. The backups there stay, and so do the keys of this
// server for them, in case it is set up again. Only the command of root calls it.
func (a *Agent) ForgetRemote(ctx context.Context) error {
	release, err := a.changePlaces(ctx)
	if err != nil {
		return err
	}
	defer release()
	if _, ok, err := a.RemotePlace(); err != nil {
		return err
	} else if !ok {
		return errors.New("there is no remote place for backups on this server")
	}
	// The place may get another one after this, and this one may come back.
	previous, err := a.repositoryAt(api.BackupRemote)
	if err != nil {
		slog.Warn("cannot tell which repository the remote place has had", "error", err)
	}
	if err := a.changeAnswer(api.BackupRemote, func(x answer) answer {
		if x.said && x.of == "" {
			x.of = cmp.Or(previous, noRepository)
		}
		return x
	}); err != nil {
		return err
	}
	// Without it there is no remote repository. It also has the keys of S3.
	if err := a.remove(remotePath); err != nil {
		return err
	}
	return a.changeBackupState(func(s *backupState) error {
		delete(s.Places, api.BackupRemote)
		return a.remove(snapshotsPath(api.BackupRemote))
	})
}

// EnsureSFTPKey returns the public key with which this server logs in for SFTP, and
// makes one if there is none.
func (a *Agent) EnsureSFTPKey(ctx context.Context) (public string, err error) {
	if err := a.backupsReady(); err != nil {
		return "", err
	}
	if ok, err := a.exists(sftpKeyPath); err != nil {
		return "", err
	} else if !ok {
		name, _ := os.Hostname()
		if _, err := a.run.Run(ctx, sysrun.Cmd{Path: sshKeygen, Args: []string{"-q", "-t", "ed25519", "-N", "", "-C", "simple-panel-backup@" + name, "-f", a.at(sftpKeyPath)}}); err != nil {
			return "", withStderr(err)
		}
	}
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: sshKeygen, Args: []string{"-y", "-f", a.at(sftpKeyPath)}})
	return strings.TrimSpace(res.Stdout), withStderr(err)
}

// SFTPHostKey asks a server for its host key. It returns the line for known_hosts and
// the fingerprint, which only somebody who knows the server can confirm.
func (a *Agent) SFTPHostKey(ctx context.Context, c SFTPConfig) (line, fingerprint string, err error) {
	if err := c.check(); err != nil {
		return "", "", err
	}
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: sshKeyscan, Args: []string{"-T", "10", "-t", "ed25519,ecdsa,rsa", "-p", strconv.Itoa(c.Port), "--", c.Host}})
	if err != nil {
		return "", "", withStderr(err)
	}
	// In this order of preference.
	for _, kind := range []string{"ssh-ed25519", "ecdsa-", "ssh-rsa"} {
		for found := range strings.Lines(res.Stdout) {
			if fields := strings.Fields(found); len(fields) == 3 && strings.HasPrefix(fields[1], kind) {
				line = strings.Join(fields, " ")
				fingerprint, err := a.FingerprintOf(ctx, line)
				return line, fingerprint, err
			}
		}
	}
	return "", "", fmt.Errorf("no SSH server answers at %s, port %d", c.Host, c.Port)
}

// FingerprintOf returns the fingerprint of a line of known_hosts.
func (a *Agent) FingerprintOf(ctx context.Context, line string) (string, error) {
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: sshKeygen, Args: []string{"-l", "-f", "-"}, Stdin: strings.NewReader(line + "\n")})
	if err != nil {
		return "", withStderr(err)
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) < 2 {
		return "", errors.New("ssh-keygen does not tell the fingerprint of the server")
	}
	return fields[1], nil
}

// cleanStaging deletes what interrupted backups have left. The caller has runLock,
// and a directory that is in use belongs to a site whose lock is taken.
func (a *Agent) cleanStaging(ctx context.Context) {
	entries, err := os.ReadDir(a.at(stagingDir))
	if err != nil {
		return
	}
	accts, err := a.loadAccounts()
	if err != nil {
		return
	}
	for _, entry := range entries {
		if acct, ok := accts.Users[entry.Name()]; ok {
			release, err := a.acquireWithin(ctx, siteLock(acct.Domain), lockPoll)
			if err != nil {
				continue
			}
			defer release()
		}
		_ = os.RemoveAll(a.at(filepath.Join(stagingDir, entry.Name()))) // the next backup tries again
	}
}
