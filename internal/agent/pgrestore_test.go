package agent

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

// pgA is what the PostgreSQL of a.test has now.
func pgA(s *server) *pgServer { return s.postgres.server(phpSite(s.t, "a.test").User.String()) }

// pgContent is what the PostgreSQL of a.test and the record have.
func pgContent(t *testing.T, s *server) string {
	t.Helper()
	var b strings.Builder
	user := phpSite(t, "a.test").User.String()
	if there, _ := s.exists(postgresData(user)); there {
		p := pgA(s)
		for _, name := range slices.Sorted(maps.Keys(p.databases)) {
			db := p.databases[name]
			fmt.Fprintf(&b, "%s: %.20s of %s, open %v, %v\n", name, db.content, db.owner, db.open, db.settings)
		}
		for _, name := range slices.Sorted(maps.Keys(p.roles)) {
			fmt.Fprintf(&b, "%s: %+v\n", name, *p.roles[name])
		}
	}
	dbs, err := s.loadDatabases()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(dbs.Databases)) {
		db := dbs.Databases[name]
		fmt.Fprintf(&b, "%s: %s %s %s %v\n", name, db.Site, db.User, db.Kind, db.Complete)
	}
	unit := postgresUnit(user)
	fmt.Fprintf(&b, "runs %v, with the server %v, %q", s.running[unit], s.enabled[unit], s.leftOfPostgres(user))
	return b.String()
}

// pgChanged is a server as pgBackups after a backup, with other files, databases, passwords and settings since, and with a
// database that the backup does not have. Somebody has left something in the PostgreSQL of a.test.
func pgChanged(t *testing.T) (*server, *fakeRestic) {
	t.Helper()
	s, r, p, _ := pgBackups(t)
	s.maria.tables["shop"]["orders"] = "one"
	p.roles["editor"].settings = []postgresSetting{{settingOfUser, "search_path", "app, public"}}
	p.databases["films"].settings = []postgresSetting{{settingOfDatabase, "TimeZone", "UTC"}, {settingOfBoth, "app.key", "x"}}
	s.backUp(t)
	s.write("/var/www/a.test/public/index.html", "two")
	s.maria.tables["shop"]["orders"] = "two"
	if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "films"), quiet); err != nil {
		t.Fatal(err)
	}
	p.databases["films"].content = "films of today"
	p.databases["films"].settings = nil
	p.roles["editor"].settings = []postgresSetting{{settingOfUser, "default_transaction_read_only", "on"}}
	s.mustCreatePG("a.test", "blog", "blog")
	p.databases["blog"].content, p.roles["blog"].settings = "blog of today", []postgresSetting{{settingOfUser, "work_mem", "8MB"}}
	p.roles["intruder"] = &pgRole{password: "his"}
	p.databases["hidden"] = &pgDatabase{owner: "intruder", content: "his"}
	s.reset()
	return s, r
}

const oldFilms = "all of filmsall of films"

func (s *server) wantNoImport(when string) {
	s.t.Helper()
	user := phpSite(s.t, "a.test").User.String()
	if left := slices.DeleteFunc(s.leftOfPostgres(user), func(path string) bool { return !strings.Contains(path, "import") }); len(left) > 0 || s.running[importUnit(user)] {
		s.t.Errorf("%s: left: %q, %v", when, left, s.running[importUnit(user)])
	}
	if left, err := filepath.Glob(s.at(restoreDir + "/*/*")); err != nil || len(left) > 0 {
		s.t.Errorf("%s: left: %v, %v", when, left, err)
	}
}

