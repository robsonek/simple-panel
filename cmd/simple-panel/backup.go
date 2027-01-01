package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const backupUsage = `usage: simple-panel backup setup [FLAGS]            add or change the remote repository
       simple-panel backup forget-remote [--yes]   give up the remote repository; nothing in
                                                   it is deleted
       simple-panel backup retention               show for how long backups are kept
       simple-panel backup retention [--days N] [--weeks N] [--months N] [--yes]
                                                   keep all of the last N days, at least 3,
                                                   and one of each of the last N weeks and
                                                   months that have one, in every place;
                                                   what you leave out stays as it is.
                                                   Older ones go from this server now
       simple-panel backup retention [--days N] [--weeks N] [--months N] --once [--yes]
                                                   for a full disk: delete the others now,
                                                   from this server only, and keep the
                                                   numbers for later as they are
       simple-panel backup limit --hours N         give the backup of each site N hours in
                                                   each place, 6 unless you change it
       simple-panel backup unlock [--from local|remote] [--force]
                                                   remove what a program that was killed has
                                                   left behind and that keeps others out
       simple-panel backup run [--site DOMAIN]     back up everything or one site now
       simple-panel backup list [--site DOMAIN] [--from local|remote]
       simple-panel backup restore --site DOMAIN [--snapshot ID] [--from local|remote]
                                   [--files] [--db] [--no-safety-backup]
       simple-panel backup restore --all [--from local|remote]

restore brings back the newest backup unless you give an ID, which list shows. One that
another restore has made of the state before it counts only if there is no other. With
neither --files nor --db it restores both. A site that is not on this server is
created with all its settings. --all does that for every site that is missing here.

--site is what a site on this server is called now. Its backups are under the name with
which it was created, which list shows. For a site that is not here, or if another one
has that name by now, say --first-name DOMAIN instead. run, list and restore know both.

backup setup asks for what is missing, or takes it from these flags:
  --s3-endpoint URL --s3-bucket NAME [--s3-prefix PATH] [--s3-region NAME]
  --s3-credentials-file FILE       the access key and the secret key, on two lines
  --sftp USER@HOST:DIRECTORY [--sftp-port N]
  --sftp-fingerprint SHA256:...    of the host key of that server
  --recovery-key-file FILE         to use a repository that exists already
  --append-only                    never delete anything there, see the documentation;
                                   this stays so until you give --append-only=false
  --unlock                         remove the locks of a server that is gone
  --non-interactive                do not ask`

var backupCommands = map[string]func([]string, io.Writer, *flag.FlagSet) (func(context.Context) error, error){
	"setup":         backupSetup,
	"forget-remote": backupForgetRemote,
	"retention":     backupRetention,
	"limit":         backupLimit,
	"unlock":        backupUnlock,
	"run":           backupRun,
	"list":          backupList,
	"restore":       backupRestore,
	"network":       backupNetwork, // internal, started by the agent
}

func backupCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, backupUsage)
		return 2
	}
	command := backupCommands[args[0]]
	if command == nil {
		fmt.Fprintln(stderr, backupUsage)
		return 2
	}
	flags := flag.NewFlagSet("simple-panel backup "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, backupUsage) }
	run, err := command(args[1:], stdout, flags)
	if err != nil {
		if !errors.Is(err, errShown) {
			fmt.Fprintf(stderr, "simple-panel backup %s: %v\n%s\n", args[0], err, backupUsage)
		}
		return 2
	}
	return asRoot(ctx, "backup "+args[0], stderr, func(ctx context.Context) error { return reason(run(ctx)) })
}

// errShown means that package flag has printed what is wrong.
var errShown = errors.New("wrong flags")

func parseFlags(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return errShown
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return nil
}

// reason is an error of the agent without the code for its protocol.
func reason(err error) error {
	if reported, ok := errors.AsType[*rpc.Error](err); ok {
		return errors.New(reported.Message)
	}
	return err
}

// printTo shows progress on the terminal, each message as one line: a site can have chosen a part of it.
func printTo(w io.Writer) rpc.Progress {
	return func(message string) { fmt.Fprintln(w, status.Line(message)) }
}

