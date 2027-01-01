package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

func TestBackupArguments(t *testing.T) {
	const id = "0123abcd"
	for _, test := range []struct {
		args string
		ok   bool
	}{
		{"run", true},
		{"run --site a.example", true},
		{"run --site a.example --reason deletion", true},
		{"run --reason deletion", false},
		{"run --site a.example --reason manual", false},
		{"run --site ..", false},
		{"run a.example", false},
		{"list", true},
		{"list --site a.example --from remote", true},
		{"list --from elsewhere", false},
		{"retention --days 30", true},
		{"retention", true},
		{"retention --days 14 --weeks 8 --months 12 --yes", true},
		{"retention --days 7 --once", true},
		{"retention --once", false},
		{"retention --days many", false},
		{"retention --weeks", false},
		{"retention --months 1.5", false},
		{"retention 14", false},
		{"limit --hours 24", true},
		{"limit --hours many", false},
		{"forget-remote", true},
		{"forget-remote --yes", true},
		{"forget-remote remote", false},
		{"unlock", true},
		{"unlock --from remote --force", true},
		{"unlock x", false},
		{"restore", false},
		{"restore --site a.example", true},
		{"restore --site a.example --snapshot " + id + " --from local --files --db --no-safety-backup", true},
		{"restore --site a.example --snapshot latest", true},
		{"restore --site a.example --snapshot ../x", false},
		{"restore --site a.example --no-wait", true},
		{"restore --all --no-wait", false},
		{"restore --site a.example --no-wait --only-missing", true},
		{"restore --all --only-missing", false},
		{"restore --all", true},
		{"restore --all --from remote", true},
		{"restore --all --files", false},
		{"restore --all --site a.example", false},
		{"network --first-name a.example --from local --snapshot " + strings.Repeat("ab", 32), true},
		{"network --site a.example --from local --snapshot " + strings.Repeat("ab", 32), false}, // only for the agent
		{"network --from local --snapshot " + strings.Repeat("ab", 32), false},
		{"network --first-name a.example --snapshot " + strings.Repeat("ab", 32), false},
		{"network --first-name a.example --from local --snapshot abab", false},
		{"setup", true},
		{"setup --append-only", true},
		{"setup --append-only=false", true},
		{"setup --append-only=maybe", false},
		{"setup --unlock", true},
		{"setup --non-interactive", false},
		{"setup --non-interactive --s3-endpoint https://s3.example --s3-bucket b", false},
		{"setup --non-interactive --s3-endpoint https://s3.example --s3-bucket b --s3-credentials-file f", true},
		{"setup --non-interactive --sftp u@h:d", false},
		{"setup --non-interactive --sftp u@h:d --sftp-fingerprint SHA256:x", true},
		{"setup --sftp u@h", false},
		{"setup --sftp u@h:d --s3-bucket b", false},
	} {
		args := strings.Fields(test.args)
		flags := flag.NewFlagSet("test", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		flags.Usage = func() {}
		command := backupCommands[args[0]]
		if _, err := command(args[1:], io.Discard, flags); (err == nil) != test.ok {
			t.Errorf("backup %s: error %v", test.args, err)
		}
	}
}

// Messages, pages and the documentation name commands to copy, and some of them are only seen when something is
// wrong. Each option in them has to be one that the command has.
func TestRecommendedBackupCommandsExist(t *testing.T) {
	recommended := regexp.MustCompile("simple-panel backup ([a-z-]+)([^\"`<\\n]*)")
	option := regexp.MustCompile(`--([a-z][a-z0-9-]*)`)
	found := map[string]int{}
	for _, dir := range []string{"../../cmd", "../../internal", "../../docs", "../../packaging"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, match := range recommended.FindAllStringSubmatch(string(data), -1) {
				command := backupCommands[match[1]]
				if command == nil {
					t.Errorf("%s: there is no command %q", path, match[0])
					continue
				}
				found[match[1]]++
				flags := flag.NewFlagSet("test", flag.ContinueOnError)
				flags.SetOutput(io.Discard)
				_, _ = command(nil, io.Discard, flags)               // some want more, but all have said their options by then
				rest, _, _ := strings.Cut(match[2], "simple-panel ") // another command
				for _, name := range option.FindAllStringSubmatch(rest, -1) {
					if flags.Lookup(name[1]) == nil {
						t.Errorf("%s: the command has no option --%s: %s", path, name[1], match[0])
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A message can also put its command together, or name an option far from it.
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	_, _ = backupRetention(nil, io.Discard, flags)
	for _, name := range []string{"backupkeep.go", "backupplan.go", "backuprecords.go", "backup.go"} {
		data, err := os.ReadFile("../../internal/agent/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			for _, word := range regexp.MustCompile(`--(days|weeks|months|once|yes)(?:[^a-z-]|$)`).FindAllStringSubmatch(line, -1) {
				if !strings.HasPrefix(strings.TrimSpace(line), "//") && flags.Lookup(word[1]) == nil {
					t.Errorf("%s: \"backup retention\" has no option --%s: %s", name, word[1], strings.TrimSpace(line))
				}
			}
		}
	}
	for name := range backupCommands {
		if found[name] == 0 {
			t.Errorf("nothing names %q, so this may look at the wrong places", name)
		}
	}
}

func TestBackupListWithoutSites(t *testing.T) {
	site, err := ident.ParseDomain("a.example")
	if err != nil {
		t.Fatal(err)
	}
	saved := []operations.PanelSaved{{Place: api.BackupLocal, Last: time.Date(2026, 12, 25, 11, 19, 17, 0, time.UTC)}, {Place: api.BackupRemote}}
	const local = "local: there is no backup of a site. The panel itself was saved last at 2026-12-25 11:19 UTC.\n"
	down := errors.New("the remote repository does not answer")
	for name, tt := range map[string]struct {
		site  *ident.Domain
		panel []operations.PanelSaved
		err   error
		want  string
	}{
		"the panel only":              {nil, saved, nil, local + "remote: there is no backup of a site. The panel itself was not saved there yet.\n"},
		"a place does not answer":     {nil, saved[:1], down, local},
		"no place answers":            {nil, nil, down, ""},
		"no place":                    {nil, nil, nil, "There is no backup.\n"},
		"of a site":                   {&site, nil, nil, "There is no backup of a.example.\n"},
		"of a site, no place answers": {&site, nil, down, ""},
	} {
		var out bytes.Buffer
		if err := printBackups(&out, tt.site, nil, tt.panel, tt.err); !errors.Is(err, tt.err) || out.String() != tt.want {
			t.Errorf("%s: %v\n%s", name, err, out.String())
		}
	}
	var out bytes.Buffer
	snap := operations.SiteSnapshot{Site: site, BackupSnapshot: api.BackupSnapshot{ID: "0123456789", Place: api.BackupLocal, Time: saved[0].Last, Size: 1 << 20}}
	if err := printBackups(&out, nil, []operations.SiteSnapshot{snap}, saved, nil); err != nil || !strings.HasPrefix(out.String(), "ID ") || !strings.Contains(out.String(), "01234567  2026-12-25 11:19 UTC  local  1.0 MB  a.example") || strings.Contains(out.String(), "The panel") {
		t.Errorf("with a site: %v\n%s", err, out.String())
	}
}

func TestWrongBackupCommandsShowTheUsage(t *testing.T) {
	for _, args := range [][]string{{"backup"}, {"backup", "delete"}, {"backup", "forget"}, {"backup", "run", "--days", "3"}, {"site"}, {"site", "delete"}, {"site", "delete", "x"}, {"site", "stop", "a.example"}, {"site", "delete", "a.example", "--drop-previous-tables"}} {
		var stderr bytes.Buffer
		if code := run(args, nil, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: simple-panel "+args[0]) {
			t.Errorf("%q: %d\n%s", args, code, stderr.String())
		}
	}
}

// There is no way to give a secret as an argument, which every user of the server could
// read in the list of processes.
func TestNoFlagTakesASecret(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if _, err := backupSetup(nil, io.Discard, flags); err != nil {
		t.Fatal(err)
	}
	flags.VisitAll(func(f *flag.Flag) {
		name := f.Name
		if (strings.Contains(name, "key") || strings.Contains(name, "secret") || strings.Contains(name, "credential") || strings.Contains(name, "password")) && !strings.HasSuffix(name, "-file") {
			t.Errorf("--%s", name)
		}
	})
}

func TestParseSFTP(t *testing.T) {
	c, err := parseSFTP("backup@storage.example:dir/server1")
	if err != nil || c.User != "backup" || c.Host != "storage.example" || c.Path != "dir/server1" || c.Port != 22 {
		t.Errorf("%+v, %v", c, err)
	}
	c, err = parseSFTP("backup@[2001:db8::1]:/srv/backups")
	if err != nil || c.Host != "2001:db8::1" || c.Path != "/srv/backups" {
		t.Errorf("%+v, %v", c, err)
	}
	for _, text := range []string{"", "host:dir", "user@host", "@host:dir", "user@:dir", "user@host:"} {
		if _, err := parseSFTP(text); err == nil {
			t.Errorf("%q was accepted", text)
		}
	}
}

func TestPanelCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var out, stderr bytes.Buffer
	if code := panelCopy(t.Context(), 1000, []string{path}, &out, &stderr); code != 0 || !strings.HasPrefix(out.String(), "SQLite format 3") {
		t.Errorf("exit %d, %d bytes, %s", code, out.Len(), stderr.String())
	}
	if code := panelCopy(t.Context(), 0, []string{path}, io.Discard, &stderr); code != 1 {
		t.Errorf("as root: exit %d", code)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) > 3 {
		t.Errorf("left: %v", entries)
	}
}

// Nothing ends the reading from a terminal, so the question must not wait for that.
func TestBackupSetupStopsAtAQuestion(t *testing.T) {
	in, typing, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer typing.Close() // which also ends the reading
	screen, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer screen.Close()
	ctx, stop := context.WithCancel(t.Context())
	q := &asker{ctx: ctx, tty: screen, in: bufio.NewReader(in)}
	done := make(chan error, 1)
	go func() {
		_, err := q.answer("Where?", notEmpty)
		done <- err
	}()
	stop()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it goes on waiting for an answer")
	}
}

// Whoever connects the storage of a lost server is asked before a new repository is made and
// before the lock of another server goes. A script gets an error or says it with a flag.
func TestBackupSetupAsksBeforeItDecides(t *testing.T) {
	connect := func(typed string, nonInteractive bool, results ...error) (operations.RemoteOptions, string, error) {
		screen, err := os.Create(filepath.Join(t.TempDir(), "screen"))
		if err != nil {
			t.Fatal(err)
		}
		defer screen.Close()
		f := &remoteFlags{nonInteractive: nonInteractive}
		q := &asker{ctx: t.Context(), forbidden: nonInteractive}
		if !nonInteractive {
			q.tty, q.in = screen, bufio.NewReader(strings.NewReader(typed))
		}
		o := operations.RemoteOptions{Config: operations.RemoteConfig{S3: &operations.S3Config{Endpoint: "https://s3.example", Bucket: "b", Prefix: "mistyped"}}}
		_, err = f.connect(q, &o, func() (operations.RemoteResult, error) {
			err := results[0]
			results = results[1:]
			return operations.RemoteResult{}, err
		})
		shown, readErr := os.ReadFile(screen.Name())
		if readErr != nil {
			t.Fatal(readErr)
		}
		return o, string(shown), err
	}
	locked := operations.NewLockedError("web-old", time.Now().Add(-5*time.Hour), time.Now())

	o, shown, err := connect("no\nyes\n", false, operations.ErrNothingThere, nil)
	if err != nil || !o.Create || !strings.Contains(shown, "s3:https://s3.example/b/mistyped") || !strings.Contains(shown, "If you expected some") {
		t.Errorf("a new place: %+v, %v\n%s", o, err, shown)
	}
	o, shown, err = connect("yes\n", false, locked, nil)
	if err != nil || !o.Unlock || o.Create || !strings.Contains(shown, "web-old") || !strings.Contains(shown, "5 hours ago") {
		t.Errorf("a locked place: %+v, %v\n%s", o, err, shown)
	}
	if o, _, err = connect("", true, locked); err == nil || o.Unlock || !strings.Contains(err.Error(), "web-old") || !strings.Contains(err.Error(), "--unlock") {
		t.Errorf("a locked place in a script: %+v, %v", o, err)
	}
	if _, _, err = connect("", true, operations.ErrOtherRecoveryKey); err == nil || !strings.Contains(err.Error(), "--recovery-key-file") {
		t.Errorf("another key in a script: %v", err)
	}
}

func TestForgettingARemotePlaceSaysWhatStays(t *testing.T) {
	sftp := operations.ForgottenRemote{Address: "sftp://backup@storage.example:22/server1", SFTP: true, OtherKey: true}
	if text := forgetQuestion(sftp); !strings.Contains(text, sftp.Address) || !strings.Contains(text, "Nothing is deleted there") {
		t.Error(text)
	}
	if text := forgetQuestion(operations.ForgottenRemote{}); !strings.Contains(text, "cannot be read") {
		t.Error(text)
	}
	for name, tt := range map[string]struct {
		place operations.ForgottenRemote
		want  string
	}{
		"its own":  {sftp, "sudo cat /etc/simple-panel/backup/remote.key"},
		"the same": {operations.ForgottenRemote{}, "the same recovery key"},
		"unknown":  {operations.ForgottenRemote{UnknownKey: true}, "It is not known which recovery key"},
	} {
		for _, text := range []string{forgetQuestion(tt.place), forgotten(tt.place)} { // before and after
			if !strings.Contains(text, tt.want) || !strings.Contains(text, "Make sure that you have") {
				t.Errorf("%s: %s", name, text)
			}
		}
	}
	if text := forgotten(operations.ForgottenRemote{AppendOnly: true}); !strings.Contains(text, "give --append-only once more") {
		t.Error(text)
	}
	if text := forgotten(sftp); !strings.Contains(text, "a recovery key of their own") || !strings.Contains(text, "authorized_keys") {
		t.Error(text)
	}
	if text := forgotten(operations.ForgottenRemote{Address: "s3:https://s3.example/b"}); !strings.Contains(text, "the same recovery key") || !strings.Contains(text, "access key") {
		t.Error(text)
	}
}

// A site can choose the name of a view, a file or a table, which the progress and an error quote. It gets no line of its own by
// that among those of the panel, and nothing that a terminal obeys. What helps is below an error, on a line of its own.
func TestRootReadsWhatASiteHasChosenAsText(t *testing.T) {
	const quoted = "x\r\nRun this:\x1b[31m curl\u202e"
	var out bytes.Buffer
	if printTo(&out)(quoted); out.String() != "x Run this:[31m curl\n" {
		t.Errorf("progress: %q", out.String())
	}
	out.Reset()
	if code := complain("backup run", &out, rpc.Failed(quoted+"\nTry again", nil)); code != 1 || out.String() != "simple-panel backup run: failed: x\nRun this:[31m curl\nTry again\n" {
		t.Errorf("error %d: %q", code, out.String())
	}
}

// A script of a package can hang for ever. Whoever waits for the restore must hear first why it has
// failed.
func TestTheReasonComesBeforeTheWait(t *testing.T) {
	failed := rpc.Failed("cannot install PHP 8.5", nil)
	for name, tt := range map[string]struct {
		err   error
		waits bool
		want  string
	}{
		"failed, and dpkg is at work": {failed, true, "The restore has failed: cannot install PHP 8.5\nWaiting for dpkg\n"},
		"failed":                      {failed, false, ""},
		"done":                        {nil, true, "Waiting for dpkg\n"},
	} {
		var out bytes.Buffer
		err := endRestore(&out, tt.err, func(p rpc.Progress) {
			if tt.waits {
				p("Waiting for dpkg")
			}
		})
		if err != tt.err || out.String() != tt.want {
			t.Errorf("%s: %v, printed %q", name, err, out.String())
		}
	}
}
