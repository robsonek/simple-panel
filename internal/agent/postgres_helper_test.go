package agent

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func init() { postgresPatience, postgresMakes = 200*time.Millisecond, 30*time.Second }

// inAHurry is for a test in which the data of a new PostgreSQL are late. All others wait for them, however slow the computer is.
func inAHurry(t *testing.T) {
	before := postgresMakes
	postgresMakes = 50 * time.Millisecond
	t.Cleanup(func() { postgresMakes = before })
}

// fakePostgres imitates the programs of PostgreSQL, as they were tried with 19.0.
type fakePostgres struct {
	mu     sync.Mutex               // for of, slow and initdb: the data of a new one are made while others go on
	of     map[string]*pgServer     // by what is in the file "id" of the data, which goes with the directory
	home   func(path string) string // where a file is
	error  string                   // SQLSTATE of each statement
	broken map[string]bool          // units that end at once, again and again
	silent map[string]bool          // by the user of the site, those that do not answer
	stuck  map[string]bool          // units that do not get to the end of their start
	slow   chan struct{}            // what initdb waits for, if it is there
	initdb error
	made   int
}

// pgServer is what the PostgreSQL of a site has. It knows the statements of the panel, and refuses what the real one has refused.
type pgServer struct {
	databases map[string]*pgDatabase
	roles     map[string]*pgRole
	ended     []string // the roles whose connections were ended
	sizeless  bool     // it does not get to the end of the sizes
	starts    int
	as        string          // who runs the statements
	current   postgresSetting // what he has set last
	byHand    int             // tables that somebody has made in the database "postgres"
	// before is called before each statement of the panel, and can have the program end there.
	before func(statement string) error
	// dumping is called in the middle of a dump, and can have it fail there.
	dumping func(name string) error
	loading func(name string) error // as dumping, in an import
	empty   bool                    // a dump has nothing, and there is no error

	lines     []string // about other addresses, which it goes by
	late      []string // that it is going to read, once it has answered waits times
	waits     int
	never     bool      // it does not get to that
	loaded    time.Time // when it has read its files
	keepsOpen bool      // the kernel does not close connections
	listens   bool      // for others
	taken     bool      // another program has the port at the other addresses
	visits    []pgVisit
	created   int                // roles
	lost      int                // tables and the like that the panel has deleted
	ends      int                // how often everybody from outside was to go
	saved     map[string]*pgRole // the roles before the transaction that has not ended, or nil
}

// pgVisit is somebody who is connected from another address.
type pgVisit struct {
	role    int // pgRole.id
	from    string
	signing bool // it has not said yet who it is, so PostgreSQL does not list it
}

type pgDatabase struct {
	owner string
	open  bool // for everybody, as any new one
	size  int
	// content is what pg_dump has of it, and settings are those that somebody has set for it, or for its user there.
	content  string
	settings []postgresSetting
}

type pgRole struct {
	password string
	super    bool
	objects  bool // it owns something elsewhere
	settings []postgresSetting

	id              int    // another one with each creation
	setting, member string // the role that it becomes, and the one that it has the rights of
	connect         *pgDatabase
	made            int // what it owns in its database
	allRows         bool
}

// server is the one of a site, or the new one of a restore. Before there is any, it is the one that is made first.
func (f *fakePostgres) server(user string) *pgServer {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.home != nil {
		if id, err := os.ReadFile(f.home(postgresData(user) + "/id")); err == nil {
			user = string(id)
		}
	}
	if f.of == nil {
		f.of = map[string]*pgServer{}
	}
	if f.of[user] == nil {
		f.of[user] = &pgServer{databases: map[string]*pgDatabase{}, roles: map[string]*pgRole{}}
	}
	return f.of[user]
}