func TestARestoreOfPostgres(t *testing.T) {
	for name, o := range map[string]RestoreOptions{"all": {}, "the databases": {Databases: true}, "the files": {Files: true}} {
		t.Run(name, func(t *testing.T) {
			s, r := pgChanged(t)
			_, record := r.newest(t, "a.test")
			then, before := record.inRecord("films").Hash, pgA(s)
			now, blog, counted := before.roles["editor"].password, before.roles["blog"].password, s.recorded(t, "films").Passwords
			o.Site, o.WithoutBackup = domain(t, "a.test"), true
			s.mustRestore(t, o)
			p := pgA(s)
			db, role := p.databases["films"], p.roles["editor"]
			if name == "the files" {
				if p != before || db.content != "films of today" || p.databases["hidden"] == nil || s.maria.tables["shop"]["orders"] != "two" {
					t.Errorf("the databases have changed: %v", p.databases)
				}
			} else {
				if !strings.HasPrefix(db.content, oldFilms) || s.maria.tables["shop"]["orders"] != "one" || p.databases["blog"].content != "blog of today" {
					t.Errorf("the databases are %v, %v", p.databases, s.maria.tables)
				}
				if got := fmt.Sprint(role.settings, db.settings, p.roles["blog"].settings); got != "[{user search_path app, public}] [{database TimeZone UTC} {both app.key x}] [{user work_mem 8MB}]" {
					t.Errorf("the settings are %s", got)
				}
				if len(p.databases) != 2 || len(p.roles) != 2 {
					t.Errorf("something of before is there: %v, %v", p.databases, p.roles)
				}
			}
			if p.roles["blog"].password != blog {
				t.Error("the database that the backup does not have has another password")
			}
			if got, want := s.read("/var/www/a.test/public/index.html") == "one", name != "the databases"; got != want {
				t.Error("the files are not as they are to be")
			}
			want := map[bool]string{true: now, false: then}[name == "the databases"]
			if count := s.recorded(t, "films").Passwords; role.password != want || count != counted+map[bool]int{true: 0, false: 1}[name == "the databases"] {
				t.Errorf("the password is %s, was %s and %s in the backup, counted %d times and not %d", role.password, now, then, count, counted)
			}
			s.wantPG("afterwards", "films", "editor")
			s.wantNoImport("afterwards")
			if other := s.postgres.server(staticSite(t, "b.test").User.String()); other.starts != 1 || other.databases["other"].content != "all of other" {
				t.Errorf("the other site has %+v", other)
			}
			s.backUp(t)
		})
	}
}

// What is not there any more is made again, whoever knows nothing of it.
func TestARestoreOfWhatIsGone(t *testing.T) {
	user := phpSite(t, "a.test").User.String()
	drop := func(s *server, names ...string) {
		t.Helper()
		for _, db := range names {
			if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", db), quiet); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, goes := range map[string]func(s *server){
		"deleted in the panel": func(s *server) { drop(s, "films", "shop") },
		"all of PostgreSQL": func(s *server) {
			delete(pgA(s).databases, "hidden") // or it stays because of that
			drop(s, "films", "blog")
			if left := s.leftOfPostgres(user); len(left) > 0 {
				t.Errorf("left: %q", left)
			}
		},
		"the data": func(s *server) {
			s.mustDo(os.RemoveAll(s.at(postgresData(user))))
			delete(s.running, postgresUnit(user))
		},
		"the site has deleted it": func(s *server) { delete(pgA(s).databases, "films") },
		"the whole site": func(s *server) {
			s.mustDo(s.DeleteSite(t.Context(), domain(t, "a.test"), DeleteOptions{WithoutBackup: true}, quiet))
		},
		"the site, with PostgreSQL off": func(s *server) { drop(s, "blog"); delete(s.running, postgresUnit(user)) },
	} {
		t.Run(name, func(t *testing.T) {
			s, r := pgChanged(t)
			goes(s)
			if name == "the data" {
				s.record(func(dbs databases) { delete(dbs.Databases, "blog") })
			}
			s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
			s.wantPG("afterwards", "films", "editor")
			s.wantNoImport("afterwards")
			_, record := r.newest(t, "a.test")
			p := pgA(s)
			if !strings.HasPrefix(p.databases["films"].content, oldFilms) || p.roles["editor"].password != record.inRecord("films").Hash || p.roles["intruder"] != nil {
				t.Errorf("%+v, %+v", p.databases["films"], p.roles)
			}
		})
	}
}

// The user of the site is superuser of the new one while it is filled, and whoever is in the site is that user.
func TestNothingOfASiteReachesTheNewPostgres(t *testing.T) {
	s, _ := pgChanged(t)
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	looked := false
	s.before = func(line string) {
		if !strings.Contains(line, pgRestore) || looked {
			return
		}
		looked = true
		if info, err := os.Lstat(s.at(postgresImports)); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v", postgresImports, info, err)
		}
		unit := s.read(filepath.Join(unitDir, importUnit(user)))
		for _, line := range []string{"User=" + user, "Group=65534", "TemporaryFileSystem=/var/lib/simple-panel:ro", "BindPaths=" + postgresImports + "/" + user + ":" + importInside, "ReadWritePaths=" + importInside} {
			if !strings.Contains(unit, "\n"+line+"\n") {
				t.Errorf("the unit lacks %s", line)
			}
		}
		if conf := s.read(postgresConf(user + ".import")); !strings.HasSuffix(conf, "\nlisten_addresses = ''\n") || strings.Contains(conf, postgresDataDir) {
			t.Errorf("the configuration is %s", conf)
		}
	}
	s.mustRestore(t, RestoreOptions{Site: spec.Domain, WithoutBackup: true})
	if !looked {
		t.Error("nothing was imported")
	}
	if unit := s.read(postgresUnitPath(user)); strings.Contains(unit, "BindPaths") || !strings.Contains(unit, "\nGroup="+postgresGroup+"\n") {
		t.Errorf("the unit of the site is %s", unit)
	}
}