// placeFlag is a place for backups, or "" for any.
func placeFlag(flags *flag.FlagSet) *string {
	place := new(string)
	flags.Func("from", "", func(s string) error {
		if s != api.BackupLocal && s != api.BackupRemote {
			return errors.New("must be local or remote")
		}
		*place = s
		return nil
	})
	return place
}

// siteMeant is the site that a command is about. Somebody at a terminal says what it is called now, with --site. The agent says
// api.SiteSpec.Domain with --first-name, which can be the present name of another one.
type siteMeant struct{ called, first *ident.Domain }

func siteFlag(flags *flag.FlagSet) *siteMeant {
	site := new(siteMeant)
	flags.Func("site", "", given(&site.called, ident.ParseDomain))
	flags.Func("first-name", "", given(&site.first, ident.ParseDomain))
	return site
}

func (s siteMeant) given() bool { return s != siteMeant{} }

// find returns the api.SiteSpec.Domain of the site, or nil if none was given.
func (s siteMeant) find(a *operations.Agent) (*ident.Domain, error) {
	if s.first != nil || s.called == nil {
		return s.first, nil
	}
	site, err := a.SiteCalled(*s.called)
	return &site, err
}

// backupForgetRemote ends the backups in the remote place. Whoever wants another one uses
// "backup setup", which replaces it.
func backupForgetRemote(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	sure := flags.Bool("yes", false, "")
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	return alone(func(ctx context.Context) error {
		a := operations.New(sysrun.Exec{})
		place, ok, err := a.RemotePlace()
		if err != nil {
			return err
		}
		if ok && !*sure { // if not, it says so
			q := &asker{ctx: ctx}
			defer q.close()
			if err := q.open(); err != nil {
				return errors.New("there is no terminal to ask questions on; nothing was changed. In a script, use --yes")
			}
			if _, err := q.answer(forgetQuestion(place), yes); err != nil {
				return err
			}
		}
		if err := a.ForgetRemote(ctx); err != nil {
			return err
		}
		fmt.Fprintln(stdout, forgotten(place))
		setup.Audit(ctx, sysrun.Exec{}, stdout, "backup.forget-remote", place.Address)
		return nil
	}), nil
}

func forgetQuestion(place operations.ForgottenRemote) string {
	return fmt.Sprintf("This server stops using its remote place for backups, %s.\nNothing is deleted there, but from now on new backups are only on this server. If its disk breaks, they are lost with the sites.\n%s\nIs the place to be given up? Enter yes.",
		cmp.Or(place.Address, "whose settings cannot be read"), keyOf(place))
}

// keyOf says which recovery key the backups in a remote place need. Without it they are lost.
func keyOf(place operations.ForgottenRemote) string {
	show := "To see it, run: sudo cat " + operations.RemoteKeyPath + ". Once another place is set up, it is not on this server any more."
	switch {
	case place.UnknownKey:
		return "It is not known which recovery key the backups there have, because a file with a key cannot be read. Make sure that you have theirs. If it is not the one that the setup of this server has shown, it should be in " + operations.RemoteKeyPath + "."
	case place.OtherKey:
		return "The backups there have a recovery key of their own, not the one of this server. Make sure that you have it. " + show
	}
	return "The backups there have the same recovery key as those on this server. Make sure that you have it."
}

// forgotten says what is left to do.
func forgotten(place operations.ForgottenRemote) string {
	text := "New backups are only on this server now. Those in the remote place stay until you delete them there: nothing expires any more.\n" + keyOf(place) + "\n"
	if place.SFTP {
		text += "This server can still log in there. If it is not to, delete its key from ~/.ssh/authorized_keys on the other server.\n"
	} else {
		text += "This server has deleted its access key of S3. If nothing else needs that key, delete it at your provider as well.\n"
	}
	text += "To use this place again, or another one, run: sudo simple-panel backup setup"
	if place.AppendOnly {
		text += "\nThis server never deleted anything there. If that is to stay so when you use the place again, give --append-only once more."
	}
	return text
}

