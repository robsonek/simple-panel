package agent

import (
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// The agent brings everything that it writes to the disk before it goes on, which takes
// several milliseconds a file on many machines. So what many tests begin with is made only
// once, and kept in memory as an image. A new server is then filled from that.
//
// An image is also what a crash leaves: the files, and what MariaDB, restic and systemd have
// at that moment, without any process or lock.

// image is a server at one moment.
type image struct {
	files    []imageFile // a directory comes before what is in it
	running  map[string]bool
	enabled  map[string]bool
	states   map[string]string
	shown    map[string]string
	shells   map[string]string
	pids     map[string]int
	loaded   map[string]string
	dpkg     string
	redis    redisFake
	programs programFake
	maria    *mariaServer
	postgres *fakePostgres
	repos    map[string]*fakeRepo
	n        int // see fakeRestic
}

type imageFile struct {
	path    string
	mode    fs.FileMode
	inode   uint64
	content string // or where a link leads
}

func imageOf(t *testing.T, s *server, r *fakeRestic, m *mariaServer) *image {
	t.Helper()
	i := &image{
		running: maps.Clone(s.running), enabled: maps.Clone(s.enabled), states: maps.Clone(s.states), shown: maps.Clone(s.shown),
		shells: maps.Clone(s.shells), pids: maps.Clone(s.pids), loaded: maps.Clone(s.loaded),
		dpkg: s.dpkg, redis: s.redis.clone(), programs: s.programs.clone(), maria: m.clone(), postgres: s.postgres.clone(), repos: cloneRepos(r.repos), n: r.n,
	}
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f := imageFile{path: strings.TrimPrefix(path, s.root), mode: info.Mode(), inode: info.Sys().(*syscall.Stat_t).Ino}
		switch {
		case f.mode.IsRegular():
			var data []byte
			data, err = os.ReadFile(path)
			f.content = string(data)
		case f.mode&fs.ModeSymlink != 0:
			f.content, err = os.Readlink(path)
		case !f.mode.IsDir() && f.mode&fs.ModeSocket == 0:
			t.Fatalf("an image cannot have %s: %v", path, f.mode)
		}
		if strings.Contains(f.content, s.root) {
			t.Fatalf("%s names the directory of the test", path)
		}
		i.files = append(i.files, f)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// start returns a new server with everything of the image.
func (i *image) start(t *testing.T) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	// What newServer does, without the files.
	old := accountDelay
	accountDelay = time.Millisecond
	t.Cleanup(func() { accountDelay = old })
	s := &server{Fake: &sysruntest.Fake{}, t: t, failing: new(sync.Mutex), fail: map[string]string{}, held: map[string]bool{},
		running: maps.Clone(i.running), enabled: maps.Clone(i.enabled), states: maps.Clone(i.states), shown: maps.Clone(i.shown),
		shells: maps.Clone(i.shells), pids: maps.Clone(i.pids), loaded: maps.Clone(i.loaded), dpkg: i.dpkg, redis: i.redis.clone(), programs: i.programs.clone(), postgres: i.postgres.clone()}
	s.Agent = New(s.Fake)
	s.networkLooked = true
	s.alone()
	s.root = t.TempDir()
	if s.postgres != nil {
		s.postgres.home = s.at
	}
	s.owner = func(int, int) (int, int) { return os.Getuid(), os.Getgid() }
	s.locked = func(path string) (bool, error) { return s.held[path], nil }
	s.reset()

	m := i.maria.clone()
	s.maria, s.mariadb, s.mariadbDump = m, m.run, m.dump
	clock := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	r := &fakeRestic{s: s, repos: cloneRepos(i.repos), n: i.n, now: s.now, fail: map[string]string{}, unreadable: map[string]bool{}}
	s.restic = r.run
	s.space = func(string) (uint64, uint64, error) { return 50 * gigabyte, 100 * gigabyte, nil }

	inodes := map[uint64]uint64{}
	for _, f := range i.files {
		path := s.at(f.path)
		var err error
		switch {
		case f.path == "":
		case f.mode.IsDir():
			err = os.Mkdir(path, 0o700)
		case f.mode.IsRegular():
			err = os.WriteFile(path, []byte(f.content), 0o600)
		case f.mode&fs.ModeSocket != 0:
			err = makeTestSocket(path)
		default:
			err = os.Symlink(f.content, path)
		}
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		inodes[f.inode] = info.Sys().(*syscall.Stat_t).Ino
	}
	for _, f := range slices.Backward(i.files) { // a directory may be read-only
		if f.mode&fs.ModeSymlink == 0 {
			if err := os.Chmod(s.at(f.path), f.mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	// An image is made when the power fails, so an instance of Redis only has what was on the disk.
	for unit := range maps.Clone(s.running) {
		s.startRedisUnit(unit)
	}
	// A journal knows the new directories of a site by their inodes.
	journals, err := filepath.Glob(s.at(filepath.Join(restoreDir, "*", journalFile)))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range journals {
		var j restoreJournal
		if _, err := s.readJSON(strings.TrimPrefix(path, s.root), &j); err != nil {
			t.Fatal(err)
		}
		for _, known := range []*uint64{&j.NewFiles, &j.NewPostgres} {
			if *known == 0 {
				continue
			}
			inode, ok := inodes[*known]
			if *known = inode; !ok { // it is gone
				*known = math.MaxUint64
			}
		}
		if err := s.saveJournal(&j); err != nil {
			t.Fatal(err)
		}
	}
	return s, r, m
}

// made is an image that the first test which needs it makes. Those within synctest have one of their own:
// it is the year 2000 there, and a certificate from then has long expired for the tests outside.
type made [2]struct {
	once  sync.Once
	image *image
}

// year2000 is 1 within synctest, and 0 outside.
func year2000() int {
	if time.Now().Year() == 2000 {
		return 1
	}
	return 0
}

func (all *made) start(t *testing.T, make func(t *testing.T) (*server, *fakeRestic, *mariaServer)) (*server, *fakeRestic, *mariaServer) {
	t.Helper()
	o := &all[year2000()]
	o.once.Do(func() {
		s, r, m := make(t)
		o.image = imageOf(t, s, r, m)
	})
	if o.image == nil {
		t.Fatal("what this test begins with could not be made, see the first one that failed")
	}
	return o.image.start(t)
}

func cloneRepos(repos map[string]*fakeRepo) map[string]*fakeRepo {
	clone := map[string]*fakeRepo{}
	for address, repo := range repos {
		c := &fakeRepo{password: repo.password, id: repo.identity()}
		for _, snap := range repo.snapshots {
			snap.files, snap.tags = maps.Clone(snap.files), slices.Clone(snap.tags)
			c.snapshots = append(c.snapshots, snap)
		}
		clone[address] = c
	}
	return clone
}

// clone copies the content, but not what a test wants to happen.
func (m *mariaServer) clone() *mariaServer {
	nested := func(all map[string]map[string]string) map[string]map[string]string {
		clone := map[string]map[string]string{}
		for name, one := range all {
			clone[name] = maps.Clone(one)
		}
		return clone
	}
	return &mariaServer{accounts: maps.Clone(m.accounts), tables: nested(m.tables), definitions: nested(m.definitions),
		users: maps.Clone(m.users), grants: maps.Clone(m.grants), charsets: maps.Clone(m.charsets)}
}

func (f *fakePostgres) clone() *fakePostgres {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	same := &fakePostgres{of: map[string]*pgServer{}, made: f.made}
	for id, p := range f.of {
		one := &pgServer{databases: map[string]*pgDatabase{}, roles: map[string]*pgRole{}, starts: p.starts}
		for name, db := range p.databases {
			db := *db
			db.settings = slices.Clone(db.settings)
			one.databases[name] = &db
		}
		for name, role := range p.roles {
			role := *role
			role.settings = slices.Clone(role.settings)
			one.roles[name] = &role
		}
		same.of[id] = one
	}
	return same
}

// crashes collects an image before every program that s runs, as if its process was killed at
// that moment.
type crashes []crashPoint

type crashPoint struct {
	line string // of the program that did not run any more
	*image
}

func (c *crashes) watch(t *testing.T, s *server, r *fakeRestic, m *mariaServer) {
	s.before = func(line string) {
		// restic runs next to the program that reads what it writes, so that one is enough.
		if !strings.Contains(line, resticProgram) {
			*c = append(*c, crashPoint{line, imageOf(t, s, r, m)})
		}
	}
}