// A dump can change what its user may: his own password and settings, and those of his database.
func TestADumpLeavesNothingBesideItsDatabase(t *testing.T) {
	s, r := pgChanged(t)
	_, record := r.newest(t, "a.test")
	r.forge(t, "films", "PGDMPsly")
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true})
	p := pgA(s)
	if !strings.HasPrefix(p.databases["films"].content, "sly") || p.roles["editor"].password != record.inRecord("films").Hash || fmt.Sprint(p.roles["editor"].settings) != "[{user search_path app, public}]" || len(p.databases["films"].settings) != 2 {
		t.Errorf("%+v, %+v", p.databases["films"], p.roles["editor"])
	}
}

// forge changes the dump of a database in the last backup of a.test, as whoever has the place for backups can.
func (f *fakeRestic) forge(t *testing.T, name, dump string) {
	t.Helper()
	snap, record := f.newest(t, "a.test")
	for i := range record.Databases {
		if db := &record.Databases[i]; db.Name.String() == name {
			db.Size, db.SHA256 = int64(len(dump)), fmt.Sprintf("%x", sha256.Sum256([]byte(dump)))
			snap.files["/databases/"+databaseDump(db.Kind, name)] = dump
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	snap.files[sandboxRecord] = string(data)
}

// Whatever is in the way, the site is as it was, and nothing is left beside it.
func TestAFailedRestoreOfPostgres(t *testing.T) {
	user := phpSite(t, "a.test").User.String()
	dump := func(content string) func(*server, *fakeRestic) {
		return func(_ *server, r *fakeRestic) {
			r.repos[localAddress].snapshots[0].files["/databases/films.pgdump"] = content
		}
	}
	for name, c := range map[string]struct {
		breaks func(s *server, r *fakeRestic)
		want   string
	}{
		"a statement is refused":     {dump("PGDMPevil"), "PostgreSQL refuses something in the dump"},
		"no dump":                    {dump("DROP TABLE films"), "pg_restore cannot read the dump"},
		"a damaged dump":             {dump("PGDMPall"), "the dump in the backup is damaged"},
		"a superuser":                {func(_ *server, r *fakeRestic) { r.forge(t, "films", "PGDMPking") }, "has a superuser that the panel has not made"},
		"no new data":                {func(s *server, _ *fakeRestic) { s.postgres.initdb = errors.New("No space left on device") }, "No space left"},
		"the new one does not start": {func(s *server, _ *fakeRestic) { s.fail["/usr/bin/systemctl start --no-block "+importUnit(user)] = "no" }, "The new PostgreSQL does not start"},
		"the last one does not start": {func(s *server, _ *fakeRestic) {
			s.before = func(line string) {
				if strings.HasPrefix(line, "/usr/bin/sync") { // the directories have changed places
					s.before = nil
					s.postgres.broken = map[string]bool{postgresUnit(user): true}
					s.context = nil
				}
			}
		}, "PostgreSQL does not start"},
		"PHP does not start": {func(s *server, _ *fakeRestic) { s.failOnce, s.fail[restartPHP] = true, "no" }, "PHP-FPM does not start"},
	} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, gone %v", name, gone), func(t *testing.T) {
				s, r := pgChanged(t)
				if gone {
					delete(pgA(s).databases, "hidden")
					for _, db := range []string{"films", "blog"} {
						if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", db), quiet); err != nil {
							t.Fatal(err)
						}
					}
				}
				before := pgContent(t, s)
				c.breaks(s, r)
				err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
				if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "the words of the site") {
					t.Errorf("%v\nwant %q", err, c.want)
				}
				if name == "the last one does not start" { // nor does the one before, until this is over
					s.postgres.broken = nil
					s.apply(phpSite(t, "a.test"))
				}
				if after := pgContent(t, s); after != before || s.read("/var/www/a.test/public/index.html") != "two" {
					t.Errorf("before\n%s\nafter\n%s", before, after)
				}
				s.wantNoImport("afterwards")
			})
		}
	}
}