func backupRetention(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	var change operations.RetentionChange
	number := func(into **int) func(string) error {
		return func(s string) error {
			n, err := strconv.Atoi(s)
			if err != nil {
				return errors.New("must be a number")
			}
			*into = &n
			return nil
		}
	}
	flags.Func("days", "", number(&change.Days))
	flags.Func("weeks", "", number(&change.Weeks))
	flags.Func("months", "", number(&change.Months))
	flags.BoolVar(&change.Once, "once", false, "")
	sure := flags.Bool("yes", false, "")
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	if change.Once && change.Days == nil && change.Weeks == nil && change.Months == nil {
		return nil, errors.New("say with --once how many days, weeks or months are to stay")
	}
	if change.Days == nil && change.Weeks == nil && change.Months == nil {
		return func(ctx context.Context) error {
			plan, err := operations.New(sysrun.Exec{}).PlanRetention(ctx, change)
			if err == nil {
				fmt.Fprintln(stdout, status.Plain(strings.Join(plan.Describe(), "\n"))) // with what a place has answered
			}
			return err
		}, nil
	}
	return alone(func(ctx context.Context) error {
		q := &asker{ctx: ctx}
		defer q.close()
		confirm := func(question string) error {
			if err := q.open(); err != nil {
				return errors.New("there is no terminal to ask questions on; nothing was changed. In a script, use --yes")
			}
			_, err := q.answer(question, yes)
			return err
		}
		if err := changeRetention(ctx, operations.New(sysrun.Exec{}), change, *sure, confirm, stdout); err != nil {
			return err
		}
		setup.Audit(ctx, sysrun.Exec{}, stdout, "backup.retention", said(change))
		return nil
	}), nil
}

// keeper is what decides for how long backups are kept.
type keeper interface {
	PlanRetention(context.Context, operations.RetentionChange) (operations.RetentionPlan, error)
	SetRetention(context.Context, operations.RetentionChange, rpc.Progress) error
}

// changeRetention says how many backups a change deletes, has that confirmed, and makes it.
func changeRetention(ctx context.Context, a keeper, change operations.RetentionChange, sure bool, confirm func(question string) error, stdout io.Writer) error {
	confirmed := ""
	for {
		plan, err := a.PlanRetention(ctx, change)
		if err != nil {
			return err
		}
		// It can be another question after the answer, because a backup has ended meanwhile: then more go than was
		// confirmed.
		question := plan.Question()
		if question == "" || question == confirmed {
			break
		}
		fmt.Fprintln(stdout, status.Plain(question)) // with what a place has answered
		if sure {
			break
		}
		if err := confirm("Is that right? Enter yes."); err != nil {
			return err
		}
		confirmed = question
	}
	return a.SetRetention(ctx, change, printTo(stdout))
}

// said is a change for the log: only what root has given.
func said(change operations.RetentionChange) string {
	var all []string
	for _, unit := range []struct {
		n    *int
		name string
	}{{change.Days, "days"}, {change.Weeks, "weeks"}, {change.Months, "months"}} {
		if unit.n != nil {
			all = append(all, fmt.Sprintf("%d %s", *unit.n, unit.name))
		}
	}
	if change.Once {
		all = append(all, "once, on this server")
	}
	return strings.Join(all, ", ")
}

func backupLimit(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	hours := flags.Int("hours", 0, "")
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	return alone(func(ctx context.Context) error {
		if err := operations.New(sysrun.Exec{}).SetBackupLimit(*hours); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "From the next backup on, each site may take %d hours in each place.\n", *hours)
		setup.Audit(ctx, sysrun.Exec{}, stdout, "backup.limit", fmt.Sprintf("%d hours", *hours))
		return nil
	}), nil
}

func backupUnlock(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	place := placeFlag(flags)
	force := flags.Bool("force", false, "")
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		if err := operations.New(sysrun.Exec{}).Unlock(ctx, *place, *force, printTo(stdout)); err != nil {
			return err
		}
		setup.Audit(ctx, sysrun.Exec{}, stdout, "backup.unlock", *place)
		return nil
	}, nil
}

