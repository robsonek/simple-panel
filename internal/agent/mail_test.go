package agent

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// The program that mail() starts, with the mail server that the server has.
func TestSendmailOfASite(t *testing.T) {
	const sends, fails = "#!/bin/sh\necho \"sent $*: $(cat)\"\n", "#!/bin/sh\ncat >/dev/null\nexit 75\n"
	for name, tt := range map[string]struct {
		program string // "" is none
		postfix bool
		linked  bool // to that of the package sendmail
		refused string
	}{
		"no mail server": {"", false, false, "this server has no program for that"},
		"one that works": {sends, false, false, ""},
		// PHP 8.5 takes 75 for sent. msmtp ends with it if it reaches nobody, and has no queue.
		"one that wants to try it again": {fails, false, false, "DIR/sendmail ended with the status 75"},
		"Postfix":                        {sends, true, false, "a site cannot hand a mail to the mail server on this server"},
		"sendmail":                       {sends, false, true, "a site cannot hand a mail to the mail server on this server"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			tt.refused = strings.ReplaceAll(tt.refused, "DIR", dir)
			script := string(sendmailScript)
			for _, replaced := range [][2]string{{"/usr/sbin/sendmail", dir + "/sendmail"}, {"/usr/sbin/postdrop", dir + "/postdrop"}, {"/usr/libexec/sendmail/sendmail", dir + "/libexec"},
				{"/usr/bin/date", "date"}, {"/usr/bin/readlink", "readlink"}, {"/usr/bin/timeout --kill-after=10 300 ", ""}, {"/usr/bin/timeout 10 /usr/bin/cat", "cat"}} {
				if !strings.Contains(script, replaced[0]) {
					t.Fatalf("the program has no %s", replaced[0])
				}
				script = strings.ReplaceAll(script, replaced[0], replaced[1])
			}
			write := func(name, data string, mode os.FileMode) string {
				path := filepath.Join(dir, name)
				if err := sysruntest.WriteProgram(path, []byte(data), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				return path
			}
			if tt.linked {
				write("libexec", tt.program, 0o755)
				if err := os.Symlink(dir+"/libexec", dir+"/sendmail"); err != nil {
					t.Fatal(err)
				}
			} else if tt.program != "" {
				write("sendmail", tt.program, 0o755)
			}
			if tt.postfix {
				write("postdrop", "", 0o755)
			}
			own, log := write("own", script, 0o755), write("php.log", "", 0o600)
			run := func(args ...string) (stdout string, said string, code int) {
				res, err := sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: own, Args: args, Stdin: strings.NewReader("To: a\n\nb")})
				if exit, ok := errors.AsType[*sysrun.ExitError](err); ok {
					code = exit.Code
				} else if err != nil {
					t.Fatal(err)
				}
				return res.Stdout, res.Stderr, code
			}
			logged := func() string {
				data, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			stdout, said, code := run("--log", log, "-t", "-i", "-fme@example.com")
			if tt.refused == "" {
				if stdout != "sent -t -i -fme@example.com: To: a\n\nb\n" || said != "" || code != 0 || logged() != "" {
					t.Errorf("%q %q %d, log %q", stdout, said, code, logged())
				}
				return
			}
			line := regexp.MustCompile(`^\[\d\d-[A-Z][a-z]{2}-\d{4} \d\d:\d\d:\d\d UTC\] mail\(\) has sent nothing: ` + regexp.QuoteMeta(tt.refused) + `.*SMTP.*\n$`)
			if stdout != "" || !line.MatchString(said) || code != 1 || logged() != said {
				t.Errorf("%q %q %d, log %q", stdout, said, code, logged())
			}
			if _, said, code := run("-t"); code != 1 || !line.MatchString(said) || strings.Count(logged(), "\n") != 1 {
				t.Errorf("without a log: %q %d", said, code)
			}
			if runtime.GOOS != "linux" {
				return
			}
			// As for PHP-FPM.
			script = "#!/bin/sh\nexec 2>>'" + log + "'\n" + strings.TrimPrefix(script, "#!/bin/sh\n")
			own = write("own", script, 0o755)
			if _, said, code := run("--log", log, "-t"); said != "" || code != 1 || strings.Count(logged(), "\n") != 2 {
				t.Errorf("with the log as stderr: %d, %q, %q", code, said, logged())
			}
		})
	}
}