// What the present PostgreSQL has to say is needed only for what the backup does not have.
func TestARestoreWithoutThePresentPostgres(t *testing.T) {
	s, _ := pgChanged(t)
	user := phpSite(t, "a.test").User.String()
	delete(s.running, postgresUnit(user))
	o := RestoreOptions{Site: domain(t, "a.test"), Databases: true, WithoutBackup: true}
	if err := s.Restore(t.Context(), o, quiet); err == nil || !strings.Contains(err.Error(), "has the database blog in PostgreSQL, which this backup does not have, and it cannot be taken over") {
		t.Errorf("%v", err)
	}
	s.wantNoImport("after the refusal")
	s.record(func(dbs databases) { delete(dbs.Databases, "blog") })
	delete(s.running, postgresUnit(user))
	said := ""
	s.mustDo(s.Restore(t.Context(), o, func(line string) { said += line + "\n" }))
	if !strings.Contains(said, "does not tell the present password of editor") || !strings.HasPrefix(pgA(s).databases["films"].content, oldFilms) {
		t.Errorf("%s", said)
	}
	s.wantPG("afterwards", "films", "editor")
}

// The disk with the data of all sites is not there, and new ones in its place would be gone once it is.
func TestARestoreWithoutTheDiskOfPostgres(t *testing.T) {
	s, _ := pgChanged(t)
	s.record(func(dbs databases) { delete(dbs.Databases, "blog") })
	s.mustDo(os.RemoveAll(s.at(postgresDataDir)))
	s.mustDo(os.MkdirAll(s.at(postgresDataDir), 0o711))
	for unit := range s.running {
		if strings.HasPrefix(unit, "sp-postgresql-") {
			delete(s.running, unit)
		}
	}
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true, WithoutBackup: true}, quiet)
	if left, _ := os.ReadDir(s.at(postgresDataDir)); err == nil || !strings.Contains(err.Error(), "The data of PostgreSQL are missing in "+postgresDataDir+" for every site that has one: b.test") || len(left) > 0 {
		t.Errorf("%v, %v", err, left)
	}
	if s.maria.tables["shop"]["orders"] != "two" {
		t.Error("MariaDB has changed")
	}
}

// What keeps a site from getting a PostgreSQL of its own is said before anything changes.
func TestARestoreThatCannotHavePostgres(t *testing.T) {
	s, _ := pgChanged(t)
	delete(pgA(s).databases, "hidden")
	for _, db := range []string{"films", "blog"} {
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", db), quiet); err != nil {
			t.Fatal(err)
		}
	}
	s.listens("4E20", "99")
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), WithoutBackup: true}, quiet)
	if err == nil || !strings.Contains(err.Error(), "Another program of this server listens at port 20000") || s.read("/var/www/a.test/public/index.html") != "two" {
		t.Errorf("%v", err)
	}
	s.wantNoImport("afterwards")
}

// From the first look at the databases of a site until the end, nobody changes which there are, or their passwords.
func TestTheDatabasesOfASiteDuringItsRestore(t *testing.T) {
	for name, o := range map[string]RestoreOptions{"the databases": {Databases: true}, "the files": {Files: true}} {
		t.Run(name, func(t *testing.T) {
			s, _ := pgChanged(t)
			looks, before := 0, pgContent(t, s)
			s.before = func(line string) {
				if j, err := s.loadJournal(domain(t, "a.test")); err != nil || j == nil || looks > 0 {
					return
				}
				looks++
				maria := newDB(t, "a.test", "late", "late")
				pg := maria
				pg.Kind = api.PostgreSQL
				for what, try := range map[string]func() error{
					"creating one":            func() error { _, err := s.createDatabase(t.Context(), pg, quiet); return err },
					"creating one in MariaDB": func() error { _, err := s.createDatabase(t.Context(), maria, quiet); return err },
					"deleting one":            func() error { _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "blog"), quiet); return err },
					"deleting one in MariaDB": func() error { _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "shop"), quiet); return err },
					"a new password": func() error {
						_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "blog"), quiet)
						return err
					},
					"a new password in MariaDB": func() error {
						_, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", "shop"), quiet)
						return err
					},
				} {
					if err := try(); err == nil || !strings.Contains(err.Error(), "a restore of a.test has begun at ") {
						t.Errorf("%s: %v", what, err)
					}
				}
				if after := pgContent(t, s); after != before {
					t.Errorf("before\n%s\nafter\n%s", before, after)
				}
				s.mustCreatePG("b.test", "others", "others")
			}
			o.Site, o.WithoutBackup = domain(t, "a.test"), true
			s.mustRestore(t, o)
			if looks != 1 {
				t.Error("nobody has tried it")
			}
			s.before = nil
			// What is left of it is in nobody's way.
			s.mustDo(os.MkdirAll(s.at(journalDir(o.Site)), 0o700))
			s.mustDo(s.saveJournal(&restoreJournal{Site: o.Site, Phase: phaseDone}))
			s.mustCreatePG("a.test", "late", "late")
		})
	}
}