func (f *fakePostgres) handle(s *server, c sysruntest.Call) (res sysrun.Result, mine bool, err error) {
	fails := func(stderr string) (sysrun.Result, bool, error) {
		return sysrun.Result{Stderr: stderr}, true, &sysrun.ExitError{Cmd: c.Path, Code: 1, Stderr: stderr}
	}
	switch c.Path {
	case "/usr/bin/dpkg-query":
		var out strings.Builder
		patterns := c.Args[slices.Index(c.Args, "--")+1:]
		for line := range strings.Lines(s.dpkg) {
			if len(patterns) == 0 || slices.ContainsFunc(patterns, func(pattern string) bool {
				ok, _ := filepath.Match(pattern, strings.Fields(line)[1])
				return ok
			}) {
				out.WriteString(line)
			}
		}
		return sysrun.Result{Stdout: out.String()}, true, nil
	case postgresPrograms + "/bin/initdb":
		data := strings.TrimPrefix(c.Args[0], "--pgdata=")
		user := strings.TrimSuffix(filepath.Base(data), postgresNew)
		if c.As == nil || int(c.As.UID) != s.recordedUID(user) || data != postgresData(user)+postgresNew {
			s.t.Errorf("initdb runs as %+v with %q", c.As, c.Args)
		}
		if err := f.makes(s, user, data); err != nil {
			return fails(err.Error())
		}
		return res, true, nil
	case postgresPrograms + "/bin/postgres":
		if c.As == nil || c.As.UID < minUID || c.As.GID != postgresID {
			s.t.Errorf("the configuration is tested as %+v", c.As)
		}
		if data, err := os.ReadFile(s.at(postgresOwn)); err == nil && strings.Contains(string(data), "nonsense") {
			return fails(`LOG:  unrecognized configuration parameter "nonsense"`)
		}
		return sysrun.Result{Stdout: "20000\n"}, true, nil
	case bubblewrap:
		program := c.Args[max(0, slices.IndexFunc(c.Args, func(arg string) bool { return strings.HasPrefix(arg, postgresPrograms) }))]
		if !strings.HasPrefix(program, postgresPrograms) {
			return res, false, nil
		}
		user, isImport := s.wantAsSite(c)
		unit := postgresUnit(user)
		if isImport {
			unit, user = importUnit(user), importOf(user)
		}
		if program == postgresPrograms+"/bin/initdb" {
			if err := f.makes(s, user, postgresData(user)); err != nil || !isImport || !slices.Contains(c.Args, "--pgdata="+importInside) {
				return fails(fmt.Sprint(err))
			}
			return res, true, nil
		}
		if uid := s.recordedUID(filepath.Base(user)); !slices.Contains(c.Args, fmt.Sprintf("--port=%d", uid)) ||
			program == postgresPrograms+"/bin/psql" && (!slices.Contains(c.Args, "--no-psqlrc") || !slices.ContainsFunc(c.Args, func(arg string) bool {
				name, ok := strings.CutPrefix(arg, "--dbname=")
				return ok && (name == "postgres" || f.server(user).databases[name] != nil)
			})) {
			s.t.Errorf("PostgreSQL of %s is asked with %q", user, c.Args)
		}
		if !s.running[unit] || f.silent[user] {
			return fails("psql: error: connection to server on socket failed: No such file or directory")
		}
		if f.error != "" {
			return fails("ERROR:  " + f.error + "\n")
		}
		if program == pgRestore {
			if err := f.server(user).load(s.t, c); err != nil {
				return fails("pg_restore: error: " + err.Error())
			}
			return res, true, nil
		}
		if program == pgDump {
			out, err := f.server(user).dump(s.t, c)
			if err != nil {
				res, mine, err := fails("pg_dump: error: " + err.Error())
				res.Stdout = out
				return res, mine, err
			}
			return sysrun.Result{Stdout: out}, true, nil
		}
		if p := f.server(user); p.waits > 0 && !p.never {
			if p.waits--; p.waits == 0 {
				p.lines, p.loaded = p.late, s.now()
			}
		}
		out, state := f.server(user).run(s.t, c)
		if state != "" {
			return fails(out + "ERROR:  " + state + "\n")
		}
		return sysrun.Result{Stdout: out}, true, nil
	case ssProgram:
		for user, acct := range s.mustAccounts().Users {
			if !strings.Contains(c.Args[len(c.Args)-1], fmt.Sprintf(":%d )", acct.UID)) {
				continue
			}
			p := f.server(user)
			for i, v := range p.visits {
				res.Stdout += fmt.Sprintf("ESTAB 0 0 198.51.100.1:%d [%s]:%d\n", acct.UID, v.from, 40000+i)
			}
			if c.Args[0] == "--kill" && !p.keepsOpen {
				p.visits = nil
			}
		}
		return res, true, nil
	case systemctl:
		unit := c.Args[len(c.Args)-1]
		if ofPostgres(unit) && strings.HasPrefix(strings.Join(c.Args, " "), "kill --kill-whom=main --signal=HUP ") {
			if user := strings.TrimSuffix(strings.TrimPrefix(unit, "sp-postgresql-"), ".service"); s.running[unit] {
				p := f.server(user)
				p.late, _ = s.linesNow(user)
				p.waits = 2
			}
			return res, true, nil
		}
		if ofPostgres(unit) && c.Args[0] == "stop" {
			f.server(strings.TrimSuffix(strings.TrimPrefix(unit, "sp-postgresql-"), ".service")).listens = false
			f.showListeners(s)
			return res, false, nil
		}
		if !ofPostgres(unit) || !slices.Contains([]string{"start", "restart"}, c.Args[0]) || c.Args[0] == "start" && s.running[unit] {
			return res, false, nil
		}
		user := strings.TrimSuffix(strings.TrimPrefix(unit, "sp-postgresql-"), ".service")
		delete(s.running, unit)
		for _, path := range []string{postgresUnitPath(user), postgresConf(user), postgresHBA(user), postgresIdent(user), postgresSlice(user), postgresData(user) + "/PG_VERSION"} {
			if ok, _ := s.exists(path); !ok {
				s.states[unit] = "activating auto-restart"
				return res, true, nil
			}
		}
		if f.broken[unit] || f.stuck[unit] {
			s.states[unit] = map[bool]string{true: "activating auto-restart", false: "activating start"}[f.broken[unit]]
			return res, true, nil
		}
		if groups, err := s.ids("/etc/group"); err != nil || groups[postgresGroup] != postgresID {
			s.t.Errorf("%s starts without its group: %v, %v", unit, groups, err)
		}
		if !s.leadsToPostgres(s.recordedUID(user)) {
			s.t.Errorf("%s starts before its site is led to it", unit)
		}
		p := f.server(user)
		p.starts++
		p.visits = nil
		p.lines, _ = s.linesNow(user)
		p.waits, p.loaded = 0, s.now()
		conf := s.read(postgresConf(user))
		p.listens = strings.Contains(conf, "\nlisten_addresses = '*'\n") && !p.taken
		if certified := strings.Contains(conf, "\nssl = on\n"); certified != strings.Contains(s.read(postgresUnitPath(user)), "\nLoadCredential=certificate:"+postgresTLS(user)+"\n") || p.listens && !certified {
			s.t.Errorf("%s does not have its certificate:\n%s", unit, conf)
		}
		s.running[unit] = true
		f.showListeners(s)
		delete(s.running, unit) // what goes on from here brings it
	}
	return res, false, nil
}