func backupRun(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	site := siteFlag(flags)
	why := flags.String("reason", "", "") // internal: of a backup that the agent asks for
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	if *why != "" && (*why != api.BackupBeforeDeletion || !site.given()) {
		return nil, errors.New("--reason is for the agent only")
	}
	return func(ctx context.Context) error {
		a := operations.New(sysrun.Exec{})
		if domain, err := site.find(a); err != nil {
			return err
		} else if domain != nil {
			return a.RunBackup(ctx, *domain, *why, printTo(stdout))
		}
		return a.RunBackups(ctx, printTo(stdout))
	}, nil
}

func backupList(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	site, place := siteFlag(flags), placeFlag(flags)
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		a := operations.New(sysrun.Exec{})
		domain, err := site.find(a)
		if err != nil {
			return err
		}
		snaps, panel, err := a.Snapshots(ctx, domain, *place)
		return printBackups(stdout, cmp.Or(site.called, site.first), snaps, panel, err)
	}, nil
}

// printBackups prints what Snapshots has returned for a site, or for all if it is nil. err is why
// some places gave no answer. It is returned, and nothing is said about those.
func printBackups(stdout io.Writer, site *ident.Domain, snaps []operations.SiteSnapshot, panel []operations.PanelSaved, err error) error {
	switch {
	case len(snaps) > 0:
	case len(panel) > 0: // a server has backups before it has a site
		for _, saved := range panel {
			last := "was not saved there yet"
			if !saved.Last.IsZero() {
				last = "was saved last at " + saved.Last.Format(backupTime)
			}
			fmt.Fprintf(stdout, "%s: there is no backup of a site. The panel itself %s.\n", saved.Place, last)
		}
		return err
	case err != nil:
		return err
	case site != nil:
		fmt.Fprintf(stdout, "There is no backup of %s.\n", site)
		return nil
	default:
		fmt.Fprintln(stdout, "There is no backup.")
		return nil
	}
	slices.SortStableFunc(snaps, func(a, b operations.SiteSnapshot) int { return a.Time.Compare(b.Time) })
	table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tTIME\tPLACE\tSIZE\tSITE\tREMARK")
	for _, snap := range snaps {
		remark := map[string]string{api.BackupBeforeDeletion: "before its deletion", api.BackupBeforeRestore: "before a restore"}[snap.Reason]
		if snap.Lacking {
			remark = strings.TrimPrefix(remark+", lacks a database", ", ")
		}
		if snap.Name != "" {
			remark = strings.TrimPrefix(remark+", called "+snap.Name, ", ")
		}
		fmt.Fprintf(table, "%.8s\t%s\t%s\t%s\t%s\t%s\n", snap.ID, snap.Time.Format(backupTime), snap.Place, megabytes(snap.Size), snap.Site, remark)
	}
	return errors.Join(table.Flush(), err)
}

// backupTime is how the commands write the time of a backup.
const backupTime = "2006-01-02 15:04 UTC"

func megabytes(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/(1<<20)) }

func backupRestore(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	site, place := siteFlag(flags), placeFlag(flags)
	var o operations.RestoreOptions
	flags.StringVar(&o.Snapshot, "snapshot", "", "")
	flags.BoolVar(&o.Files, "files", false, "")
	flags.BoolVar(&o.Databases, "db", false, "")
	flags.BoolVar(&o.WithoutBackup, "no-safety-backup", false, "")
	flags.BoolVar(&o.NoWait, "no-wait", false, "") // internal: the agent has waited for the site
	// Internal: the panel has asked for a site that is not on the server, and not to replace one.
	flags.BoolVar(&o.OnlyMissing, "only-missing", false, "")
	all := flags.Bool("all", false, "")
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	if *all {
		if site.given() || o != (operations.RestoreOptions{}) {
			return nil, errors.New("--all goes only with --from")
		}
		return func(ctx context.Context) error {
			a := operations.New(sysrun.Exec{})
			restored, err := a.RestoreAll(ctx, *place, printTo(stdout))
			for _, site := range restored {
				setup.Audit(context.WithoutCancel(ctx), sysrun.Exec{}, stdout, "backup.restore", a.Called(site))
			}
			return endRestore(stdout, err, a.WaitForPackages)
		}, nil
	}
	if !site.given() {
		return nil, errors.New("say which site with --site, or use --all")
	}
	if o.Snapshot == "latest" {
		o.Snapshot = ""
	}
	if strings.Trim(o.Snapshot, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("%q is not the ID of a backup; simple-panel backup list shows them", o.Snapshot)
	}
	o.Place = *place
	return func(ctx context.Context) error {
		a := operations.New(sysrun.Exec{})
		domain, err := site.find(a)
		if err != nil {
			return err
		}
		o.Site = *domain
		err = a.Restore(ctx, o, printTo(stdout))
		if err == nil && !o.NoWait { // the panel has asked for that one, and has its own entry
			setup.Audit(ctx, sysrun.Exec{}, stdout, "backup.restore", a.Called(o.Site))
		}
		return endRestore(stdout, err, a.WaitForPackages)
	}, nil
}