// A database that the site has deleted by itself, which only the record of the panel still has.
func TestARestoreWithADatabaseThatTheSiteHasDeleted(t *testing.T) {
	for name, o := range map[string]RestoreOptions{"all": {}, "the databases": {Databases: true}} {
		for _, inBackup := range []bool{true, false} { // whether the backup has anything of PostgreSQL
			t.Run(fmt.Sprintf("%s, in the backup %v", name, inBackup), func(t *testing.T) {
				var s *server
				if inBackup {
					s, _ = pgChanged(t)
				} else {
					s, _, _, _ = pgBackups(t)
					if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "films"), quiet); err != nil {
						t.Fatal(err)
					}
					s.backUp(t)
					s.mustCreatePG("a.test", "blog", "blog")
				}
				delete(pgA(s).databases, "blog")
				o.Site, o.WithoutBackup = domain(t, "a.test"), true
				s.mustRestore(t, o)
				if p := pgA(s); p.databases["blog"] != nil || (p.databases["films"] != nil) != inBackup {
					t.Errorf("%v", p.databases)
				}
				s.recorded(t, "blog") // for the panel to say that it is missing
				s.wantNoImport("afterwards")
			})
		}
	}
}

// watchPostgres collects an image before each program, each statement of PostgreSQL and each file.
func (c *crashes) watchPostgres(t *testing.T, s *server, r *fakeRestic) {
	c.watch(t, s, r, s.maria)
	s.Agent.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
		*c = append(*c, crashPoint{"write " + strings.TrimPrefix(path, s.root), imageOf(t, s, r, s.maria)})
		return sysrun.WriteFile(path, data, mode, uid, gid)
	}
	s.unlink = func(path string) error {
		*c = append(*c, crashPoint{"remove " + strings.TrimPrefix(path, s.root), imageOf(t, s, r, s.maria)})
		return os.Remove(path)
	}
}

// Cut off at any point, in the restore or while it is undone, the site has all of the old or all of the new.
func TestARestoreOfPostgresThatIsCutOff(t *testing.T) {
	site := domain(t, "a.test")
	for name, goes := range map[string]func(s *server){
		"there": func(*server) {},
		"gone": func(s *server) {
			delete(pgA(s).databases, "hidden")
			for _, db := range []string{"films", "blog"} {
				if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", db), quiet); err != nil {
					t.Fatal(err)
				}
			}
		},
		"no site": func(s *server) { s.mustDo(s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet)) },
	} {
		for _, o := range []RestoreOptions{{}, {Files: true}} {
			if name != "there" && o.Files {
				continue
			}
			t.Run(fmt.Sprintf("%s, files %v", name, o.Files), func(t *testing.T) {
				s, r := pgChanged(t)
				goes(s)
				content := func(s *server) string {
					index, _ := os.ReadFile(s.at("/var/www/a.test/public/index.html"))
					return fmt.Sprintf("files %q, MariaDB %v\n%s", index, s.maria.tables, pgContent(t, s))
				}
				before := content(s)
				var points, undone crashes
				points.watchPostgres(t, s, r)
				o.Site, o.WithoutBackup = site, true
				s.mustRestore(t, o)
				after := content(s)
				look := func(when string, s *server) {
					t.Helper()
					if err := s.finishRestores(t.Context()); err != nil {
						t.Errorf("before %q: %v", when, err)
					}
					if got := content(s); got != after && got != before {
						t.Errorf("before %s: a mixture\n%s\nbefore\n%s\nafter\n%s", when, got, before, after)
					}
					s.wantNoImport("before " + when)
				}
				if len(points) < map[bool]int{true: 30, false: 70}[o.Files] {
					t.Errorf("only %d points", len(points))
				}
				for i, point := range points {
					s, r, _ := point.start(t)
					if i%8 == 0 { // also while this is undone
						undone.watchPostgres(t, s, r)
					}
					look(point.line, s)
				}
				for i, point := range undone {
					if i%4 == 0 {
						s, _, _ := point.start(t)
						look("undoing, "+point.line, s)
					}
				}
			})
		}
	}
}