func (s *server) mustAccounts() accounts {
	s.t.Helper()
	accts, err := s.loadAccounts()
	s.mustDo(err)
	return accts
}

// showListeners writes which of them listen for others.
func (f *fakePostgres) showListeners(s *server) {
	accts := s.mustAccounts()
	table, n := "  sl  local_address\n", 0
	for user, acct := range accts.Users {
		if s.running[postgresUnit(user)] && f.server(user).listens {
			n++
			table += fmt.Sprintf("  %d: %032d:%04X %032d:0000 0A 00000000:00000000 00:00000000 00000000 0 0 %d 1\n", n, 0, acct.UID, 0, 5400+n)
			s.write(fmt.Sprintf("/proc/%d/comm", 5400+n), "postgres\n")
			s.link(fmt.Sprintf("socket:[%d]", 5400+n), fmt.Sprintf("/proc/%d/fd/3", 5400+n))
		}
	}
	s.write("/proc/net/tcp6", table)
}

// may returns what somebody at an address can do in a database with this password, as far as PostgreSQL decides it: "changes", "reads" or "".
func (p *pgServer) may(name, password, from string) string {
	role, db := p.roles[api.RemoteUser(name)], p.databases[name]
	named := func(line string) bool {
		words := strings.Fields(line)
		network, err := netip.ParsePrefix(words[3])
		return err == nil && words[0] == "hostssl" && words[1] == `"`+name+`"` && words[2] == `"`+api.RemoteUser(name)+`"` && words[4] == "scram-sha-256" && network.Contains(netip.MustParseAddr(from))
	}
	if !p.listens || role == nil || db == nil || role.connect != db || !slices.ContainsFunc(p.lines, named) {
		return ""
	}
	_, rest, _ := strings.Cut(role.password, ":")
	salt, err := base64.StdEncoding.DecodeString(strings.Split(rest, "$")[0])
	if verifier, _ := scramWith(password, salt); err != nil || verifier != role.password {
		return ""
	}
	switch {
	case role.setting == db.owner && role.member == db.owner:
		return "changes"
	case role.setting == "" && role.member == "pg_read_all_data":
		return "reads"
	}
	return "nothing"
}