// backupNetwork writes what a site reaches according to a backup, as JSON.
func backupNetwork(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	site, place := siteFlag(flags), placeFlag(flags)
	var req api.SiteRestore
	flags.StringVar(&req.Snapshot, "snapshot", "", "")
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	if site.first == nil {
		return nil, errors.New("this command is for the agent only")
	}
	req.Site, req.Place = *site.first, *place
	if err := req.Check(); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		network, err := operations.New(sysrun.Exec{}).NetworkInBackup(ctx, req)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(network)
	}, nil
}

// endRestore returns err once no package is worked on any more: a restore can install PHP, and give up
// before that has ended. A script can hang for ever, so the reason of a failure comes first.
func endRestore(stdout io.Writer, err error, wait func(rpc.Progress)) error {
	said, p := err == nil, printTo(stdout)
	wait(func(line string) {
		if !said {
			said = true
			fmt.Fprintln(stdout, "The restore has failed:", status.Plain(reason(err).Error()))
		}
		p(line)
	})
	return err
}

// remoteFlags are what "backup setup" was told.
type remoteFlags struct {
	s3                                         operations.S3Config
	sftp                                       *operations.SFTPConfig
	port                                       int
	credentialsFile, fingerprint, recoveryFile string
	appendOnly                                 *bool // nil if nobody has said anything
	nonInteractive, unlock                     bool
}

func parseSFTP(s string) (operations.SFTPConfig, error) {
	var c operations.SFTPConfig
	user, rest, ok := strings.Cut(s, "@")
	host, path, ok2 := strings.Cut(rest, ":")
	if strings.HasPrefix(rest, "[") { // an IPv6 address
		host, path, ok2 = strings.Cut(rest[1:], "]:")
	}
	if !ok || !ok2 || user == "" || host == "" || path == "" {
		return c, errors.New("must have the form USER@HOST:DIRECTORY, for example backup@storage.example.com:simple-panel")
	}
	return operations.SFTPConfig{User: user, Host: host, Path: path, Port: 22}, nil
}

func backupSetup(args []string, stdout io.Writer, flags *flag.FlagSet) (func(context.Context) error, error) {
	var f remoteFlags
	flags.StringVar(&f.s3.Endpoint, "s3-endpoint", "", "")
	flags.StringVar(&f.s3.Bucket, "s3-bucket", "", "")
	flags.StringVar(&f.s3.Prefix, "s3-prefix", "", "")
	flags.StringVar(&f.s3.Region, "s3-region", "", "")
	flags.StringVar(&f.credentialsFile, "s3-credentials-file", "", "")
	flags.Func("sftp", "", given(&f.sftp, parseSFTP))
	flags.IntVar(&f.port, "sftp-port", 22, "")
	flags.StringVar(&f.fingerprint, "sftp-fingerprint", "", "")
	flags.StringVar(&f.recoveryFile, "recovery-key-file", "", "")
	flags.BoolFunc("append-only", "", given(&f.appendOnly, strconv.ParseBool))
	flags.BoolVar(&f.nonInteractive, "non-interactive", false, "")
	flags.BoolVar(&f.unlock, "unlock", false, "")
	if err := parseFlags(flags, args); err != nil {
		return nil, err
	}
	s3 := f.s3 != (operations.S3Config{}) || f.credentialsFile != ""
	switch {
	case s3 && f.sftp != nil:
		return nil, errors.New("there is one remote repository, so give the flags of S3 or of SFTP")
	case f.nonInteractive && !s3 && f.sftp == nil:
		return nil, errors.New("--non-interactive needs the flags of S3 or of SFTP")
	case f.nonInteractive && s3 && (f.s3.Endpoint == "" || f.s3.Bucket == "" || f.credentialsFile == ""):
		return nil, errors.New("--non-interactive needs --s3-endpoint, --s3-bucket and --s3-credentials-file")
	case f.nonInteractive && f.sftp != nil && f.fingerprint == "":
		return nil, errors.New("--non-interactive needs --sftp-fingerprint")
	}
	if f.sftp != nil {
		f.sftp.Port = f.port
	}
	return alone(func(ctx context.Context) error {
		a := operations.New(sysrun.Exec{})
		return f.setUp(ctx, a, stdout)
	}), nil
}