// pgCut is a server whose restore was cut off right before PHP is started.
func pgCut(t *testing.T, o RestoreOptions) (*server, string) {
	t.Helper()
	s, _ := pgChanged(t)
	before := pgContent(t, s)
	s.cutRestore(t, o, restartPHP)
	return s, before
}

// cutRestore has a restore end right before a program is started.
func (s *server) cutRestore(t *testing.T, o RestoreOptions, program string) {
	t.Helper()
	s.before = func(line string) {
		if strings.Contains(line, program) {
			panic(cutOff{})
		}
	}
	o.Site, o.WithoutBackup = domain(t, "a.test"), true
	if !crash(func() { s.mustRestore(t, o) }) {
		t.Fatal("it was not cut off")
	}
	s.before = nil
	afterCrash(s)
}

// After a power cut, the disk with the data of PostgreSQL can come later than the agent, or not at all. What is not there then says
// nothing about how far the restore has got.
func TestUndoingWaitsForTheDiskOfPostgres(t *testing.T) {
	site, user := domain(t, "a.test"), phpSite(t, "a.test").User.String()
	for name, o := range map[string]RestoreOptions{"all": {}, "the databases": {Databases: true}, "the files": {Files: true}, "a new site": {}} {
		for beneath, leaves := range map[string]func(s *server){
			"nothing": func(*server) {},
			"old data": func(s *server) { // from before they were moved to that disk
				s.mustDo(os.MkdirAll(s.at(postgresImports), 0o700))
				if name != "the files" {
					s.write(postgresData(user)+"/PG_VERSION", "19\n")
				}
			},
		} {
			t.Run(name+", beneath "+beneath, func(t *testing.T) {
				s, _ := pgChanged(t)
				if name == "a new site" {
					s.mustDo(s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet))
				}
				before := pgContent(t, s)
				at := restartPHP
				if name == "a new site" { // whose PHP also starts before
					at = "/usr/bin/sync --file-system " + postgresDataDir
				}
				s.cutRestore(t, o, at)
				disk, aside := s.at(postgresDataDir), s.at("/disk")
				s.mustDo(os.Rename(disk, aside))
				s.mustDo(os.MkdirAll(disk, 0o711))
				leaves(s)
				delete(s.running, postgresUnit(user))
				for range 2 {
					if err := s.finishRestores(t.Context()); err == nil || !strings.Contains(err.Error(), "mount it") {
						t.Errorf("without the disk: %v", err)
					}
					if j, err := s.loadJournal(site); err != nil || j == nil || j.Phase != phaseReplacing {
						t.Fatalf("without the disk, the restore is settled: %+v, %v", j, err)
					}
				}
				if state := s.status(phpSite(t, "a.test")); !strings.Contains(state.Attention, "the data of PostgreSQL are on another disk") {
					t.Errorf("the panel says %q", state.Attention)
				}
				err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet)
				if name != "the files" && (err == nil || !strings.Contains(err.Error(), "mount it") || !strings.Contains(err.Error(), "--drop-previous-tables")) {
					t.Errorf("a deletion: %v", err)
				}
				if name == "the files" { // it goes, as nothing of the site is elsewhere
					return
				}
				s.mustDo(os.RemoveAll(disk))
				s.mustDo(os.Rename(aside, disk))
				s.mustDo(s.finishRestores(t.Context()))
				if after := pgContent(t, s); after != before {
					t.Errorf("before\n%s\nafter\n%s", before, after)
				}
				if name != "a new site" && s.read("/var/www/a.test/public/index.html") != "two" {
					t.Error("the files are those of the backup")
				}
				s.wantNoImport("afterwards")
			})
		}
	}
}