// importOf is the name that fakePostgres has for the one that a restore fills.
func importOf(user string) string { return ".import/" + user }

// makes does what initdb does.
func (f *fakePostgres) makes(s *server, user, data string) error {
	s.write(data+"/postgresql.conf", "half of it")
	f.mu.Lock()
	slow, broken := f.slow, f.initdb
	f.mu.Unlock()
	if slow != nil {
		<-slow
	}
	if broken != nil {
		return broken
	}
	s.write(data+"/PG_VERSION", "19\n")
	f.mu.Lock()
	f.made++
	id := user
	if f.made > 1 && f.of[user] != nil || strings.HasPrefix(user, ".") {
		id = fmt.Sprintf("%s %d", user, f.made)
	}
	f.mu.Unlock()
	s.write(data+"/id", id)
	return nil
}

// wantAsSite looks at the sandbox of a program that talks to a PostgreSQL, and returns whose that is, and whether it is the one
// that a restore fills. That has a way in which only root can open, and a group that no process of the site has.
func (s *server) wantAsSite(c sysruntest.Call) (user string, isImport bool) {
	s.t.Helper()
	sandbox := c.Args[:slices.Index(c.Args, "--")]
	from, to := sandbox[len(sandbox)-2], sandbox[len(sandbox)-1]
	user = filepath.Base(from)
	uid := s.recordedUID(user)
	if isImport = to == importInside; isImport {
		rights := strings.Join(c.Args[len(sandbox):], " ")
		if c.As != nil || from != importData(user) || !strings.HasPrefix(rights, fmt.Sprintf("-- /usr/bin/setpriv --reuid=%d --regid=65534 --clear-groups --inh-caps=-all --no-new-privs -- %s ", uid, prlimit)) {
			s.t.Errorf("the new PostgreSQL of %s is asked with %q as %+v", user, c.Args, c.As)
		}
	} else if c.As == nil || int(c.As.UID) != uid || from != postgresData(user) || to != from || !slices.Contains(c.Args, prlimit) {
		s.t.Errorf("PostgreSQL of %s is asked with %q as %+v", user, c.Args, c.As)
	}
	if !slices.Contains(sandbox, "--unshare-net") {
		s.t.Errorf("a program of %s has the network: %q", user, c.Args)
	}
	return user, isImport
}

func (p *pgServer) dump(t *testing.T, c sysruntest.Call) (string, error) {
	t.Helper()
	name, _ := strings.CutPrefix(c.Args[len(c.Args)-1], "--dbname=")
	if !slices.Contains(c.Args, "--username=postgres") || !slices.Contains(c.Args, "--format=custom") || !slices.ContainsFunc(c.Env, func(v string) bool { return strings.HasPrefix(v, "PGOPTIONS=-c client_connection_check_interval=") }) {
		t.Errorf("a dump with %q, %q", c.Args, c.Env)
	}
	db := p.databases[name]
	if db == nil {
		return "", fmt.Errorf("database %q does not exist", name)
	}
	if p.dumping != nil {
		if err := p.dumping(name); err != nil {
			return "PGDMP" + db.content[:len(db.content)/2], err
		}
	}
	if p.empty {
		return "", nil
	}
	return "PGDMP" + db.content, nil
}

// load does what pg_restore does.
func (p *pgServer) load(t *testing.T, c sysruntest.Call) error {
	t.Helper()
	name := strings.TrimPrefix(c.Args[len(c.Args)-1], "--dbname=")
	db := p.databases[name]
	if db == nil || p.roles[db.owner] == nil || !slices.Contains(c.Args, "--username="+db.owner) || db.open || db.content != "" {
		t.Errorf("an import with %q into %+v", c.Args, db)
		return errors.New("there is no such database")
	}
	for _, option := range []string{"--exit-on-error", "--no-owner", "--no-privileges", "--format=custom"} {
		if !slices.Contains(c.Args, option) {
			t.Errorf("an import without %s", option)
		}
	}
	content, ok := strings.CutPrefix(c.Stdin, "PGDMP")
	if !ok {
		return errors.New("input file does not appear to be a valid archive")
	}
	db.content = content[:len(content)/2]
	if p.loading != nil {
		if err := p.loading(name); err != nil {
			return err
		}
	}
	db.content = content
	if strings.Contains(content, "evil") {
		return errors.New("could not execute query: ERROR:  the words of the site")
	}
	if p.roles[db.owner].super = strings.Contains(content, "king"); p.roles[db.owner].super { // what PostgreSQL never lets him do
		return nil
	}
	if strings.Contains(content, "sly") { // what its user may do outside of it
		p.roles[db.owner].password = "his own"
		p.roles[db.owner].settings = []postgresSetting{{settingOfUser, "default_transaction_read_only", "on"}}
		db.settings = []postgresSetting{{settingOfDatabase, "x", "y"}, {settingOfBoth, "x", "y"}}
	}
	return nil
}