// A site has the program in place of the default of PHP, and a setting of the owner counts more.
func TestWhoSetsSendmailPath(t *testing.T) {
	const ours = "/sendmail --log /var/log/simple-panel/sites/a.test/php.log -t -i"
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	for name, tt := range map[string]struct {
		path, content string
		fpm, cli      bool // ours counts
	}{
		"nobody":                               {"/etc/php/8.3/fpm/php.ini", ";sendmail_path =\n; sendmail_path = x\nxsendmail_path = 1\n", true, true},
		"php.ini of PHP-FPM":                   {"/etc/php/8.3/fpm/php.ini", "[mail function]\n sendmail_path = /usr/bin/msmtp -t\n", false, true},
		"a file for PHP-FPM":                   {"/etc/php/8.3/fpm/conf.d/99-mail.ini", "sendmail_path=\"/usr/bin/msmtp -t\"", false, true},
		"php.ini for the CLI":                  {"/etc/php/8.3/cli/php.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, false},
		"php-cli.ini":                          {"/etc/php/8.3/cli/php-cli.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, false},
		"the default":                          {"/etc/php/8.3/fpm/php.ini", "sendmail_path = \"/usr/sbin/sendmail -t -i\"  ; of PHP\n", true, true},
		"that of Postfix, but with a sender":   {"/etc/php/8.3/cli/conf.d/99-mail.ini", "sendmail_path = /usr/sbin/sendmail -t -i -f me@example.com\n", true, false},
		"none":                                 {"/etc/php/8.3/fpm/php.ini", "sendmail_path =\n", false, true},
		"two, and nobody asks PHP":             {"/etc/php/8.3/fpm/php.ini", "sendmail_path = /usr/bin/msmtp -t\nsendmail_path = /usr/sbin/sendmail -t -i\n", false, true},
		"for one site alone":                   {"/etc/php/8.3/fpm/php.ini", "[HOST=b.test]\nsendmail_path = /usr/bin/msmtp -t\n[Path=/var/www/b.test]\nsendmail_path = x\n[mail function]\n", true, true},
		"for all after that":                   {"/etc/php/8.3/fpm/php.ini", "[HOST=b.test]\n[mail function]\nsendmail_path = /usr/bin/msmtp -t\n", false, true},
		"another version for the command line": {"/etc/php/8.4/cli/php.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, false},
		"php-cgi":                              {"/etc/php/8.4/cgi/conf.d/99-mail.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, false},
		"php-cgi with a file of its own":       {"/etc/php/8.4/cgi/php-cgi-fcgi.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, false},
		"phpdbg, which is gone":                {"/etc/php/8.3/phpdbg/php.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, true},
		"what no program reads by itself":      {"/etc/php/8.4/mods-available/mail.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, true},
		"one that is gone":                     {"/etc/php/8.2/cli/php.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, true},
		"another version":                      {"/etc/php/8.4/fpm/php.ini", "sendmail_path = /usr/bin/msmtp -t\n", true, true},
	} {
		s := newServer(t)
		s.write(tt.path, tt.content)
		s.write("/usr/bin/php8.4", "")
		s.write("/usr/bin/php-cgi8.4", "")
		// PHP leaves these out.
		s.write("/etc/php/8.3/cli/conf.d/directory.ini/x", "")
		if err := os.Symlink("99-loop.ini", s.at("/etc/php/8.3/cli/conf.d/99-loop.ini")); err != nil {
			t.Fatal(err)
		}
		s.apply(spec)
		if got := strings.Contains(s.read(poolPath(user)), "\nphp_admin_value[sendmail_path] = "+siteBin(user)+ours+"\n"); got != tt.fpm {
			t.Errorf("%s: the pool has ours: %t", name, got)
		}
		if got := strings.Contains(s.read(mailINI(user)), "\nsendmail_path = \""+siteBin(user)+ours+"\"\n"); got != tt.cli {
			t.Errorf("%s: %s has ours: %t", name, mailINI(user), got)
		}
	}
}

// An update brings it with a reload of PHP, and a site that has no PHP any more has nothing of it left.
func TestAnUpdateBringsTheProgramForMails(t *testing.T) {
	spec := phpSite(t, "a.test")
	user := spec.User.String()
	s := installed(t, spec)
	// As the release has left it.
	old := regexp.MustCompile(`(?m)^; mail\(\) fails(?s:.*)`).ReplaceAllString(s.read(poolPath(user)), "")
	if err := s.writeFile(file{path: poolPath(user), data: []byte(old), mode: 0o640}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{mailProgram(user), mailINI(user)} {
		if err := s.remove(path); err != nil {
			t.Fatal(err)
		}
	}
	s.reset()
	if !s.RenewFiles(t.Context()) {
		t.Fatal("the files were not renewed")
	}
	unit := fpmUnit(user) + ".service"
	lines := s.lines()
	if !slices.Contains(lines, systemctl+" reload "+unit) || slices.Contains(lines, systemctl+" restart "+unit) {
		t.Errorf("%q", lines)
	}
	if !strings.Contains(s.read(poolPath(user)), mailProgram(user)) || s.read(mailProgram(user)) != string(sendmailScript) {
		t.Error("the site has no program for mails")
	}

	spec.Kind, spec.PHP = "static", nil
	s.apply(spec)
	for _, path := range []string{mailProgram(user), mailINI(user)} {
		if there, err := s.exists(path); there || err != nil {
			t.Errorf("%s is still there, %v", path, err)
		}
		if known, err := s.hashesOf(path); len(known) > 0 || err != nil {
			t.Errorf("the record of %s is still there, %v", path, err)
		}
	}
}

// A file that cannot be read may set another program, and keeps nobody from changing a site or turning it off.
func TestASettingOfPHPThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	s := newServer(t)
	spec := phpSite(t, "a.test")
	path := "/etc/php/8.3/fpm/conf.d/10-closed.ini"
	s.write(path, "")
	if err := os.Chmod(s.at(path), 0); err != nil {
		t.Fatal(err)
	}
	s.apply(spec)
	ours := func() bool { return strings.Contains(s.read(poolPath(spec.User.String())), "sendmail_path]") }
	if ours() {
		t.Error("ours counts although somebody may have set another program")
	}
	// A site that has ours keeps it.
	for _, mode := range []os.FileMode{0o600, 0} {
		if err := os.Chmod(s.at(path), mode); err != nil {
			t.Fatal(err)
		}
		s.apply(spec)
		if !ours() {
			t.Errorf("ours is gone with the mode %o", mode)
		}
	}
	// For the command line, another version says for certain that there is one.
	ini := mailINI(spec.User.String())
	s.write("/etc/php/8.3/cli/conf.d/10-closed.ini", "")
	if err := os.Chmod(s.at("/etc/php/8.3/cli/conf.d/10-closed.ini"), 0); err != nil {
		t.Fatal(err)
	}
	if s.apply(spec); !strings.Contains(s.read(ini), "\nsendmail_path") {
		t.Error("the command line has lost ours")
	}
	s.write("/usr/bin/php8.4", "")
	s.write("/etc/php/8.4/cli/php.ini", "sendmail_path = /usr/bin/msmtp -t\n")
	if s.apply(spec); strings.Contains(s.read(ini), "\nsendmail_path") {
		t.Error("a file that cannot be read hides the setting of another version")
	}
	spec.Enabled = false
	s.apply(spec)
}

// What PHP 8.6 has said for each of these files. If it has another program than the default, ours must never take its place.
func TestLinesThatSetSendmailPath(t *testing.T) {
	const def = "/usr/sbin/sendmail -t -i"
	for content, php := range map[string]string{
		"other = 1\n":                               def,
		";sendmail_path = /x\n":                     def,
		"sendmail_path = " + def + "\n":             def,
		"sendmail_path=" + def + "\r\n":             def,
		"sendmail_path = " + def + ";c\n":           def,
		"\tsendmail_path\t=\t\"" + def + "\" ; c\n": def,
		"sendmail_path = '" + def + "' ; c\n":       def,
		"[HOST=b]\nsendmail_path = /x\n":            def,
		"[path=/b]\nsendmail_path = /x\n":           def,

		"sendmail_path = \"" + def + "; /x\"\n":                            def + "; /x",
		"sendmail_path = '" + def + "; /x'\n":                              def + "; /x",
		"sendmail_path = \"" + def + "\" -f x\n":                           def + "-f x",
		"sendmail_path = \"" + def + "\"\" -f x\"\n":                       def + " -f x",
		"sendmail_path = '" + def + "' '/x'\n":                             def + " /x",
		"sendmail_path = \"" + def + " \\\"a\\\"\"\n":                      def + ` "a"`,
		"sendmail_path = \"" + def + "\n; more\"\n":                        def + "\n; more",
		"sendmail_path = " + def + " # c\n":                                def + " # c",
		"sendmail_path = " + def + " | /x\n":                               "0",
		"sendmail_path =\n":                                                "",
		"a=1\rsendmail_path = /x\r":                                        "/x",
		"\ufeffsendmail_path = /x\n":                                       "/x",
		"[mail function]sendmail_path = /x\n":                              "/x",
		"[HOST]\nsendmail_path = /x\n":                                     "/x",
		"[ HOST=b]\nsendmail_path = /x\n":                                  "/x",
		"o = \"\n[HOST=b]\n\"\nsendmail_path = /x\n":                       "/x",
		"o = '\n;\n[HOST=b]\n'\nsendmail_path = /x\n":                      "/x",
		"o = \"An \\\"error\n[HOST=b]\n\"\nsendmail_path = /x\n":           "/x",
		"o = \"it's\n[HOST=b]\n\"\nsendmail_path = /x\n":                   "/x",
		"sendmail_path = /x\no = \"\nsendmail_path = " + def + "\n\"\n":    "/x",
		"sendmail_path = /x\n[HOST=b\n]\nsendmail_path = " + def + "\n":    "/x",
		"sendmail_path = /x\nbroken = (\nsendmail_path = " + def + "\n":    "/x",
		"sendmail_path = /x\n[HOST=b]\n[c]\nsendmail_path = " + def + "\n": "/x",
	} {
		if own := NamesMailProgram(content); own != (php != def) {
			t.Errorf("%q: %t, and PHP has %q", content, own, php)
		}
	}
}

// Nothing in the files that the packages of PHP bring may end what is believed, or the comment about sendmail_path in php.ini would
// count. These are all kinds of lines in those of Debian and of Sury; the VM test looks at the files themselves.
func TestDeliveredSettingsArePlain(t *testing.T) {
	const file = "[PHP]\n\n;;;;\n; It's \"in\" $HTTP_RAW \\ here\nengine = On\nprecision = 14\noutput_buffering = 4096\ndisable_functions =\n" +
		"error_reporting = E_ALL & ~E_DEPRECATED & ~E_STRICT\nmemory_limit = -1\nvariables_order = \"GPCS\"\ndefault_charset = \"UTF-8\"\n;include_path = \".:/usr/share/php\"\n" +
		"[CLI Server]\ncli_server.color = On\n[Pdo_mysql]\npdo_mysql.default_socket=\nsession.save_path = \"/var/lib/php/sessions\"\n" +
		"; configuration for php opcache module\n; priority=10\nzend_extension=opcache.so\nopcache.jit=off\nextension=pdo_mysql.so\n" +
		"[mail function]\n; For Unix only.\n;sendmail_path =\n;mail.log =\n; own ones\ndate.timezone = \"Europe/Warsaw\"\nerror_log = /var/log/php_errors.log ; mine\nsession.save_path = \"5;/tmp\"\n"
	if NamesMailProgram(file) {
		t.Error("the files of a package name a program for mails")
	}
	for line := range strings.Lines(file) {
		if NamesMailProgram(line + ";sendmail_path =\n") {
			t.Errorf("%q is not plain", line)
		}
	}
	for _, line := range []string{"a = \"x\\\\y\"\n", "a = \"${b}\"\n", "a = \"x\n", "a = 'x\n", "a = \"b\" \"c\"\n", "[a\n", "[HOST=\"b\"]\n", "a = (1\n"} {
		if !NamesMailProgram(line + ";sendmail_path = /x\n") {
			t.Errorf("%q is plain", line)
		}
	}
}