// asker asks questions on the terminal of the user. It opens it when it is needed.
type asker struct {
	ctx       context.Context
	forbidden bool // --non-interactive
	tty       *os.File
	in        *bufio.Reader
	hide      func(*os.File) (restore func(), err error) // hideInput if nil
}

func (q *asker) open() error {
	if q.tty != nil {
		return nil
	}
	if q.forbidden {
		return errors.New("something is missing that --non-interactive does not let me ask for")
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("there is no terminal to ask questions on; give all flags and --non-interactive: %w", err)
	}
	q.tty, q.in = tty, bufio.NewReader(tty)
	return nil
}

func (q *asker) close() {
	if q.tty != nil {
		q.tty.Close()
	}
}

// answer asks until check accepts the answer, or until the end of ctx.
func (q *asker) answer(question string, check func(string) error) (string, error) {
	if err := q.open(); err != nil {
		return "", err
	}
	return untilStopped(q.ctx, func() (string, error) {
		return ask(q.in, q.tty, question, func(s string) (string, error) {
			s = strings.TrimSpace(s)
			return s, check(s)
		})
	})
}

// secret is answer for something that must not stay on the screen.
func (q *asker) secret(question string, check func(string) error) (string, error) {
	if err := q.open(); err != nil {
		return "", err
	}
	hide := q.hide
	if hide == nil {
		hide = hideInput
	}
	restore, err := hide(q.tty)
	if err != nil {
		return "", err
	}
	defer restore()
	defer context.AfterFunc(q.ctx, restore)() // Ctrl-C must not leave it hidden
	return q.answer(question+" It is not shown while you type.", check)
}

func notEmpty(s string) error {
	if s == "" {
		return errors.New("this is needed")
	}
	return nil
}

func anything(string) error { return nil }