var (
	pgQuoted  = regexp.MustCompile(`"([^"]+)"`)
	pgLiteral = regexp.MustCompile(`'([^']*)'`)
	pgBecomes = regexp.MustCompile(`^ALTER ROLE "[^"]+" SET role = '[^']+'$`)
	pgAlter   = regexp.MustCompile(`^ALTER ROLE "[^"]+"(?: LOGIN)? PASSWORD '(SCRAM-SHA-256\$[^']+)'$`)
	pgSet     = regexp.MustCompile(`^ALTER (ROLE|DATABASE) "([^"]+)"(?: IN DATABASE "([^"]+)")? SET (.+) FROM CURRENT$`)
)

func (p *pgServer) run(t *testing.T, c sysruntest.Call) (out, state string) {
	t.Helper()
	defer p.undo()
	p.as, p.current = "postgres", postgresSetting{}
	for statement := range strings.SplitSeq(strings.TrimSuffix(c.Stdin, ";\n"), ";\n") {
		if p.before != nil {
			if err := p.before(statement); err != nil {
				return out, "57P01"
			}
		}
		said, state := p.one(t, statement)
		if state != "" {
			return out, state
		}
		out += said
	}
	return out, ""
}

// without returns who is connected with a role that is gone.
func (p *pgServer) without() []pgVisit {
	return slices.DeleteFunc(slices.Clone(p.visits), func(v pgVisit) bool {
		return slices.ContainsFunc(slices.Collect(maps.Values(p.roles)), func(role *pgRole) bool { return role.id == v.role })
	})
}

// undo is the end of a program in a transaction.
func (p *pgServer) undo() {
	if p.saved != nil {
		p.roles, p.saved = p.saved, nil
	}
}

