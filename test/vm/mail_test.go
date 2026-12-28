//go:build vm

package vm

import (
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
)

const mailScript = `<?php $began = microtime(true); $sent = @mail('root@localhost', 'subject', str_repeat("text\n", 200000));
printf("%s %s\n", var_export($sent, true), microtime(true) - $began < 5 ? 'at once' : 'late');`

// With Postfix on the server, mail() never came back in a site. It has to fail at once wherever PHP runs, with a reason in the
// log of the site, whatever the site reaches in the network. A program that needs no rights of its own goes on sending, and a
// setting of the owner stays.
func TestMailWithPostfix(t *testing.T) {
	webServer(t)
	for _, line := range []string{"postfix postfix/main_mailer_type select Local only", "postfix postfix/mailname string mail.test"} {
		cmd := exec.Command("/usr/bin/debconf-set-selections")
		cmd.Stdin = strings.NewReader(line + "\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	aptGet(t, "install", "nftables", "postfix")
	needSandbox(t)
	needCron(t)
	outsideNetwork(t)
	key, public := newKey(t, "ola")

	open, closed := phpSpec(t, "open.test", "8.4"), phpSpec(t, "closed.test", "8.4")
	open.Network.Closed, closed.Network.Closed = false, true
	type way struct {
		name string
		run  func() string
	}
	waysOf := func(spec api.SiteSpec) []way {
		home := "/var/www/" + spec.Domain.String()
		return []way{
			{"PHP", func() string { return get(t, "http://"+spec.Domain.String()+"/mail.php").body }},
			{"a command of PHP", func() string { return php(t, spec, "/usr/bin/php8.4 "+home+"/public/mail.php 2>/dev/null") }},
			{"a cron job", func() string { return string(runNow(t, spec, 1).Output) }},
			{"a program", func() string {
				asSite(t, spec, "cd "+home+"; rm -f out.txt; touch go")
				within(t, 30*time.Second, "the program has tried it", exists(home+"/out.txt"))
				return string(readOptional(home + "/out.txt"))
			}},
			{"SSH", func() string { out, _ := visitorOf{t, clientIP(2), spec, key}.run("php public/mail.php"); return out }},
		}
	}
	logOf := func(spec api.SiteSpec) string {
		return string(readOptional("/var/log/simple-panel/sites/" + spec.Domain.String() + "/php.log"))
	}
	reason := regexp.MustCompile(`(?m)^\[[^]]+ UTC\] mail\(\) has sent nothing: a site cannot hand a mail to the mail server on this server\. .*SMTP`)
	for _, spec := range []api.SiteSpec{open, closed} {
		home := "/var/www/" + spec.Domain.String()
		mustApply(t, spec)
		put(t, spec, "public/shell.php", shell)
		put(t, spec, "public/mail.php", mailScript)
		applyKeys(t, spec, public)
		applyCron(t, spec, cronJobSpec(t, 1, never, "php "+home+"/public/mail.php"))
		mustSetPrograms(t, spec, []string{"loop 1 while :; do if [ -f go ]; then rm go; php public/mail.php >out.new 2>&1; mv out.new out.txt; fi; sleep 0.1; done"})
		for i, w := range waysOf(spec) {
			if out := w.run(); !strings.Contains(out, "false at once\n") {
				t.Errorf("%s of %s: %s", w.name, spec.Domain, out)
			}
			if n := len(reason.FindAllString(logOf(spec), -1)); n != i+1 {
				t.Errorf("after %s of %s, the log has it %d times: %s", w.name, spec.Domain, n, logOf(spec))
			}
		}
	}
	// What PHP would start by itself. Without this, all of the above would prove nothing.
	if out := php(t, open, `timeout 5 php -d sendmail_path="/usr/sbin/sendmail -t -i" -r 'mail("root@localhost", "s", "b");' 2>&1; echo "ended with $?"`); !strings.Contains(out, "ended with 124") {
		t.Errorf("Postfix does not hang: %s", out)
	}
	// timeout has only ended PHP.
	exec.Command("/usr/bin/pkill", "-KILL", "postdrop").Run()

	// The owner has another program, for websites alone at first.
	// It reads all of the mail, or PHP 8.5 says that it has failed.
	const sends = "#!/bin/sh\n{ echo \"$0 $*\"; head -c 20; cat >&2; } 2>/dev/null >\"/var/www/$1/mail.txt\"\n"
	write(t, "/usr/local/bin/sends", sends)
	output(t, "/usr/bin/chmod", "0755", "/usr/local/bin/sends")
	write(t, "/etc/php/8.4/fpm/conf.d/99-mail.ini", "sendmail_path = \"/usr/local/bin/sends open.test\"\n")
	mustApply(t, open)
	for i, w := range waysOf(open)[:2] {
		if out, want := w.run(), []string{"true at once\n", "false at once\n"}[i]; !strings.Contains(out, want) {
			t.Errorf("with a setting for websites, %s: %s", w.name, out)
		}
	}
	write(t, "/etc/php/8.4/cli/conf.d/99-mail.ini", "sendmail_path = \"/usr/local/bin/sends open.test\"\n")
	mustApply(t, open)
	for _, w := range waysOf(open) {
		if out := w.run(); !strings.Contains(out, "true at once\n") {
			t.Errorf("with a setting for all, %s: %s", w.name, out)
		}
	}
	// The site can start another version, whose setting counts there. So ours is on the command line of none then.
	output(t, "/usr/bin/mv", "/etc/php/8.4/cli/conf.d/99-mail.ini", "/etc/php/8.5/cli/conf.d/99-mail.ini")
	mustApply(t, open)
	for _, w := range []way{
		{"another version from a website", func() string { return php(t, open, "php8.5 /var/www/open.test/public/mail.php") }},
		{"another version over SSH", func() string {
			out, _ := visitorOf{t, clientIP(2), open, key}.run("php8.5 public/mail.php")
			return out
		}},
	} {
		if out := w.run(); !strings.Contains(out, "true at once\n") {
			t.Errorf("with a setting for another version, %s: %s", w.name, out)
		}
	}
	output(t, "/usr/bin/rm", "/etc/php/8.5/cli/conf.d/99-mail.ini")
	checkLinesAsPHPReadsThem(t, open)
	checkDeliveredSettings(t)
	checkRandomSettings(t, "/usr/bin/php8.4", 3000)
	// The default of PHP written down is no other program.
	for _, name := range []string{"fpm", "cli"} {
		write(t, "/etc/php/8.4/"+name+"/conf.d/99-mail.ini", "sendmail_path = /usr/sbin/sendmail -t -i\n")
	}
	mustApply(t, open)
	for _, w := range waysOf(open) {
		if out := w.run(); !strings.Contains(out, "false at once\n") {
			t.Errorf("with the default written down, %s: %s", w.name, out)
		}
	}
	output(t, "/usr/bin/rm", "/etc/php/8.4/fpm/conf.d/99-mail.ini", "/etc/php/8.4/cli/conf.d/99-mail.ini")
	mustApply(t, open)

	// A server without a mail server, and one with a program that needs no rights, which is started as before.
	aptGet(t, "purge", "postfix")
	if out := get(t, "http://closed.test/mail.php").body; !strings.Contains(out, "false at once\n") || !strings.Contains(logOf(closed), "this server has no program for that") {
		t.Errorf("without a mail server: %s, %s", out, logOf(closed))
	}
	write(t, "/usr/sbin/sendmail", "#!/bin/sh\n{ echo \"$*\"; head -c 20; cat >&2; } 2>/dev/null >\"$(cat /etc/of)\"/mail.txt\n")
	output(t, "/usr/bin/chmod", "0755", "/usr/sbin/sendmail")
	write(t, "/etc/of", "/var/www/open.test\n")
	for _, w := range waysOf(open) {
		asSite(t, open, "rm -f /var/www/open.test/mail.txt")
		if out, mail := w.run(), string(readOptional("/var/www/open.test/mail.txt")); !strings.Contains(out, "true at once\n") || !strings.HasPrefix(mail, "-t -i\nTo: root@localhost") {
			t.Errorf("with a program that sends, %s: %s, %q", w.name, out, mail)
		}
	}
	// PHP 8.5 takes the status 75 for sent. A program that reaches no server ends with it, and has lost the mail.
	write(t, "/usr/sbin/sendmail", "#!/bin/sh\ncat >/dev/null\nexit 75\n")
	if out := php(t, open, "php8.5 /var/www/open.test/public/mail.php 2>&1"); !strings.Contains(out, "false at once\n") || !strings.Contains(logOf(open), "/usr/sbin/sendmail ended with the status 75") {
		t.Errorf("a program that wants to try it again: %s, %s", out, logOf(open))
	}
	for _, spec := range []api.SiteSpec{open, closed} {
		checkHealthy(t, spec)
	}
	if left := fmt.Sprint(exec.Command("/usr/bin/pgrep", "postdrop").Run()); left == "<nil>" {
		t.Error("something still waits for Postfix")
	}
}

// checkLinesAsPHPReadsThem asks PHP what it makes of a file. If that is another program than its default, ours must not take its
// place. The value says whether the site has ours: it may also lack it where PHP has the default, but not for a plain one.
func checkLinesAsPHPReadsThem(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	const path, def = "/etc/php/8.4/cli/conf.d/99-mail.ini", "/usr/sbin/sendmail -t -i"
	for content, plain := range map[string]bool{
		";sendmail_path = /x\n": true, "sendmail_path=" + def + "\r\n": true, "sendmail_path = \"" + def + "\" ; c\n": true, "sendmail_path = '" + def + "';c\n": true,
		"[HOST=b.test]\nsendmail_path = /x\n": true, "[PATH=/var/www/b.test]\nsendmail_path = /x\n": true,
		"sendmail_path = \"" + def + "; /usr/local/bin/after-mail\"\n": false, "sendmail_path = '" + def + "; /x'\n": false, "sendmail_path = \"" + def + "\"\" -f x\"\n": false,
		"sendmail_path = \"" + def + " \\\"a\\\"\"\n": false, "sendmail_path = \"" + def + "\n; more\"\n": false, "sendmail_path = " + def + " # c\n": false,
		"a=1\rsendmail_path = /x\r": false, "[mail function]sendmail_path = /x\n": false, "[HOST]\nsendmail_path = /x\n": false, "[ HOST=b.test]\nsendmail_path = /x\n": false,
		"o = \"\n[HOST=b.test]\n\"\nsendmail_path = /x\n": false, "sendmail_path = /x\n[HOST=b.test]\n[c]\nsendmail_path = " + def + "\n": false,
	} {
		write(t, path, content)
		said := output(t, "/usr/bin/php8.4", "-r", "echo ini_get('sendmail_path');")
		mustApply(t, spec)
		ours := strings.Contains(string(readOptional("/etc/simple-panel/bin/"+spec.User.String()+"/mail.ini")), "\nsendmail_path = ")
		if ours != plain || (said == def) != plain {
			t.Errorf("%q: PHP has %q, and the site has ours: %t", content, said, ours)
		}
	}
	output(t, "/usr/bin/rm", path)
}

// checkDeliveredSettings has each file that the packages of PHP bring end with a comment that counts if a line before is not plain.
func checkDeliveredSettings(t *testing.T) {
	t.Helper()
	files := 0
	for _, pattern := range []string{"/usr/lib/php/*/php.ini-*", "/usr/share/php/*/*/*.ini", "/usr/share/php/*/*.ini", "/etc/php/*/*/php.ini", "/etc/php/*/mods-available/*.ini"} {
		paths, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			files++
			if agent.NamesMailProgram(string(readOptional(path)) + "\n;sendmail_path =\n") {
				t.Errorf("%s has a line that is not plain", path)
			}
		}
	}
	if files < 20 {
		t.Errorf("only %d files of PHP", files)
	}
}

// checkRandomSettings puts files together from pieces and asks PHP itself what it reads. Wherever that is another program than the
// default, the panel must see that there is one.
func checkRandomSettings(t *testing.T, php string, n int) {
	t.Helper()
	const def = "/usr/sbin/sendmail -t -i"
	r := rand.New(rand.NewPCG(1, 1))
	dir := t.TempDir()
	contents := make([]string, n)
	for i := range contents {
		contents[i] = randomSettings(r, def)
		write(t, fmt.Sprintf("%s/%05d.ini", dir, i), contents[i])
	}
	cmd := exec.Command("/bin/sh", "-c", `for f in "$1"/*.ini; do "$2" -c "$f" -r 'echo "\n=", bin2hex(ini_get("sendmail_path")), "\n";' 2>/dev/null; done | grep ^=`, "sh", dir, php)
	cmd.Env = []string{"PHP_INI_SCAN_DIR="}
	out, err := cmd.Output()
	said := strings.Fields(string(out))
	if err != nil || len(said) != n {
		t.Fatalf("PHP has read %d of %d files: %v", len(said), n, err)
	}
	others, careful := 0, 0
	for i, content := range contents {
		value, err := hex.DecodeString(strings.TrimPrefix(said[i], "="))
		if err != nil {
			t.Fatal(err)
		}
		other := strings.TrimRight(string(value), " \t") != def
		switch names := agent.NamesMailProgram(content); {
		case other && !names:
			t.Errorf("%q: PHP has %q, and the panel sees no other program", content, value)
		case other:
			others++
		case names:
			careful++
		}
	}
	t.Logf("%d random files: PHP has another program in %d, and the panel only believes so in %d more", n, others, careful)
	if others < n/10 || others+careful > n*9/10 {
		t.Error("these files prove little")
	}
}

// randomSettings is a file from pieces that a parser can stumble over. Half of them are whole lines alone, that open and close texts and
// sections, because PHP stops reading at most of the others.
func randomSettings(r *rand.Rand, def string) string {
	lines := []string{
		`a = "x`, `a = 'x`, `a = "x\"y`, `a = "x\\"`, `a = 'x\'`, `a = "it's`, `"`, `'`, `\"`, `b"`, `;"`, `; it's`, `a = x`, `a = "x;y"`, `a = "x" 'y'`, ``,
		`[c]`, `[HOST=b.test]`, `[HOST=b.test]`, `[PATH=/b]`, `[host=b.test]`, "sendmail_path = " + def, `sendmail_path = "` + def + `"`, `sendmail_path = '` + def + `'`, `sendmail_path = /x`,
	}
	pieces := append([]string{
		`"`, `'`, `\`, `\"`, `\'`, `\\`, `;`, `[`, `]`, `=`, ` `, "\t", `$`, `${`, `{`, `}`, `(`, `)`, `|`, `&`, `~`, `!`, `^`, `#`, `%`, `,`, `a`, `HOST`, "\ufeff", "\x00",
		`a = `, `a = "x" "`, `a[] = x`, `a = E_ALL & ~E_STRICT`, `[HOST=b.test`, `[HOST="b.test"]`, `[HOST=`, `[ PATH=/b]`, `[PATH]`,
		"sendmail_path=" + def, `sendmail_path = "` + def, def, `sendmail_path = "/x"`, `sendmail_path = '/x'`, `sendmail_path = "/x`, `sendmail_path`, `sendmail_path = `, `/x`,
	}, lines...)
	ends := []string{"\n", "\n", "\n", "\r\n", "\r", "", "", " "}
	if r.IntN(2) == 0 {
		pieces, ends = lines, []string{"\n", "\n", "\n", "\r\n", "\r"}
	}
	var b strings.Builder
	for range 1 + r.IntN(8) {
		b.WriteString(pieces[r.IntN(len(pieces))] + ends[r.IntN(len(ends))])
	}
	if r.IntN(2) == 0 { // or most files would not come to it
		b.WriteString([]string{"\n", "\"\n", "'\n"}[r.IntN(3)] + "sendmail_path = /x\n")
	}
	return b.String()
}