// If that disk is gone for good, the site can go as well, and come back from a backup.
func TestASiteWhosePostgresIsLostInARestore(t *testing.T) {
	s, _ := pgChanged(t)
	site := domain(t, "a.test")
	s.cutRestore(t, RestoreOptions{}, restartPHP)
	s.mustDo(os.RemoveAll(s.at(postgresDataDir)))
	delete(s.running, postgresUnit(phpSite(t, "a.test").User.String()))
	s.mustDo(s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true, DropPreviousTables: true}, quiet))
	s.record(func(dbs databases) { delete(dbs.Databases, "other") }) // of the other site
	s.mustRestore(t, RestoreOptions{Site: site, WithoutBackup: true})
	s.wantPG("afterwards", "films", "editor")
}

// The panel lists no database of a site in PostgreSQL, but there is one that somebody has made by hand, so its PostgreSQL stays.
func TestARestoreReplacesAPostgresWithoutAListedDatabase(t *testing.T) {
	for name, fails := range map[string]bool{"restored": false, "undone": true} {
		t.Run(name, func(t *testing.T) {
			s, _, p, _ := pgBackups(t)
			p.databases["hidden"] = &pgDatabase{owner: "intruder", content: "his"}
			p.roles["intruder"] = &pgRole{password: "his", super: true}
			if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", "films"), quiet); err != nil {
				t.Fatal(err)
			}
			s.backUp(t)
			if list, err := s.listDatabases(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, quiet); err != nil || !list.Postgres || len(list.Databases) != 1 {
				t.Errorf("the list for the question: %+v, %v", list, err)
			}
			before := pgContent(t, s)
			if fails {
				s.failOnce, s.fail[restartPHP] = true, "no"
			}
			err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Databases: true, WithoutBackup: true}, quiet)
			if (err != nil) != fails {
				t.Fatal(err)
			}
			if fails {
				if after := pgContent(t, s); after != before {
					t.Errorf("before\n%s\nafter\n%s", before, after)
				}
			} else if p := pgA(s); p.databases["hidden"] != nil || p.roles["intruder"] != nil {
				t.Errorf("what somebody has left is there: %v, %v", p.databases, p.roles)
			}
			s.wantInstance("afterwards", phpSite(t, "a.test"))
			s.wantNoImport("afterwards")
			s.mustCreatePG("a.test", "later", "later")
		})
	}
}

// The previous password can only come back with the help of PostgreSQL, and the site decides whether that answers. So nobody
// tries it again and again: the site is as it was but for that, and the panel says so.
func TestUndoingDoesNotWaitForPostgres(t *testing.T) {
	s, before := pgCut(t, RestoreOptions{Files: true})
	unit := postgresUnit(phpSite(t, "a.test").User.String())
	delete(s.running, unit)
	s.postgres.broken = map[string]bool{unit: true}
	s.mustDo(s.finishRestores(t.Context()))
	if state := s.status(phpSite(t, "a.test")); !strings.Contains(state.Attention, "the previous password of the database user editor could not be put back") || s.read("/var/www/a.test/public/index.html") != "two" {
		t.Errorf("the panel says %q", state.Attention)
	}
	s.wantNoImport("afterwards")
	s.postgres.broken = nil
	s.apply(phpSite(t, "a.test"))
	if after := pgContent(t, s); strings.Count(after, "\n") != strings.Count(before, "\n") || pgA(s).databases["films"].content != "films of today" {
		t.Errorf("before\n%s\nafter\n%s", before, after)
	}
}