func (p *pgServer) one(t *testing.T, statement string) (out, state string) {
	t.Helper()
	yes := map[bool]string{true: "t", false: "f"}
	var names, texts []string
	for _, m := range pgQuoted.FindAllStringSubmatch(statement, -1) {
		names = append(names, m[1])
	}
	for _, m := range pgLiteral.FindAllStringSubmatch(statement, -1) {
		texts = append(texts, m[1])
	}
	switch {
	case strings.HasPrefix(statement, "SELECT d.oid IS NOT NULL"):
		db, role := p.databases[texts[0]], p.roles[texts[1]]
		return fmt.Sprintf("%s|%s|%s\n", yes[db != nil], yes[db != nil && role != nil && db.owner == texts[1]], yes[role != nil]), ""
	case statement == "BEGIN":
		p.saved = map[string]*pgRole{}
		for name, role := range p.roles {
			same := *role
			p.saved[name] = &same
		}
	case statement == "COMMIT":
		p.saved = nil
	case strings.HasPrefix(statement, "SELECT d.datname FROM pg_authid r JOIN pg_database d"):
		for one := range strings.SplitSeq(statement, " UNION ALL ") {
			texts := pgLiteral.FindAllStringSubmatch(one, -1)
			db, role := p.databases[texts[0][1]], p.roles[texts[1][1]]
			setting, member := "", texts[len(texts)-1][1]
			if strings.Contains(one, "ARRAY['{role=") {
				setting = strings.Trim(texts[4][1], "{}")[len("role="):]
			}
			if db != nil && role != nil && role.password == texts[2][1] && role.connect == db && role.setting == setting && role.member == member && role.allRows == !strings.Contains(one, "NOT r.rolbypassrls") &&
				(len(p.without()) == 0 || !strings.Contains(one, " AND NOT EXISTS (SELECT "+withoutRole+")")) {
				out += texts[0][1] + "\n"
			}
		}
		return out, ""
	case strings.HasPrefix(statement, "ALTER ROLE ") && strings.HasSuffix(statement, `" BYPASSRLS`) && p.roles[names[0]] != nil:
		p.roles[names[0]].allRows = true
	case strings.HasPrefix(statement, "SELECT count(*) FROM pg_roles WHERE rolname = "):
		return fmt.Sprintf("%d\n", map[bool]int{true: 1}[p.roles[texts[0]] != nil]), ""
	case strings.HasPrefix(statement, "REASSIGN OWNED BY ") && p.roles[names[0]] != nil && p.roles[names[1]] != nil:
		p.roles[names[0]].made = 0
	case strings.HasPrefix(statement, "DROP OWNED BY ") && p.roles[names[0]] != nil:
		p.lost += p.roles[names[0]].made // it deletes what he still owns
		p.roles[names[0]].connect, p.roles[names[0]].made = nil, 0
	case statement == `DROP ROLE "`+strings.Join(names, "")+`"` && p.roles[names[0]] != nil:
		if role := p.roles[names[0]]; role.objects || role.connect != nil || role.made > 0 {
			return "", "2BP01"
		}
		delete(p.roles, names[0])
	case strings.HasPrefix(statement, "GRANT CONNECT ON DATABASE ") && p.databases[names[0]] != nil && p.roles[names[1]] != nil:
		p.roles[names[1]].connect = p.databases[names[0]]
	case strings.HasPrefix(statement, "GRANT pg_read_all_data TO ") && p.roles[names[0]] != nil:
		p.roles[names[0]].member = "pg_read_all_data"
	case strings.HasPrefix(statement, "GRANT ") && strings.HasSuffix(statement, " WITH INHERIT FALSE, SET TRUE") && p.roles[names[0]] != nil && p.roles[names[1]] != nil:
		p.roles[names[1]].member = names[0]
	case pgBecomes.MatchString(statement) && p.roles[names[0]] != nil:
		p.roles[names[0]].setting = texts[0]
	case strings.HasPrefix(statement, "SELECT pg_conf_load_time() >= to_timestamp(") && strings.HasSuffix(statement, "/ 1000000.0) AND NOT EXISTS (SELECT FROM pg_hba_file_rules WHERE error IS NOT NULL)"):
		number, _, _ := strings.Cut(strings.TrimPrefix(statement, "SELECT pg_conf_load_time() >= to_timestamp("), " ")
		since, err := strconv.ParseInt(number, 10, 64)
		if err != nil {
			t.Error(err)
		}
		return yes[p.loaded.UnixMicro() >= since] + "\n", ""
	case statement == endOfOutside:
		p.ends++
		p.visits = slices.DeleteFunc(p.visits, func(v pgVisit) bool { return !v.signing })
		return "1\n", ""
	case strings.HasPrefix(statement, "SELECT count(pg_terminate_backend(a.pid)) FROM pg_stat_activity a LEFT JOIN pg_authid r"):
		gone := p.without()
		p.visits = slices.DeleteFunc(p.visits, func(v pgVisit) bool { return slices.Contains(gone, v) })
		return "1\n", ""
	case statement == "CHECKPOINT":
		return "", ""
	case strings.HasPrefix(statement, "SET SESSION AUTHORIZATION "):
		p.as = names[0]
		return "", ""
	case strings.HasPrefix(statement, "SELECT set_config("):
		if texts[0] == "log_statement" {
			return "", "42501"
		}
		p.current = postgresSetting{Name: texts[0], Value: texts[1]}
		return "f\n", ""
	case pgSet.MatchString(statement):
		m := pgSet.FindStringSubmatch(statement)
		if p.current.Name != strings.ReplaceAll(m[4], `"`, "") || (p.as == "postgres") != strings.Contains(p.current.Name, ".") {
			t.Errorf("%s with %+v as %s", statement, p.current, p.as)
		}
		set := p.current
		switch {
		case m[1] == "DATABASE":
			set.Of = settingOfDatabase
			p.databases[m[2]].settings = append(p.databases[m[2]].settings, set)
		case m[3] != "":
			set.Of = settingOfBoth
			p.databases[m[3]].settings = append(p.databases[m[3]].settings, set)
		default:
			set.Of = settingOfUser
			p.roles[m[2]].settings = append(p.roles[m[2]].settings, set)
		}
	case strings.HasPrefix(statement, "ALTER ") && strings.HasSuffix(statement, " RESET ALL"):
		of := map[bool]string{true: settingOfDatabase, false: settingOfBoth}[strings.HasPrefix(statement, "ALTER DATABASE ")]
		if len(names) == 1 && of == settingOfBoth {
			p.roles[names[0]].settings = nil
			break
		}
		db := p.databases[names[len(names)-1]]
		db.settings = slices.DeleteFunc(db.settings, func(s postgresSetting) bool { return s.Of == of })
	case statement == "SELECT count(*) FROM pg_roles WHERE rolsuper":
		n := 1 // postgres itself
		for _, role := range p.roles {
			if role.super {
				n++
			}
		}
		return fmt.Sprintf("%d\n", n), ""
	case statement == "SELECT 1":
		return "1\n", ""
	case strings.HasPrefix(statement, "SELECT json_build_object('Database', EXISTS (SELECT FROM pg_database WHERE datname = "):
		db, role := p.databases[texts[1]], p.roles[texts[3]]
		said := map[string]any{"Database": db != nil, "Hash": nil, "Settings": nil}
		var settings []postgresSetting
		if role != nil && role.password != "" {
			said["Hash"] = role.password
		}
		if role != nil {
			settings = append(settings, role.settings...)
		}
		if db != nil {
			settings = append(settings, db.settings...)
		}
		if len(settings) > 0 {
			said["Settings"] = settings
		}
		data, err := json.Marshal(said)
		if err != nil {
			t.Error(err)
		}
		return string(data) + "\n", ""
	case strings.HasPrefix(statement, "SELECT json_object_agg(rolname, coalesce(rolpassword, '')) FROM pg_authid WHERE rolname IN ("):
		hashes := map[string]string{}
		for _, name := range texts[1:] {
			if p.roles[name] != nil {
				hashes[name] = p.roles[name].password
			}
		}
		if len(hashes) == 0 {
			return "\n", ""
		}
		data, err := json.Marshal(hashes)
		if err != nil {
			t.Error(err)
		}
		return string(data) + "\n", ""
	case strings.HasPrefix(statement, "SELECT count(pg_terminate_backend(pid))"):
		p.ended = append(p.ended, texts[0])
		return "1\n", ""
	case strings.HasPrefix(statement, "SELECT (SELECT count(*) FROM pg_database WHERE datname NOT IN ('postgres', 'template0', 'template1'") && strings.HasSuffix(statement, ")) + (SELECT count(*) FROM pg_class WHERE oid >= 16384)"):
		n := p.byHand
		for name := range p.databases {
			if !slices.Contains(texts, name) {
				n++
			}
		}
		return fmt.Sprintf("%d\n", n), ""
	case strings.HasPrefix(statement, "SELECT datname"):
		if p.sizeless && strings.Contains(statement, "pg_database_size") {
			return "", "57014"
		}
		for _, name := range texts {
			if db := p.databases[name]; db != nil {
				if out += name; strings.Contains(statement, "pg_database_size") {
					out += fmt.Sprintf("|%d", db.size)
				}
				out += "\n"
			}
		}
		return out, ""
	case strings.HasPrefix(statement, "CREATE DATABASE ") && strings.HasSuffix(statement, " TEMPLATE template0") && strings.Contains(statement, `" OWNER "`):
		switch {
		case p.databases[names[0]] != nil:
			return "", "42P04"
		case p.roles[names[1]] == nil:
			return "", "42704"
		}
		p.databases[names[0]] = &pgDatabase{owner: names[1], open: true, size: 7000000}
	case strings.HasPrefix(statement, "DROP DATABASE IF EXISTS ") && strings.HasSuffix(statement, " WITH (FORCE)"):
		delete(p.databases, names[0])
	case strings.HasPrefix(statement, "REVOKE ALL ON DATABASE ") && strings.HasSuffix(statement, " FROM PUBLIC"):
		p.databases[names[0]].open = false
	case strings.HasPrefix(statement, "CREATE ROLE "):
		if p.roles[names[0]] != nil {
			return "", "42710"
		}
		p.created++
		p.roles[names[0]] = &pgRole{id: p.created}
		if len(texts) == 1 && strings.HasPrefix(statement, `CREATE ROLE "`+names[0]+`" LOGIN PASSWORD '`) {
			p.roles[names[0]].password = texts[0]
		}
	case strings.HasPrefix(statement, "ALTER ROLE "):
		m, role := pgAlter.FindStringSubmatch(statement), p.roles[names[0]]
		if role == nil || m == nil {
			t.Errorf("not understood: %s", statement)
			return "", "42704"
		}
		role.password = m[1]
	case strings.HasPrefix(statement, "DROP ROLE IF EXISTS "):
		role := p.roles[names[0]]
		for _, db := range p.databases {
			if role != nil && (role.objects || db.owner == names[0]) {
				return "", "2BP01"
			}
		}
		delete(p.roles, names[0])
	default:
		t.Errorf("the test does not know the statement %q", statement)
		return "", "42601"
	}
	return "", ""
}