func (f *remoteFlags) setUp(ctx context.Context, a *operations.Agent, out io.Writer) error {
	q := &asker{ctx: ctx, forbidden: f.nonInteractive}
	defer q.close()
	// A script means what it says. Somebody at a terminal is asked before anything new is made.
	o := operations.RemoteOptions{KeepAppendOnly: f.appendOnly == nil, Create: f.nonInteractive, Unlock: f.unlock}
	if f.appendOnly != nil {
		o.Config.AppendOnly = *f.appendOnly
	}
	var kind string
	switch {
	case f.sftp != nil:
		kind = "2"
	case f.s3 != (operations.S3Config{}) || f.credentialsFile != "":
		kind = "1"
	default:
		var err error
		kind, err = q.answer("Where are the remote backups to go?\n  1  S3, of any provider\n  2  SFTP, on another server", func(s string) error {
			if s != "1" && s != "2" {
				return errors.New("enter 1 or 2")
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	var err error
	if kind == "1" {
		err = f.askS3(q, &o)
	} else {
		err = f.askSFTP(ctx, q, a, &o, out)
	}
	if err != nil {
		return err
	}
	if f.recoveryFile != "" {
		if o.RecoveryKey, err = firstLine(f.recoveryFile); err != nil {
			return err
		}
	}
	result, err := f.connect(q, &o, func() (operations.RemoteResult, error) { return a.SetUpRemote(ctx, o, printTo(out)) })
	if err != nil {
		return err
	}
	f.report(out, result)
	setup.Audit(ctx, sysrun.Exec{}, out, "backup.setup", o.Config.Address())
	return nil
}

// connect calls try until it succeeds, and asks for what it needs in between.
func (f *remoteFlags) connect(q *asker, o *operations.RemoteOptions, try func() (operations.RemoteResult, error)) (operations.RemoteResult, error) {
	keyQuestion := "There are backups at this place already. Enter their recovery key, which the setup of the server that made them has shown."
	for {
		result, err := try()
		locked, isLocked := errors.AsType[*operations.LockedError](err)
		switch {
		case errors.Is(err, operations.ErrOtherRecoveryKey) && (f.nonInteractive || f.recoveryFile != ""):
			return result, fmt.Errorf("%w. Give it with --recovery-key-file", err)
		case errors.Is(err, operations.ErrOtherRecoveryKey):
			if o.RecoveryKey, err = q.secret(keyQuestion, notEmpty); err != nil {
				return result, err
			}
			o.RecoveryKey = operations.NormalizeRecoveryKey(o.RecoveryKey)
			keyQuestion = "This key does not open them. Enter their recovery key again, or press Ctrl-C to stop."
		case errors.Is(err, operations.ErrNothingThere):
			question := fmt.Sprintf("There are no backups at %s. If you expected some, this is not the place where they are: press Ctrl-C and run this command again with the right one.\nIs a new repository to be created there? Enter yes.", o.Config.Address())
			if _, err := q.answer(question, yes); err != nil {
				return result, err
			}
			o.Create = true
		case isLocked && f.nonInteractive:
			return result, fmt.Errorf("%s. If that server is gone or does not use this place any more, run this again with --unlock", locked.Facts())
		case isLocked:
			question := fmt.Sprintf("%s.\nIf that is a server that you have lost, or that does not use this place any more, the lock can go. If it may still be at work there, press Ctrl-C and turn its backups off first: two servers must never share a place, and backups could be damaged.\nIs the lock to be removed? Enter yes.", locked.Facts())
			if _, err := q.answer(question, yes); err != nil {
				return result, err
			}
			o.Unlock = true
		default:
			return result, err
		}
	}
}

func yes(s string) error {
	if s != "yes" {
		return errors.New("enter yes, or press Ctrl-C to stop")
	}
	return nil
}

func (f *remoteFlags) report(out io.Writer, result operations.RemoteResult) {
	if result.AppendOnly {
		fmt.Fprintln(out, "\nThis server deletes nothing there. To let it remove expired backups, use --append-only=false.")
	}
	if result.Created {
		fmt.Fprintln(out, "\nThe remote repository is new and empty. If you expected backups there, the place is wrong: run this again with the right one.")
		fmt.Fprintln(out, "It has the same recovery key as the backups on this server, which the setup has shown.")
		fmt.Fprintln(out, "The next backup goes there too. To make one now, run: sudo simple-panel backup run")
		return
	}
	fmt.Fprintln(out, "\nThe remote repository can be used. It keeps the recovery key that it had.")
	if result.Elsewhere != "" {
		fmt.Fprintln(out, result.Elsewhere+".")
	}
	if len(result.Sites) == 0 {
		fmt.Fprintln(out, "There is no backup of a site in it yet.")
		return
	}
	fmt.Fprintln(out, "It has backups of these sites:")
	for _, site := range result.Sites {
		note := ""
		if site.Deleted {
			note = " (made before the site was deleted)"
		}
		fmt.Fprintf(out, "  %s, the last one from %s%s\n", site.Domain, site.Last.Format("2 Jan 2006, 15:04 UTC"), note)
	}
	fmt.Fprintln(out, "To restore one, run: sudo simple-panel backup restore --first-name DOMAIN")
	fmt.Fprintln(out, "To restore all that are not on this server, run: sudo simple-panel backup restore --all")
}

func firstLine(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
	if line = strings.TrimSpace(line); line == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return operations.NormalizeRecoveryKey(line), nil
}

func (f *remoteFlags) askS3(q *asker, o *operations.RemoteOptions) error {
	c := f.s3
	o.Config.S3 = &c
	if f.credentialsFile != "" {
		data, err := os.ReadFile(f.credentialsFile)
		if err != nil {
			return err
		}
		lines := strings.Fields(string(data))
		if len(lines) != 2 {
			return fmt.Errorf("%s must have the access key on its first line and the secret key on the second", f.credentialsFile)
		}
		c.AccessKey, c.SecretKey = lines[0], lines[1]
	}
	for _, question := range []struct {
		value    *string
		text     string
		secret   bool
		optional bool
	}{
		{&c.Endpoint, "Endpoint of S3, for example https://s3.eu-central-1.amazonaws.com or https://ACCOUNT.r2.cloudflarestorage.com", false, false},
		{&c.Bucket, "Name of the bucket, which must exist", false, false},
		{&c.Prefix, "Directory in the bucket. Every server needs one of its own. Leave it empty if the bucket is only for this server.", false, true},
		{&c.Region, "Region, if your provider asks for one. Usually it can stay empty.", false, true},
		{&c.AccessKey, "Access key.", true, false},
		{&c.SecretKey, "Secret key.", true, false},
	} {
		if *question.value != "" || question.optional && (f.nonInteractive || f.s3.Bucket != "") {
			continue
		}
		get, check := q.answer, notEmpty
		if question.secret {
			get = q.secret
		}
		if question.optional {
			check = anything
		}
		answer, err := get(question.text, check)
		if err != nil {
			return err
		}
		*question.value = answer
	}
	return o.Config.Check()
}

func (f *remoteFlags) askSFTP(ctx context.Context, q *asker, a *operations.Agent, o *operations.RemoteOptions, out io.Writer) error {
	c := f.sftp
	if c == nil {
		text, err := q.answer("Where, as USER@HOST:DIRECTORY? For example backup@storage.example.com:simple-panel. A directory without / at its start is in the home directory of the user.",
			func(s string) error { _, err := parseSFTP(s); return err })
		if err != nil {
			return err
		}
		parsed, _ := parseSFTP(text)
		port, err := q.answer("Port of its SSH server. Leave it empty for 22.", func(s string) error {
			if n, err := strconv.Atoi(s); s != "" && (err != nil || n < 1 || n > 65535) {
				return errors.New("this is not a port")
			}
			return nil
		})
		if err != nil {
			return err
		}
		if port != "" {
			parsed.Port, _ = strconv.Atoi(port)
		}
		c = &parsed
	}
	o.Config.SFTP = c
	if err := o.Config.Check(); err != nil {
		return err
	}
	line, fingerprint, err := a.SFTPHostKey(ctx, *c)
	if err != nil {
		return err
	}
	o.HostKey = line
	switch {
	case f.fingerprint == fingerprint:
	case f.fingerprint != "":
		return fmt.Errorf("%s has the fingerprint %s and not %s. Find out why before you go on: somebody may pose as that server", c.Host, fingerprint, f.fingerprint)
	default:
		if _, err := q.answer(fmt.Sprintf("%s has the host key %s.\nCompare it with what your provider says, or with \"ssh-keygen -l -f /etc/ssh/ssh_host_ed25519_key.pub\" on that server. Is it the same? Enter yes.", c.Host, fingerprint), yes); err != nil {
			return err
		}
	}
	public, err := a.EnsureSFTPKey(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nThis server logs in with the following key. It has to be in ~/.ssh/authorized_keys of %s on %s:\n\n%s\n\n", c.User, c.Host, public)
	if f.nonInteractive {
		return nil
	}
	_, err = q.answer("Press Enter once it is there.", anything)
	return err
}

// panelCopy writes a copy of the database of the web process to stdout. The backup
// runs it as the user of that process.
func panelCopy(ctx context.Context, uid int, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: simple-panel panel-copy PATH")
		return 2
	}
	if uid == 0 {
		fmt.Fprintln(stderr, "panel-copy: refusing to run as root")
		return 1
	}
	if err := store.Copy(ctx, args[0], stdout); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