// However many databases a site has, its PostgreSQL gets one chance to take their passwords, and one to take them back.
func TestAllPasswordsInPostgresChangeTogether(t *testing.T) {
	s, _, p, _ := pgBackups(t)
	s.mustCreatePG("a.test", "blog", "blog")
	s.mustCreatePG("a.test", "late", "late")
	s.backUp(t)
	then, now := map[string]string{}, map[string]string{}
	for db, user := range map[string]string{"films": "editor", "blog": "blog", "late": "late"} {
		then[user] = p.roles[user].password
		if _, err := s.resetDatabasePassword(t.Context(), s.dbReset(t, "a.test", db), quiet); err != nil {
			t.Fatal(err)
		}
		now[user] = p.roles[user].password
	}
	delete(p.databases, "late") // by the site, and its user as well
	delete(p.roles, "late")
	want := func(when string, hashes map[string]string) {
		t.Helper()
		for user, role := range p.roles {
			if role.password != hashes[user] {
				t.Errorf("%s: %s has another password", when, user)
			}
		}
	}
	changes := 0
	p.before = func(statement string) error {
		if statement == "BEGIN" {
			changes++
		}
		return nil
	}
	var failed *restoreJournal
	s.failOnce, s.fail[restartPHP] = true, "no"
	s.before = func(line string) {
		if strings.Contains(line, restartPHP) && failed == nil {
			want("before PHP starts", then)
			failed, _ = s.loadJournal(domain(t, "a.test"))
		}
	}
	if err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Files: true, WithoutBackup: true}, quiet); err == nil {
		t.Fatal("PHP has started")
	}
	want("undone", now)
	if changes != 2 {
		t.Errorf("they were changed in %d steps", changes)
	}

	// If something else has to be tried again, such as MariaDB, this is not.
	s.mustDo(os.MkdirAll(s.at(journalDir(failed.Site)), 0o700))
	s.mustDo(s.putBackPasswords(t.Context(), failed))
	if s.mustDo(s.putBackPasswords(t.Context(), failed)); changes != 3 {
		t.Errorf("they were changed in %d steps", changes)
	}
	failed.PasswordsBack = false
	s.postgres.broken = map[string]bool{postgresUnit(phpSite(t, "a.test").User.String()): true}
	delete(s.running, postgresUnit(phpSite(t, "a.test").User.String()))
	for i := range 3 {
		s.reset()
		s.mustDo(s.putBackPasswords(t.Context(), failed))
		if failed, _ = s.loadJournal(failed.Site); (len(s.lines()) > 0) != (i == 0) || failed.Databases[0].lostPassword() == "" && failed.Databases[1].lostPassword() == "" {
			t.Errorf("attempt %d: %q, %+v", i, s.lines(), failed)
		}
	}
}

// The user has given himself a password that no backup has, so undoing cannot bring it back either, and says that.
func TestAStrangePasswordInPostgresIsNotPutBack(t *testing.T) {
	s, r := pgChanged(t)
	pgA(s).roles["editor"].password = "md5" + strings.Repeat("0", 32)
	s.failOnce, s.fail[restartPHP] = true, "no"
	err := s.Restore(t.Context(), RestoreOptions{Site: domain(t, "a.test"), Files: true, WithoutBackup: true}, quiet)
	_, record := r.newest(t, "a.test")
	if err == nil || !strings.Contains(err.Error(), "the previous password of the database user editor could not be put back") || pgA(s).roles["editor"].password != record.inRecord("films").Hash {
		t.Errorf("%v, %+v", err, pgA(s).roles["editor"])
	}
}

// A backup from before there was a PostgreSQL brings a new one as well, with what the site has there.
func TestARestoreOfABackupWithoutPostgres(t *testing.T) {
	s, _, _, _ := pgBackups(t)
	for _, name := range []string{"films"} {
		if _, err := s.dropDatabase(t.Context(), s.dbDrop(t, "a.test", name), quiet); err != nil {
			t.Fatal(err)
		}
	}
	s.backUp(t)
	s.mustCreatePG("a.test", "blog", "blog")
	pgA(s).databases["blog"].content = "blog of today"
	pgA(s).roles["intruder"] = &pgRole{password: "his"}
	s.mustRestore(t, RestoreOptions{Site: domain(t, "a.test"), Databases: true, WithoutBackup: true})
	if p := pgA(s); p.roles["intruder"] != nil || p.databases["blog"].content != "blog of today" || len(p.databases) != 1 {
		t.Errorf("%v, %v", p.databases, p.roles)
	}
	s.wantPG("afterwards", "blog", "blog")
	s.wantNoImport("afterwards")
}

// A deletion tells where the only copy of the data is, and takes it only if somebody wants that.
func TestADeletionTellsWhereTheDataOfPostgresAre(t *testing.T) {
	s, _ := pgCut(t, RestoreOptions{})
	site, user := domain(t, "a.test"), phpSite(t, "a.test").User.String()
	s.fail["/usr/bin/systemctl stop "+postgresUnit(user)] = "no"
	err := s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true}, quiet)
	if path := importData(user); err == nil || !strings.Contains(err.Error(), "are still in "+path) || !strings.Contains(err.Error(), "sudo cp -a "+path+" /root/") {
		t.Errorf("a deletion: %v", err)
	}
	clear(s.fail)
	s.mustDo(s.DeleteSite(t.Context(), site, DeleteOptions{WithoutBackup: true, DropPreviousTables: true}, quiet))
	if left := s.leftOfPostgres(user); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}