// hasPostgresPrograms has the packages of PostgreSQL on a server.
func (s *server) hasPostgresPrograms() {
	if s.postgres == nil {
		s.postgres = &fakePostgres{home: s.at}
	}
	s.write(postgresInstalled, "")
	if !strings.Contains(s.dpkg, "postgresql-19") {
		s.dpkg += strings.Join(anyPostgres, "\n") + "\n"
	}
	s.write(createClusterConf, string(clusterFile().data))
}

// pgSites is a server with the packages of PostgreSQL, MariaDB, and the sites a.test and b.test. It returns what the
// PostgreSQL of a.test is going to have.
func pgSites(t *testing.T) (*server, func() *pgServer) {
	t.Helper()
	s := postgresServerOf(t)
	m := &fakeMariaDB{databases: map[string]bool{}, users: map[string]bool{}}
	s.mariadb = m.run
	s.apply(phpSite(t, "a.test"))
	s.apply(staticSite(t, "b.test"))
	s.reset()
	return s, func() *pgServer { return s.postgres.server(phpSite(t, "a.test").User.String()) }
}

func (s *server) stuckPG(site string) {
	s.postgres.silent = map[string]bool{ident.DeriveSiteUser(domain(s.t, site)).String(): true}
}

func (s *server) createPG(site, name, user string) (string, error) {
	s.t.Helper()
	req := newDB(s.t, site, name, user)
	req.Kind = api.PostgreSQL
	secret, err := s.createDatabase(s.t.Context(), req, quiet)
	return secret.Password, err
}

func (s *server) mustCreatePG(site, name, user string) string {
	s.t.Helper()
	password, err := s.createPG(site, name, user)
	if err != nil {
		s.t.Fatal(err)
	}
	return password
}

// wantPG looks at a database of a.test as it is to be: of its user, and closed to everybody else.
func (s *server) wantPG(when, name, user string) {
	s.t.Helper()
	spec := phpSite(s.t, "a.test")
	p := s.postgres.server(spec.User.String())
	db, role := p.databases[name], p.roles[user]
	if db == nil || role == nil || db.open || db.owner != user || !strings.HasPrefix(role.password, "SCRAM-SHA-256$4096:") {
		s.t.Errorf("%s: %s: %+v, %+v", when, name, db, role)
	}
	s.wantInstance(when, spec)
}

// wantInstance looks at the PostgreSQL of a site as it is to be.
func (s *server) wantInstance(when string, spec api.SiteSpec) {
	s.t.Helper()
	user := spec.User.String()
	uid := s.recordedUID(user)
	if unit := postgresUnit(user); !s.running[unit] || !s.enabled[unit] || !s.leadsToPostgres(uid) {
		s.t.Errorf("%s: %s runs %v, with the server %v, and the site is led to it %v", when, unit, s.running[unit], s.enabled[unit], s.leadsToPostgres(uid))
	}
	for _, f := range s.instanceFiles(spec, uid) {
		if wrong, err := s.check(f); err != nil || wrong != "" {
			s.t.Errorf("%s: %s, %v", when, wrong, err)
		}
	}
	for _, path := range []string{postgresData(user) + postgresNew, postgresData(user) + postgresGone, markerPath(postgresMarker(user))} {
		if there, _ := s.exists(path); there {
			s.t.Errorf("%s: %s is left", when, path)
		}
	}
}

func (s *server) instanceFiles(spec api.SiteSpec, uid int) []file {
	s.t.Helper()
	files, err := s.postgresFiles(spec, uid)
	s.mustDo(err)
	return files
}

// leftOfPostgres are all files, units and lines that have to do with the PostgreSQL of a site.
func (s *server) leftOfPostgres(user string) (left []string) {
	s.t.Helper()
	for _, dir := range []string{"/etc", stateDir} {
		s.mustDo(filepath.WalkDir(s.at(dir), func(path string, _ os.DirEntry, err error) error {
			if name := strings.TrimPrefix(path, s.root); strings.Contains(name, user) && strings.Contains(name, "postgresql") {
				left = append(left, name)
			}
			return err
		}))
	}
	if unit := postgresUnit(user); s.running[unit] || s.enabled[unit] {
		left = append(left, unit+" runs")
	}
	return left
}

// listens has somebody listen at a port, in hexadecimal digits.
func (s *server) listens(port, inode string) {
	s.write("/proc/net/tcp", "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n   0: 0100007F:"+port+" 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 "+inode+" 1\n")
}
