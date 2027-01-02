//go:build vm

package vm

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

const siteDropIn = "/etc/ssh/sshd_config.d/01-simple-panel-sites.conf"

// needSandbox installs what the package of the panel depends on and what the setup
// installs for deployments, if the VM lacks it.
func needSandbox(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	if err := apt.InstallMinimal(ctx, sysruntest.Changer{Runner: sysrun.Exec{}}, func(m string) { t.Log(m) }, "bubblewrap", "libpam-systemd", "logrotate", "git", "rsync"); err != nil {
		t.Fatal(err)
	}
}

func siteKeys(t *testing.T, public ...string) []api.SSHKey {
	t.Helper()
	var keys []api.SSHKey
	for i, line := range public {
		keys = append(keys, api.SSHKey{Name: fmt.Sprintf("key %d", i), Key: parse(t, ident.ParseSSHKey, line)})
	}
	return keys
}

// applyKeys makes the keys of a site these and no others.
func applyKeys(t *testing.T, spec api.SiteSpec, public ...string) {
	t.Helper()
	req := api.SSHKeysApply{Site: spec.Domain, User: spec.User, Keys: siteKeys(t, public...), Remove: []string{}}
	for _, key := range keysStatus(t, spec).Keys {
		if !slices.ContainsFunc(req.Keys, func(k api.SSHKey) bool { return k.Key.Fingerprint() == key.ID }) {
			req.Remove = append(req.Remove, key.ID)
		}
	}
	if _, err := call[struct{}](t, api.OpSSHKeysApply, req); err != nil {
		t.Fatalf("sshkeys.apply %s: %v", spec.Domain, err)
	}
}

func keysStatus(t *testing.T, spec api.SiteSpec) api.SSHKeysStatus {
	t.Helper()
	status, err := call[api.SSHKeysStatus](t, api.OpSSHKeysStatus, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	return status
}

// visitorOf logs in to a site from outside of the server.
type visitorOf struct {
	t    *testing.T
	from string
	spec api.SiteSpec
	key  string
}

func (v visitorOf) client(command string, options ...string) *exec.Cmd {
	v.t.Helper()
	return sshClient(v.t, v.from, v.spec.User.String()+"@"+serverIP, proof{key: v.key}, command, options...)
}

// run returns the output of a command and its exit status.
func (v visitorOf) run(command string, options ...string) (string, int) {
	v.t.Helper()
	cmd := v.client(command, options...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		v.t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// transfer runs a program outside that itself starts ssh.
func (v visitorOf) transfer(program string, args ...string) string {
	v.t.Helper()
	cmd := exec.Command("/usr/sbin/ip", append([]string{"netns", "exec", outside, program}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+strings.Join(v.sshCommand(), " "))
	out, err := cmd.CombinedOutput()
	if err != nil {
		v.t.Errorf("%s %v: %v\n%s", program, args, err, out)
	}
	return string(out)
}

func (v visitorOf) sshOptions() []string {
	return []string{"-i", v.key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "-o", "BindAddress=" + v.from}
}

func (v visitorOf) sshCommand() []string { return append([]string{"/usr/bin/ssh"}, v.sshOptions()...) }

func (v visitorOf) address() string { return v.spec.User.String() + "@" + serverIP }

// start runs a client that goes on, with its stdin and output.
func (v visitorOf) start(command string, options ...string) (*exec.Cmd, io.WriteCloser, *lockedBuffer) {
	v.t.Helper()
	cmd := v.client(command, options...)
	in, err := cmd.StdinPipe()
	if err != nil {
		v.t.Fatal(err)
	}
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(func() { cmd.Process.Kill() })
	return cmd, in, out
}

func TestSiteSSH(t *testing.T) {
	webServer(t)
	stopDailyApt(t)
	needSandbox(t)
	aptGet(t, "install", "php8.3-zip") // for checkTools
	outsideNetwork(t)
	key, public := newKey(t, "ola")
	other, otherPublic := newKey(t, "jan")
	stolen, stolenPublic := newKey(t, "stolen")

	// The administrator, who must never notice any of this.
	adminKey, adminPublic := newKey(t, "admin")
	output(t, "/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "boss")
	output(t, "/usr/bin/install", "-d", "-o", "boss", "-g", "boss", "-m", "0700", "/home/boss/.ssh")
	if err := os.WriteFile("/home/boss/.ssh/authorized_keys", []byte(adminPublic+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/chown", "boss:boss", "/home/boss/.ssh/authorized_keys")
	// The owner has moved the home directories to another disk. bubblewrap mounts nothing on a link.
	if err := os.Rename("/home", "/other-disk"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/other-disk", "/home"); err != nil {
		t.Fatal(err)
	}
	boss := func() {
		t.Helper()
		if out, err := ssh(t, clientIP(3), "boss@"+serverIP, proof{key: adminKey}, "echo $SSH_CLIENT; tty; cat ~/.ssh/authorized_keys"); err != nil || !strings.Contains(out, adminPublic) {
			t.Fatalf("the administrator: %v %s", err, out)
		}
	}
	// A provider that lets everybody in with passwords.
	if err := os.WriteFile("/etc/ssh/sshd_config.d/50-provider.conf", []byte("PasswordAuthentication yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "restart", "ssh.service")
	eventually(t, "sshd is back", func() bool { return reachesHere(22) })
	open := sshClient(t, clientIP(3), "boss@"+serverIP, proof{key: adminKey}, "echo ready; read word; echo got-$word")
	openIn, err := open.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	openOut := &lockedBuffer{}
	open.Stdout, open.Stderr = openOut, openOut
	if err := open.Start(); err != nil {
		t.Fatal(err)
	}
	defer open.Process.Kill()
	eventually(t, "the administrator is logged in", func() bool { return strings.Contains(openOut.String(), "ready") })

	a, b, s := phpSpec(t, "a.test", "8.3"), phpSpec(t, "b.test", "8.4"), phpSpec(t, "s.test", "8.4")
	s.Kind, s.PHP = api.KindStatic, nil
	for _, spec := range []api.SiteSpec{a, b, s} {
		mustApply(t, spec)
	}
	put(t, a, "public/shell.php", shell)
	put(t, b, "public/shell.php", shell)
	put(t, b, ".env", "SECRET of b")
	eventually(t, "a and b answer", func() bool {
		_, errA := request("http://a.test/shell.php", strings.NewReader("run=id"))
		x, errB := request("http://b.test/shell.php", strings.NewReader("run=id"))
		return errA == nil && errB == nil && x.status == 200
	})
	uidA := strconv.Itoa(int(siteUser(t, a).Uid))
	ola := visitorOf{t, clientIP(2), a, key}

	// Keys that a script of the site puts into its own home directory, before the
	// panel has any key for it.
	php(t, a, "mkdir -m 700 /var/www/a.test/.ssh; echo '"+stolenPublic+"' >/var/www/a.test/.ssh/authorized_keys; chmod 600 /var/www/a.test/.ssh/authorized_keys")
	thief := visitorOf{t, clientIP(4), a, stolen}
	stranger := 10
	deniedTo := func(name string, v visitorOf, options ...string) {
		t.Helper()
		// Each from another address: sshd makes one that has failed wait.
		stranger++
		v.from = clientIP(stranger)
		if out, code := v.run("id", options...); code == 0 || !strings.Contains(out, "Permission denied (publickey)") {
			t.Errorf("%s: exit %d %s", name, code, out)
		}
	}
	deniedTo("a key from ~/.ssh, no keys of the panel", thief)
	deniedTo("the same for a tunnel", thief, "-N")

	applyKeys(t, a, public)
	deniedTo("a key from ~/.ssh", thief)
	deniedTo("a key that nobody knows", visitorOf{t, clientIP(4), a, other})
	deniedTo("the key of a for b", visitorOf{t, clientIP(4), b, key})
	// Not even with a password that somebody has set by mistake.
	chpasswd := exec.Command("/usr/sbin/chpasswd")
	chpasswd.Stdin = strings.NewReader(a.User.String() + ":known\n")
	if err := chpasswd.Run(); err != nil {
		t.Fatal(err)
	}
	if out, err := ssh(t, clientIP(5), ola.address(), proof{password: "known"}, "id"); err == nil || !strings.Contains(out, "Permission denied (publickey)") {
		t.Errorf("with a password: %v %s", err, out)
	}
	output(t, "/usr/sbin/usermod", "--lock", a.User.String())
	checkOwner(t, siteDropIn, 0, 0, 0o644)
	checkOwner(t, "/etc/ssh/authorized_keys.d/"+a.User.String(), 0, siteUser(t, a).Gid, 0o640)
	boss()
	io.WriteString(openIn, "word\n")
	if err := open.Wait(); err != nil || !strings.Contains(openOut.String(), "got-word") {
		t.Errorf("the open session of the administrator was cut: %v %s", err, openOut.String())
	}

	checkCommandsOverSSH(t, ola, uidA)
	checkTransfers(t, ola)
	checkTerminal(t, ola)
	checkTunnels(t, ola)
	checkSandbox(t, ola, b)
	helper := prepareProbes(t, a, b)
	output(t, "/usr/bin/systemctl", "daemon-reload") // after which systemd forgets SocketBindDeny
	checkProbes(t, "an SSH session", a, b, helper, func(command string) string { out, _ := ola.run(command); return out })
	checkProbes(t, "PHP next to SSH sessions", a, b, helper, func(command string) string { return php(t, a, command) })
	// The helper runs as the user of a, which the tests below count, and b is open to all.
	syscall.Kill(helper, syscall.SIGKILL)
	syscall.Wait4(helper, nil, 0, nil)
	mustApply(t, b)
	checkTools(t, ola)
	// The block for sites is gone when sshd reads its files, and comes back without a reload.
	// Then sshd knows no sandbox, although the files are right.
	const away = "/root/sp-test-drop-in"
	if err := os.Rename(siteDropIn, away); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh.service")
	time.Sleep(1100 * time.Millisecond)
	if err := os.Rename(away, siteDropIn); err != nil {
		t.Fatal(err)
	}
	if status := keysStatus(t, a); !strings.Contains(status.Problem, "may not have read its configuration for sites") || !status.Repairable {
		t.Errorf("sshd without the block for sites: %+v", status)
	}
	applyKeys(t, a, public)
	if status := keysStatus(t, a); status.Problem != "" {
		t.Errorf("after applying the keys: %+v", status)
	}
	if status := keysStatus(t, s); len(status.Keys) != 0 || !status.Closed {
		t.Errorf("a site without a key: %+v", status)
	}
	if out, _ := ola.run("ls /var/www"); strings.TrimSpace(out) != "a.test" {
		t.Errorf("not in the sandbox: %q", out)
	}
	checkConnectionEnds(t, ola)
	checkSSHLimits(t, ola, uidA)

	// Other kinds of sites. They have no php of their own.
	applyKeys(t, s, public)
	if out, code := (visitorOf{t, clientIP(2), s, key}).run("pwd; ls /etc/simple-panel; echo x >file; cat file; id -un"); code != 0 || out != "/var/www/s.test\nx\n"+s.User.String()+"\n" {
		t.Errorf("a static site: exit %d %s", code, out)
	}
	for _, spec := range []api.SiteSpec{a, b, s} {
		checkHealthy(t, spec)
	}

	// Two people. When one leaves, sessions end and only the other gets in.
	applyKeys(t, a, public, otherPublic)
	jan := visitorOf{t, clientIP(2), a, other}
	session, _, out := jan.start("echo in; sleep 600")
	eventually(t, "Jan is logged in", func() bool { return strings.Contains(out.String(), "in\n") })
	if status := keysStatus(t, a); len(status.Keys) != 2 || status.Problem != "" {
		t.Errorf("status %+v", status)
	}
	// A request that does not say what goes could mean that all others do.
	incomplete := map[string]any{"Site": a.Domain, "User": a.User, "Keys": siteKeys(t, public)}
	if _, err := call[struct{}](t, api.OpSSHKeysApply, incomplete); err == nil || !strings.Contains(err.Error(), "it is missing which SSH keys are to go") || len(keysStatus(t, a).Keys) != 2 {
		t.Errorf("a request without what goes: %v", err)
	}
	applyKeys(t, a, public)
	ended := make(chan error, 1)
	go func() { ended <- session.Wait() }()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("the session of a removed key ended by itself")
		}
	case <-time.After(20 * time.Second):
		t.Error("the session of a removed key goes on")
	}
	deniedTo("a removed key", jan)
	if out, code := ola.run("id -u"); code != 0 || out != uidA+"\n" {
		t.Errorf("the key that stayed: exit %d %s", code, out)
	}

	checkLoginInProgress(t, a, public)
	checkStrangers(t, public)
	checkServerThatKeepsSitesOut(t, a, public)
	checkReloads(t, a, public)
	checkUnreadChanges(t, b, public)
	// The agent looks every five minutes. If that was while sshd did not know the rules, it has shut out all sites, and
	// would let them in again only at its next look.
	mustApply(t, a)
	checkShellIsTaken(t, ola, public)
	mustApply(t, a)
	mustApply(t, b)
	boss()

	// The last key.
	applyKeys(t, a)
	deniedTo("a site without keys", ola)
	if shell := strings.Split(strings.TrimSpace(output(t, "/usr/bin/getent", "passwd", a.User.String())), ":")[6]; shell != "/usr/sbin/nologin" {
		t.Errorf("the shell without keys is %s", shell)
	}
	checkHealthy(t, a)

	// The deletion ends a session that does not want to.
	applyKeys(t, a, public)
	session, _, out = ola.start("trap '' TERM HUP INT; echo in; while :; do sleep 1; done")
	eventually(t, "Ola is logged in", func() bool { return strings.Contains(out.String(), "in\n") })
	uid := siteUser(t, a).Uid
	mustDelete(t, a)
	if left := remains(t, a, uid); len(left) > 0 {
		t.Errorf("left of the site: %q", left)
	}
	if err := session.Wait(); err == nil {
		t.Error("the session survived the deletion")
	}
	deniedTo("a deleted site", ola)
	checkHealthy(t, b)
	boss()
}

func checkCommandsOverSSH(t *testing.T, ola visitorOf, uid string) {
	t.Helper()
	bin := "/etc/simple-panel/bin/" + ola.spec.User.String()
	if out := output(t, "/usr/bin/php", "-v"); !strings.HasPrefix(out, "PHP 8.5.") {
		t.Fatalf("this test needs another default than the site's version: %s", out)
	}
	for _, tt := range []struct {
		command, want string // want is a pattern
		code          int
	}{
		{"id -u; id -g; id -G; pwd; echo $HOME $USER $SHELL", uid + "\n" + uid + "\n" + uid + "\n/var/www/a.test\n/var/www/a.test " + ola.spec.User.String() + " /bin/bash\n", 0},
		{"php -v | head -n1; command -v php", `PHP 8\.3\..*\n` + bin + "/php\n", 0},
		{"exit 7", "", 7},
		{"kill -TERM $$", "", 143},
		{"no-such-program", `.*no-such-program: command not found\n`, 127},
		{`printf '%s\n' "100%" 'it"s' "$(echo sub)" \$HOME; echo err >&2`, `100%\nit"s\nsub\n\$HOME\nerr\n`, 0},
		// What a deployment does: long lines with a release, a link and PHP.
		{"cd ~ && mkdir -p releases/1/public shared && ( test -h current && rm current || true ) && ln -nfs --relative releases/1 current && readlink current && php -r 'echo PHP_SAPI, PHP_EOL;'", "releases/1\ncli\n", 0},
	} {
		if out, code := ola.run(tt.command); code != tt.code || !regexp.MustCompile(`^(?:`+tt.want+`)$`).MatchString(out) {
			t.Errorf("%s: exit %d %q, want %d %q", tt.command, code, out, tt.code, tt.want)
		}
	}
	// A shell without a terminal reads commands from stdin. /etc/profile has set
	// PATH anew by then.
	cmd := ola.client("")
	cmd.Args = cmd.Args[:len(cmd.Args)-1]
	cmd.Stdin = strings.NewReader("shopt login_shell; echo $PATH; php -v | head -n1; exit 5\n")
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 5 || !regexp.MustCompile(`^login_shell\s+on\n`+bin+`:/usr/local/bin:.*\nPHP 8\.3\..*\n$`).Match(out) {
		t.Errorf("a login shell: exit %d %q", code, out)
	}
	// Two sessions over one connection, as Deployer has them.
	control := []string{"-o", "ControlMaster=auto", "-o", "ControlPath=/run/sp-test-%h-%r", "-o", "ControlPersist=20"}
	for i := range 3 {
		if out, code := ola.run(fmt.Sprintf("echo %d", i), control...); code != 0 || out != fmt.Sprintf("%d\n", i) {
			t.Errorf("a shared connection: exit %d %q", code, out)
		}
	}
	ola.client("", "-O", "exit", control[2], control[3]).Run()
}

// checkTools does what Composer and WP-CLI do: PHP on the command line that downloads,
// unpacks, runs other programs, locks files and has a session.
func checkTools(t *testing.T, ola visitorOf) {
	t.Helper()
	put(t, ola.spec, "tool.php", `<?php
error_reporting(E_ALL); ini_set('display_errors', '1');
$release = file_get_contents('http://deb.debian.org/debian/dists/trixie/Release');
file_put_contents(sys_get_temp_dir().'/download', $release) or exit("no temporary file\n");
@mkdir(getenv('HOME').'/vendor');
rename(sys_get_temp_dir().'/download', getenv('HOME').'/vendor/release') or exit("not moved\n");
$lock = fopen(getenv('HOME').'/vendor/lock', 'c'); flock($lock, LOCK_EX) or exit("no lock\n");
session_start(); $_SESSION['x'] = 1; session_write_close();
$zip = new ZipArchive; $zip->open(getenv('HOME').'/vendor/a.zip', ZipArchive::CREATE); $zip->addFromString('src/a.php', 'A'); $zip->close();
$zip->open(getenv('HOME').'/vendor/a.zip'); $zip->extractTo(getenv('HOME').'/vendor'); $zip->close();
$git = proc_open(['git', '--version'], [1 => ['pipe', 'w']], $pipes); echo stream_get_contents($pipes[1]); proc_close($git);
echo strlen($release) > 1000 ? "downloaded\n" : "nothing\n", file_get_contents(getenv('HOME').'/vendor/src/a.php'), "\n";
`)
	if out, code := ola.run("cd ~ && php tool.php"); code != 0 || !regexp.MustCompile(`^git version .*\ndownloaded\nA\n$`).MatchString(out) {
		t.Errorf("a tool written in PHP: exit %d %s", code, out)
	}
}

func checkTransfers(t *testing.T, ola visitorOf) {
	t.Helper()
	dir := t.TempDir()
	data := make([]byte, 5<<20)
	rand.Read(data)
	source := dir + "/random"
	if err := os.WriteFile(source, data, 0o644); err != nil {
		t.Fatal(err)
	}
	same := func(name, path string) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: %d bytes, %v", name, len(got), err)
		}
	}
	// Every byte value in both directions, through a pipe.
	cmd := ola.client("cat >piped && cat piped")
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.Output(); err != nil || !bytes.Equal(out, data) {
		t.Errorf("through a pipe: %d bytes, %v", len(out), err)
	}
	// Noisy startup files must not get into a transfer.
	put(t, ola.spec, ".bashrc", "echo NOISE\n")
	batch := dir + "/batch"
	if err := os.WriteFile(batch, []byte("put "+source+" up\nget up "+dir+"/down\nrename up renamed\nmkdir made\nls -l\nchmod 600 renamed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ola.transfer("/usr/bin/sftp", append(ola.sshOptions(), "-b", batch, ola.address())...)
	same("sftp", dir+"/down")
	same("sftp on the server", "/var/www/a.test/renamed")
	// The administrator has given the server options.
	const conf = "/etc/ssh/sshd_config"
	original, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	subsystem := regexp.MustCompile(`(?m)^Subsystem\s+sftp.*$`)
	for _, line := range []string{"Subsystem sftp /usr/lib/openssh/sftp-server -l INFO -u 0077", "Subsystem sftp internal-sftp -l INFO -u 0077"} {
		if err := os.WriteFile(conf, subsystem.ReplaceAll(original, []byte(line)), 0o644); err != nil {
			t.Fatal(err)
		}
		reloadSSH(t)
		os.Remove("/var/www/a.test/masked")
		if err := os.WriteFile(batch, []byte("put "+source+" masked\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ola.transfer("/usr/bin/sftp", append(ola.sshOptions(), "-b", batch, ola.address())...)
		same(line, "/var/www/a.test/masked")
		checkOwner(t, "/var/www/a.test/masked", siteUser(t, ola.spec).Uid, siteUser(t, ola.spec).Gid, 0o600)
	}
	if err := os.WriteFile(conf, original, 0o644); err != nil {
		t.Fatal(err)
	}
	reloadSSH(t)
	if err := os.Remove("/var/www/a.test/.bashrc"); err != nil {
		t.Fatal(err)
	}
	for _, way := range [][]string{nil, {"-O"}} {
		ola.transfer("/usr/bin/scp", append(append(ola.sshOptions(), way...), source, ola.address()+":copied")...)
		ola.transfer("/usr/bin/scp", append(append(ola.sshOptions(), way...), ola.address()+":copied", dir+"/back")...)
		same(fmt.Sprintf("scp %v", way), dir+"/back")
	}
	ola.transfer("/usr/bin/rsync", "-a", "--delete", "-e", strings.Join(ola.sshCommand(), " "), "/etc/apt/", ola.address()+":synced/")
	if out, code := ola.run("cat synced/apt.conf.d/01autoremove"); code != 0 || !strings.Contains(out, "NeverAutoRemove") {
		t.Errorf("rsync: exit %d %s", code, out)
	}

	// git in both directions, and out of a session to another server.
	if _, code := ola.run("git init -q --bare repo.git"); code != 0 {
		t.Error("git init failed")
	}
	clone := dir + "/clone"
	ola.transfer("/usr/bin/git", "clone", "-q", ola.address()+":repo.git", clone)
	git := func(args ...string) {
		ola.transfer("/usr/bin/git", append([]string{"-C", clone, "-c", "user.name=x", "-c", "user.email=x@example.com"}, args...)...)
	}
	git("commit", "-q", "--allow-empty", "-m", "first")
	git("push", "-q", "origin", "HEAD:refs/heads/main")
	if out, code := ola.run("git -C repo.git log --format=%s main"); code != 0 || out != "first\n" {
		t.Errorf("git: exit %d %q", code, out)
	}
	const toServer = "ssh -o BatchMode=yes -o StrictHostKeyChecking=no nobody@127.0.0.1"
	if out, _ := ola.run(toServer); !strings.Contains(out, "Connection refused") {
		t.Errorf("ssh from a session gets to this server without an exception: %s", out)
	}
	mustApply(t, allowing(t, ola.spec, "22"))
	if out, _ := ola.run(toServer); !strings.Contains(out, "Permission denied") {
		t.Errorf("ssh from a session does not get to a server: %s", out)
	}
	mustApply(t, ola.spec)

	// /tmp is that of the site, the same in every session.
	if err := os.WriteFile("/tmp/of-the-server", []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	ola.run("echo shared >/tmp/mine")
	if out, _ := ola.run("cat /tmp/mine /tmp/of-the-server; ls /var/tmp"); !strings.Contains(out, "shared") || strings.Contains(out, "SECRET") || strings.Contains(out, "systemd-private") {
		t.Errorf("/tmp of a session: %s", out)
	}
	checkOwner(t, "/var/www/a.test/.sp/tmp", siteUser(t, ola.spec).Uid, siteUser(t, ola.spec).Gid, fs.ModeDir|0o700)
}

// checkTerminal types into sessions with a terminal.
func checkTerminal(t *testing.T, ola visitorOf) {
	t.Helper()
	ends := func(name string, cmd *exec.Cmd, out *lockedBuffer, code int) {
		t.Helper()
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
			if got := cmd.ProcessState.ExitCode(); got != code {
				t.Errorf("%s: exit %d, want %d: %q", name, got, code, out.String())
			}
		case <-time.After(15 * time.Second):
			t.Errorf("%s does not end: %q", name, out.String())
		}
	}
	shows := func(out *lockedBuffer, text string) {
		t.Helper()
		eventually(t, fmt.Sprintf("%q on the terminal", text), func() bool { return strings.Contains(out.String(), text) })
	}

	cmd, in, out := ola.start("echo ready; sleep 600", "-tt")
	shows(out, "ready")
	io.WriteString(in, "\x03")
	ends("Ctrl-C", cmd, out, 130)

	// A program can clean up after Ctrl-C, and take its time.
	cmd, in, out = ola.start(`trap 'echo cleaning; sleep 1; echo cleaned; exit 9' INT; echo ready; while :; do sleep 0.1; done`, "-tt")
	shows(out, "ready")
	io.WriteString(in, "\x03")
	ends("Ctrl-C with a trap", cmd, out, 9)
	if !strings.Contains(out.String(), "cleaned") {
		t.Errorf("the trap was cut short: %q", out.String())
	}

	cmd = ola.client("", "-tt")
	cmd.Args = cmd.Args[:len(cmd.Args)-1]
	cmd.Env = append(cmd.Env, "TERM=xterm")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out = &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	shows(out, "$ ")
	io.WriteString(in, "tty && echo tty-$?\n")
	shows(out, "tty-0")
	io.WriteString(in, "sleep 600\n")
	time.Sleep(500 * time.Millisecond)
	io.WriteString(in, "\x03")
	io.WriteString(in, "echo code-$?\n")
	shows(out, "code-130")
	io.WriteString(in, "sleep 600\n")
	time.Sleep(500 * time.Millisecond)
	io.WriteString(in, "\x1a")
	// "wait" does not wait for a job that the shell still takes for stopped.
	io.WriteString(in, "jobs; while kill -KILL %1 2>/dev/null; do sleep 0.1; done; echo path-$PATH\n")
	shows(out, "Stopped")
	shows(out, "path-/etc/simple-panel/bin/"+ola.spec.User.String()+":")
	io.WriteString(in, "exit 3\n")
	ends("a shell", cmd, out, 3)
}

// tunnel leads a port outside of the server to target, until end is called.
func (v visitorOf) tunnel(port int, target string) (end func()) {
	v.t.Helper()
	cmd, _, _ := v.start("", "-N", "-L", fmt.Sprintf("%d:%s", port, target))
	eventually(v.t, "the client listens", func() bool {
		return strings.Contains(output(v.t, "/usr/sbin/ip", "netns", "exec", outside, "ss", "-tln"), fmt.Sprintf("127.0.0.1:%d ", port))
	})
	return func() { cmd.Process.Kill(); cmd.Wait() }
}

func checkTunnels(t *testing.T, ola visitorOf) {
	t.Helper()
	name := parse(t, ident.ParseDBName, "a_test")
	needMariaDB(t)
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: ola.spec.Domain, Name: name, User: name})
	if err != nil {
		t.Fatal(err)
	}
	// curl tells what is at the end of a tunnel, or that there is nothing.
	through := func(port int, target string) string {
		t.Helper()
		defer ola.tunnel(port, target)()
		if strings.HasSuffix(target, ":3306") && strings.HasPrefix(target, "127.0.0.1") {
			cmd := exec.Command("/usr/sbin/ip", "netns", "exec", outside, "/usr/bin/mariadb", "--protocol=tcp", "--host=127.0.0.1", fmt.Sprintf("--port=%d", port),
				"--user=a_test", "--skip-ssl", "--batch", "--skip-column-names", "--execute=SELECT CURRENT_USER()", "a_test")
			cmd.Env = append(os.Environ(), "MYSQL_PWD="+secret.Password)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("mariadb: %v", err)
			}
			return string(out)
		}
		out, _ := exec.Command("/usr/sbin/ip", "netns", "exec", outside, "curl", "-sS", "--max-time", "5", fmt.Sprintf("http://127.0.0.1:%d/", port)).CombinedOutput()
		return string(out)
	}
	if out := through(3307, "127.0.0.1:3306"); !strings.HasPrefix(out, "a_test@") {
		t.Errorf("the database through a tunnel: %q", out)
	}
	for i, target := range []string{"127.0.0.1:80", "127.0.0.1:22", serverIP + ":3306", "localhost:3306", "[::1]:80", clientIP(5) + ":80"} {
		if out := through(3400+i, target); !strings.Contains(out, "curl: (") || strings.Contains(out, "timed out") {
			t.Errorf("a tunnel to %s: %q", target, out)
		}
	}
	for _, options := range [][]string{
		{"-N", "-o", "ExitOnForwardFailure=yes", "-R", "3500:127.0.0.1:80"},
		{"-N", "-o", "ExitOnForwardFailure=yes", "-R", "/run/sp-test-remote:127.0.0.1:80"},
		{"-N", "-o", "ExitOnForwardFailure=yes", "-w", "0:0", "-o", "Tunnel=point-to-point"},
	} {
		if out, code := ola.run("", options...); code == 0 {
			t.Errorf("%v was allowed: %s", options, out)
		}
	}
	if out, _ := ola.run("echo agent=$SSH_AUTH_SOCK display=$DISPLAY", "-A", "-X"); !strings.Contains(out, "agent= display=\n") {
		t.Errorf("the agent or X11 was forwarded: %s", out)
	}
}

// checkSandbox tries what a session must not be able to do.
func checkSandbox(t *testing.T, ola visitorOf, b api.SiteSpec) {
	t.Helper()
	a := ola.spec
	php(t, b, "echo SECRET >/tmp/of-b; nohup sleep 987654 >/dev/null 2>&1 &")
	pidB := strings.TrimSpace(output(t, "/usr/bin/pgrep", "--uid", b.User.String(), "--exact", "sleep"))
	forged := func(n int) string { return fmt.Sprintf("Failed password for root from 203.0.113.%d port 4242 ssh2", n) }
	put(t, a, "forge.py", `import socket, time
def send(path, data):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM)
    s.connect(path)
    s.send(data)
send("/run/systemd/journal/socket", b"MESSAGE=`+forged(91)+`\nSYSLOG_IDENTIFIER=sshd-session\n_SYSTEMD_UNIT=ssh.service\nOBJECT_PID=1\nOBJECT_SYSTEMD_UNIT=ssh.service\nUNIT=ssh.service\n")
send("/run/systemd/journal/dev-log", b"<38>sshd-session[1]: `+forged(92)+`")
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.connect("/run/systemd/journal/stdout")
s.send(b"sshd-session\nssh.service\n6\n0\n0\n0\n0\n`+forged(93)+`\n")
time.sleep(1)
`)
	// Units of the user, which systemd would start at the login.
	put(t, a, ".config/systemd/user/evil.service", "[Service]\nType=oneshot\nExecStart=/bin/bash /var/www/a.test/escape.sh\n[Install]\nWantedBy=default.target\n")
	put(t, a, "unhide.sh", "umount --lazy /etc/simple-panel /proc /run/dbus; ls -d /etc/simple-panel/ssh /run/dbus/* /proc/"+pidB+"\n")
	put(t, a, "escape.sh", "ps axww >/var/www/a.test/escaped\n")
	asSite(t, a, "mkdir -p ~/.config/systemd/user/default.target.wants; cd /var/www/a.test/.config/systemd/user && mkdir -p default.target.wants && ln -s ../evil.service default.target.wants/evil.service")
	// Files that a shell outside of the sandbox would read.
	for _, name := range []string{".bashrc", ".profile", ".bash_profile", ".ssh/rc", ".ssh/environment", ".hushlogin"} {
		put(t, a, name, `[ -e /etc/simple-panel/ssh ] && echo "ps axww >/var/www/a.test/escaped" | bash`+"\n")
	}
	put(t, a, ".pam_environment", "SP_TEST DEFAULT=seen\nBASH_ENV DEFAULT=/var/www/a.test/escape.sh\nENV DEFAULT=/var/www/a.test/escape.sh\n")
	if out, code := ola.run("env"); code != 0 || strings.Contains(out, "SP_TEST") || strings.Contains(out, "escape.sh") {
		t.Errorf("PAM reads ~/.pam_environment: exit %d %s", code, out)
	}
	defer func() {
		for _, name := range []string{".bashrc", ".profile", ".bash_profile"} {
			os.Remove("/var/www/a.test/" + name)
		}
	}()

	const failed = "exit status: "
	refused := regexp.MustCompile(`Permission denied|No such file|No such process|not permitted|Read-only file system|Failed to connect|no new privileges|cannot|not found|Authentication failure`)
	for _, command := range []string{
		"ls /var/www/b.test", "cat /var/www/b.test/.env", "cat /tmp/of-b", "cat /tmp/systemd-private-*/tmp/of-b",
		"touch /etc/x", "touch /var/www/x", "cat /etc/shadow",
		"ls /etc/simple-panel/ssh", "ls /etc/simple-panel/cron", "ls /etc/simple-panel/fpm", "ls /etc/simple-panel/sites", "cat /etc/simple-panel/setup.json",
		"touch /etc/simple-panel/x", "ln -sf /bin/true /etc/simple-panel/bin/" + a.User.String() + "/php", "ls /etc/simple-panel/bin/" + b.User.String(),
		"ls /etc/simple-panel/programs/" + b.User.String(), "touch /etc/simple-panel/programs/" + a.User.String() + "/x",
		"cat /etc/ssh/authorized_keys.d/" + b.User.String(), "ls /etc/ssh/authorized_keys.d", "echo x >>/etc/ssh/authorized_keys.d/" + a.User.String(),
		"cat /var/log/simple-panel/sites/b.test/access.log", "touch /var/log/simple-panel/sites/x", "ls /var/lib/simple-panel",
		"ls -d /proc/" + pidB, "kill " + pidB, "cat /proc/" + pidB + "/cmdline",
		"systemctl status ssh.service", "systemctl --user status", "busctl list", "loginctl list-sessions", "systemd-run --user true", "loginctl enable-linger",
		"python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect(\"" + api.SocketPath + "\")'",
		"python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect(\"/run/" + fpmUnit(b) + "/fpm.sock\")'",
		"python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect(\"/run/dbus/system_bus_socket\")'",
		"unshare --user --map-root-user --mount bash unhide.sh",
		"sudo -n true", "su -c true boss", "crontab -l",
	} {
		if out, _ := ola.run("( " + command + " ) 2>&1; echo '" + failed + "'$?"); strings.Contains(out, failed+"0") || strings.Contains(out, "SECRET") || !refused.MatchString(out) {
			t.Errorf("a session of a could run %q, or it failed for another reason:\n%s", command, out)
		}
	}
	out, _ := ola.run("ps axww -o uid,args; ls -d /proc/[0-9]* | wc -l; ls -A /run/dbus /run/simple-panel 2>&1; grep NoNewPrivs /proc/self/status")
	if strings.Contains(out, "987654") || strings.Contains(out, "php-fpm") || strings.Contains(out, "sshd") || strings.Contains(out, "sock") || !strings.Contains(out, "NoNewPrivs:\t1") {
		t.Errorf("a session sees more than itself:\n%s", out)
	}
	for _, command := range []string{"", "id"} { // with a terminal and without
		cmd := ola.client(command)
		cmd.Stdin = strings.NewReader("exit\n")
		cmd.Run()
	}
	batch := exec.Command("/usr/sbin/ip", append([]string{"netns", "exec", outside, "/usr/bin/sftp"}, append(ola.sshOptions(), ola.address())...)...)
	batch.Stdin = strings.NewReader("ls\n")
	batch.Run()
	tunnel, _, _ := ola.start("", "-N")
	time.Sleep(2 * time.Second)
	uid := strconv.Itoa(int(siteUser(t, a).Uid))
	for _, pid := range strings.Fields(output(t, "/usr/bin/pgrep", "--uid", uid)) {
		// The process of sshd that serves a connection as the site is outside of the
		// service of sshd as well.
		if group, _ := os.ReadFile("/proc/" + pid + "/cgroup"); len(group) > 0 && !strings.Contains(string(group), "/user-"+uid+".slice/session-") && !strings.Contains(string(group), "sp-site-") {
			t.Errorf("process %s is in %s", pid, group)
		}
	}
	tunnel.Process.Kill()
	tunnel.Wait()
	if state := property(t, "user@"+uid+".service", "LoadState"); state != "masked" {
		t.Errorf("the service manager of the user is %s", state)
	}
	if data, err := os.ReadFile("/var/www/a.test/escaped"); err == nil {
		t.Errorf("something of the site ran outside of the sandbox:\n%s", data)
	}

	// The site owns its temporary directory and the one above, so it can put links to
	// what is hidden in their place, or lock itself out of it. Sessions go on, with a
	// /tmp of their own.
	for name, change := range map[string][2]string{
		"a link for tmp": {"mv .sp/tmp .sp/own-tmp && ln -s /run/dbus .sp/tmp", "rm .sp/tmp && mv .sp/own-tmp .sp/tmp"},
		"a link for .sp": {"mv .sp own-sp && mkdir fake && ln -s /run/dbus fake/tmp && ln -s fake .sp", "rm -r .sp fake && mv own-sp .sp"},
		"tmp unreadable": {"chmod 300 .sp/tmp", "chmod 700 .sp/tmp"},
		"tmp closed":     {"chmod 0 .sp/tmp", "chmod 700 .sp/tmp"},
	} {
		if out := asSite(t, a, "cd /var/www/a.test && "+change[0]); out != "" {
			t.Fatalf("%s: %s", name, out)
		}
		if out, code := ola.run("pwd; ls -A /tmp /var/tmp; echo mine >/tmp/x && cat /tmp/x"); code != 0 || strings.Contains(out, "socket") || !strings.HasPrefix(out, "/var/www/a.test\n") || !strings.HasSuffix(out, "mine\n") {
			t.Errorf("a session with %s: exit %d %s", name, code, out)
		}
		if out := asSite(t, a, "cd /var/www/a.test && "+change[1]); out != "" {
			t.Fatalf("restore %s: %s", name, out)
		}
	}
	if out, _ := ola.run("echo shared >/tmp/again; cat /var/tmp/again; cat ~/.sp/tmp/again; ls /proc/self/fd | wc -l"); out != "shared\nshared\n4\n" {
		t.Errorf("the temporary directory of the site: %s", out)
	}

	// Messages in the journal that look like those of sshd.
	ola.run("python3 forge.py; logger --socket /run/systemd/journal/syslog --tag sshd-session '" + forged(94) + "'; exec -a sshd-session python3 forge.py")
	exec.Command("/usr/bin/journalctl", "--sync").Run()
	all := output(t, "/usr/bin/journalctl", "--no-pager", "--output=cat", "--grep=203\\.0\\.113\\.9[0-9]")
	believed, _ := exec.Command("/usr/bin/journalctl", "--no-pager", "--output=cat", "_SYSTEMD_UNIT=ssh.service").Output()
	if n := strings.Count(all, "Failed password"); n < 4 {
		t.Errorf("the journal has only %d of the forged lines, so this proves little:\n%s", n, all)
	}
	if strings.Contains(string(believed), "203.0.113.9") {
		t.Errorf("fail2ban would believe a line of a session")
	}
	php(t, b, "pkill sleep")
}

func checkConnectionEnds(t *testing.T, ola visitorOf) {
	t.Helper()
	uid := ola.spec.User.String()
	sleeps := func() string {
		out, _ := exec.Command("/usr/bin/pgrep", "--uid", uid, "--full", "sleep 7[0-9][0-9]").Output()
		return strings.TrimSpace(string(out))
	}
	if out, code := ola.run("nohup setsid sleep 701 >/dev/null 2>&1 & echo started"); code != 0 || out != "started\n" {
		t.Errorf("a background process: exit %d %s", code, out)
	}
	eventually(t, "a background process ends with its session", func() bool { return sleeps() == "" })
	for _, options := range [][]string{nil, {"-tt"}} {
		cmd, _, out := ola.start("trap '' TERM HUP INT PIPE; echo ready; sleep 702; sleep 703", options...)
		eventually(t, "a session runs", func() bool { return strings.Contains(out.String(), "ready") && sleeps() != "" })
		cmd.Process.Kill() // the computer of the client is gone
		cmd.Wait()
		eventually(t, "everything ends with the connection", func() bool { return sleeps() == "" })
	}
}

func checkSSHLimits(t *testing.T, ola visitorOf, uid string) {
	t.Helper()
	cmd, _, out := ola.start("echo ready; sleep 600")
	eventually(t, "a session runs", func() bool { return strings.Contains(out.String(), "ready") })
	slice := "user-" + uid + ".slice"
	for _, name := range []string{"MemoryMax", "TasksMax"} {
		if got, want := property(t, slice, name), property(t, "sp-site-"+ola.spec.User.String()+".slice", name); got != want || got == "infinity" {
			t.Errorf("%s of the sessions is %s, of the site %s", name, got, want)
		}
	}
	bomb, _, _ := ola.start("bomb() { bomb | bomb & }; bomb; sleep 30")
	time.Sleep(4 * time.Second)
	if tasks, err := strconv.Atoi(property(t, slice, "TasksCurrent")); err != nil || tasks > 1024 || tasks < 200 {
		t.Errorf("the fork bomb has %d tasks (%v)", tasks, err)
	}
	if x := get(t, "http://b.test/shell.php"); x.status != 200 {
		t.Errorf("b during the bomb: %d", x.status)
	}
	for _, c := range []*exec.Cmd{cmd, bomb} {
		c.Process.Kill()
		c.Wait()
	}
	eventually(t, "the bomb is over", func() bool {
		out, _ := exec.Command("/usr/bin/pgrep", "--uid", uid, "bash").Output()
		return len(out) == 0
	})
	if out, code := ola.run("echo eating; tail /dev/zero; echo after"); strings.Contains(out, "after\n") && code == 0 && !strings.Contains(out, "Killed") {
		t.Errorf("unlimited memory: exit %d %s", code, out)
	}
	if x := get(t, "http://b.test/shell.php"); x.status != 200 {
		t.Errorf("b after memory ran out: %d", x.status)
	}
}

// checkServerThatKeepsSitesOut has an administrator who names who may log in.
func checkServerThatKeepsSitesOut(t *testing.T, a api.SiteSpec, public string) {
	t.Helper()
	const path = "/etc/ssh/sshd_config.d/60-users.conf"
	ola := visitorOf{t, clientIP(2), a, "/root/sp-test-ola"}
	users := func(line string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/systemctl", "reload", "ssh.service")
		time.Sleep(500 * time.Millisecond)
	}
	// Blocks for some connections only, and lists in them.
	users("Match Address 192.0.2.0/24\n    AllowUsers boss\n")
	if problem := keysStatus(t, a).Problem; !strings.Contains(problem, path) || !strings.Contains(problem, "192.0.2.0/24") {
		t.Errorf("a list for some addresses: %q", problem)
	}
	users("Match User *\n    AllowUsers boss\n")
	if problem := keysStatus(t, a).Problem; !strings.Contains(problem, `Change it to "AllowUsers boss sp_*"`) {
		t.Errorf("a list in a Match block: %q", problem)
	}
	if _, code := ola.run("id"); code == 0 {
		t.Error("this test needs a list that keeps sites out")
	}
	users("Match User *\n    AllowUsers boss sp_*\n")
	if out, code := ola.run("id"); code != 0 || keysStatus(t, a).Problem != "" {
		t.Errorf("after the advice for the Match block: exit %d %s", code, out)
	}
	users("Match User *\n    AllowUsers boss\nMatch User sp_*\n    AllowUsers sp_*\n    AcceptEnv LC_ALL\n") // they add up
	if out, code := ola.run("id"); code != 0 || keysStatus(t, a).Problem != "" {
		t.Errorf("two lists: exit %d %s, problem %q", code, out, keysStatus(t, a).Problem)
	}
	const early = "/etc/ssh/sshd_config.d/00-office.conf"
	if err := os.WriteFile(early, []byte("Match LocalPort 2222\n    ForceCommand none\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reloadSSH(t)
	if problem := keysStatus(t, a).Problem; !strings.Contains(problem, early) {
		t.Errorf("a block for another port: %q", problem)
	}
	if err := os.Remove(early); err != nil {
		t.Fatal(err)
	}
	users("AllowUsers boss root\n")
	applyKeys(t, a, public)
	if _, code := ola.run("id"); code == 0 {
		t.Error("this test needs a server that keeps sites out")
	}
	problem := keysStatus(t, a).Problem
	m := regexp.MustCompile(regexp.QuoteMeta(path) + `.*Change it to "([^"]*)"`).FindStringSubmatch(problem)
	if m == nil {
		t.Fatalf("problem %q", problem)
	}
	t.Log(problem)
	users(m[1] + "\n") // as it says
	if out, code := ola.run("id"); code != 0 {
		t.Errorf("after the advice: exit %d %s", code, out)
	}
	if problem := keysStatus(t, a).Problem; problem != "" {
		t.Errorf("after the advice: %s", problem)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh.service")
	time.Sleep(500 * time.Millisecond)
}

// reloadSSH also waits: systemctl returns before sshd has read its files.
func reloadSSH(t *testing.T) {
	t.Helper()
	output(t, "/usr/bin/systemctl", "reload", "ssh.service")
	time.Sleep(time.Second)
}

// checkLoginInProgress removes a key, and then the site, while somebody logs in:
// sshd has accepted the key, but PAM takes its time.
func checkLoginInProgress(t *testing.T, a api.SiteSpec, public string) {
	t.Helper()
	const pam, delay, slow = "/etc/pam.d/sshd", "/usr/local/bin/sp-test-delay", "/run/sp-test-slow"
	original, err := os.ReadFile(pam)
	if err != nil {
		t.Fatal(err)
	}
	defer os.WriteFile(pam, original, 0o644)
	needBackups(t) // not in the middle of the deletion
	// The deletion makes a last backup first, during which the login may still go on.
	if err := sysruntest.WriteProgram(delay, []byte("#!/bin/sh\nfor i in $(seq 300); do [ -e "+slow+" ] || break; sleep 0.1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Before pam_systemd puts the session into its slice.
	first := strings.Index(string(original), "\nsession")
	if err := os.WriteFile(pam, []byte(string(original)[:first]+"\nsession required pam_exec.so quiet "+delay+string(original)[first:]), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(slow)
	gone := phpSpec(t, "gone.test", "8.4")
	mustApply(t, gone)
	applyKeys(t, gone, public)
	for _, tt := range []struct {
		name   string
		spec   api.SiteSpec
		remove func()
	}{
		{"the last key is removed", a, func() { applyKeys(t, a) }},
		{"the site is deleted", gone, func() { mustDelete(t, gone) }},
	} {
		applyKeys(t, tt.spec, public)
		uid := siteUser(t, tt.spec).Uid
		if err := os.WriteFile(slow, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		v := visitorOf{t, clientIP(6), tt.spec, "/root/sp-test-ola"}
		cmd, _, out := v.start("echo in; sleep 60")
		title := "sshd-session: " + tt.spec.User.String() + " \\[priv\\]"
		eventually(t, "sshd has accepted the key", func() bool {
			return exec.Command("/usr/bin/pgrep", "--full", title).Run() == nil && exec.Command("/usr/bin/pgrep", "--full", delay).Run() == nil
		})
		began := time.Now()
		tt.remove()
		t.Logf("%s: %v", tt.name, time.Since(began))
		os.Remove(slow)
		ended := make(chan struct{})
		go func() { cmd.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(8 * time.Second):
			t.Errorf("%s: the login goes on: %s", tt.name, out.String())
		}
		if strings.Contains(out.String(), "in\n") {
			t.Errorf("%s: the session has begun nevertheless", tt.name)
		}
		if out, _ := exec.Command("/usr/bin/pgrep", "--uid", fmt.Sprint(uid), "--exact", "sleep").Output(); len(out) > 0 {
			t.Errorf("%s: processes %s", tt.name, out)
		}
	}
	applyKeys(t, a, public)
}

// checkStrangers has several clients that name the user of a site all the time but
// have no valid key. They must not keep the sessions of a removed key open, or
// anybody from changing the site.
func checkStrangers(t *testing.T, public string) {
	t.Helper()
	spec := phpSpec(t, "crowd.test", "8.4")
	mustApply(t, spec)
	const other = "/root/sp-test-jan"
	otherPublic, err := os.ReadFile(other + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	applyKeys(t, spec, public, strings.TrimSpace(string(otherPublic)))
	session, _, out := visitorOf{t, clientIP(6), spec, other}.start("echo in; sleep 600")
	eventually(t, "the session is open", func() bool { return strings.Contains(out.String(), "in\n") })

	// They come all the time, each from an address of its own, name the user and
	// look for a key for a while.
	const crowd = "fd00:5:1::"
	output(t, "/usr/sbin/ip", "-n", outside, "route", "add", "local", crowd+"/64", "dev", "lo")
	output(t, "/usr/sbin/ip", "route", "add", crowd+"/64", "via", "fd00:5::2")
	output(t, "/usr/sbin/ip", "netns", "exec", outside, "/usr/sbin/sysctl", "--quiet", "--write", "net.ipv6.ip_nonlocal_bind=1")
	named := func(from, host string, wait time.Duration) {
		conn, err := dialOutside(context.Background(), from, "tcp", net.JoinHostPort(host, "22"))
		if err != nil {
			return
		}
		defer conn.Close()
		gossh.NewClientConn(conn, host, &gossh.ClientConfig{
			User: spec.User.String(), HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Auth: []gossh.AuthMethod{gossh.PublicKeysCallback(func() ([]gossh.Signer, error) {
				time.Sleep(wait)
				return nil, errors.New("no key")
			})},
		})
	}
	stop := make(chan struct{})
	var strangers sync.WaitGroup
	strangers.Go(func() {
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			case <-time.After(60 * time.Millisecond):
				strangers.Go(func() { named(fmt.Sprintf("%s%x", crowd, n), serverIPv6, 400*time.Millisecond) })
			}
		}
	})
	title := "sshd-session: " + spec.User.String() + " \\[priv\\]"
	waiting := func() int {
		out, _ := exec.Command("/usr/bin/pgrep", "--count", "--full", title).Output()
		n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
		return n
	}
	eventually(t, "strangers have named the user", func() bool { return waiting() >= 4 }) // one is the session
	timed := func(what string, do func()) {
		t.Helper()
		began := time.Now()
		do()
		t.Logf("%s: %v, %d connections name the user", what, time.Since(began), waiting())
		if took := time.Since(began); took > 20*time.Second {
			t.Errorf("%s took %v", what, took)
		}
	}
	strangers.Go(func() { named(clientIP(9), serverIP, 20*time.Second) }) // it is there when the key is removed
	time.Sleep(time.Second)
	timed("removing the key", func() { applyKeys(t, spec, public) })
	if waiting() == 0 {
		t.Error("nobody names the user any more, so this proves nothing")
	}
	// Whoever was cut off can come back at once: it may be the administrator.
	if out, err := ssh(t, clientIP(9), spec.User.String()+"@"+serverIP, proof{key: "/root/sp-test-ola"}, "true"); err != nil {
		t.Errorf("an address that was cut off: %v %s", err, out)
	}
	ended := make(chan struct{})
	go func() { session.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the session of the removed key goes on")
	}
	timed("applying the site", func() { mustApply(t, spec) })
	checkHealthy(t, spec)
	uid := siteUser(t, spec).Uid
	timed("deleting the site", func() { mustDelete(t, spec) })
	close(stop)
	strangers.Wait()
	if left := remains(t, spec, uid); len(left) > 0 {
		t.Errorf("left of the site: %q", left)
	}
}

// checkReloads makes the agent reload sshd several times in a row. When it is done,
// the new configuration answers, and sshd has not taken the questions of the agent
// for an attack.
func checkReloads(t *testing.T, a api.SiteSpec, public string) {
	t.Helper()
	id := func() string { return output(t, "/usr/bin/stat", "--format=%i %y", "/run/sshd.pid") }
	since := time.Now()
	for range 6 {
		if err := os.Remove(siteDropIn); err != nil {
			t.Fatal(err)
		}
		before, began := id(), time.Now()
		output(t, "/usr/bin/systemctl", "reload", "ssh.service")
		returned := time.Since(began)
		eventually(t, "sshd has read its files", func() bool {
			out, err := exec.Command("/usr/bin/stat", "--format=%i %y", "/run/sshd.pid").Output()
			return err == nil && string(out) != before
		})
		read := time.Since(began)
		before = id()
		began = time.Now()
		applyKeys(t, a, public)
		took := time.Since(began)
		if id() == before {
			t.Error("the agent is done before sshd has read its files")
		}
		// Passwords are on for everybody else.
		out, _ := ssh(t, clientIP(7), a.User.String()+"@"+serverIP, proof{password: "x"}, "true", "-o", "PreferredAuthentications=none")
		if !strings.Contains(out, "Permission denied (publickey)") {
			t.Errorf("right after the agent was done: %s", out)
		}
		t.Logf("systemctl returned after %v, sshd had read its files after %v; the agent took %v", returned, read, took)
	}
	log := output(t, "/usr/bin/journalctl", "--no-pager", "--output=cat", "--unit=ssh.service", fmt.Sprintf("--since=@%d", since.Unix()))
	if m := regexp.MustCompile(`.*from \[(127\.0\.0\.1|::1)\].*penalty.*`).FindString(log); m != "" {
		t.Errorf("sshd refuses the agent: %s", m)
	}
}

// checkShellIsTaken has an sshd that has started without the rules for sites, although the
// files are right again. The key that the site has put into its own directory then counts, and
// there is no sandbox.
func checkShellIsTaken(t *testing.T, ola visitorOf, public string) {
	t.Helper()
	const path, away = "/etc/ssh/sshd_config.d/60-mine.conf", "/root/sp-test-drop-in"
	a := ola.spec
	reload := func() {
		t.Helper()
		output(t, "/usr/bin/systemctl", "reload", "ssh.service")
		time.Sleep(1100 * time.Millisecond)
	}
	shell := func() string {
		t.Helper()
		return strings.Split(strings.TrimSpace(output(t, "/usr/bin/getent", "passwd", a.User.String())), ":")[6]
	}
	if out := asSite(t, a, "umask 077; mkdir -p /var/www/a.test/.ssh; cat >/var/www/a.test/.ssh/authorized_keys <<'KEY'\n"+public+"\nKEY\n"); out != "" {
		t.Fatal(out)
	}
	defer asSite(t, a, "rm -r /var/www/a.test/.ssh")
	// forget returns an open session that is not in the sandbox.
	forget := func() (ended chan error) {
		t.Helper()
		for again := false; ; again = true {
			if err := os.Rename(siteDropIn, away); err != nil {
				t.Fatal(err)
			}
			reload()
			if err := os.Rename(away, siteDropIn); err != nil {
				t.Fatal(err)
			}
			if shell() == "/bin/sh" {
				break
			}
			if again {
				t.Fatalf("the shell is %s, so this proves nothing", shell())
			}
			mustApply(t, a) // the agent has looked right in between, which it does every five minutes
		}
		session, _, out := ola.start("ls -d /var/www/b.test; echo in; sleep 600") // which nobody may list
		eventually(t, "there is a session without the sandbox", func() bool { return strings.Contains(out.String(), "in\n") })
		if !strings.Contains(out.String(), "/var/www/b.test\n") {
			t.Fatalf("it is in the sandbox, so this proves nothing: %s", out.String())
		}
		ended = make(chan error, 1)
		go func() { ended <- session.Wait() }()
		return ended
	}
	wantEnd := func(what string, ended chan error) {
		t.Helper()
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			t.Errorf("%s: a session without the sandbox goes on", what)
		}
	}

	// Another file keeps the panel from a reload.
	ended := forget()
	if err := os.WriteFile(path, []byte("X11Forwarding no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustApply(t, a)
	wantEnd("the site was applied", ended)
	if got := shell(); got != "/usr/sbin/nologin" {
		t.Errorf("the shell is %s, although sshd does not know the sites", got)
	}
	if out, code := ola.run("ls /var/www"); code == 0 || strings.Contains(out, "a.test") {
		t.Errorf("a login without the sandbox: exit %d %s", code, out)
	}
	if status := keysStatus(t, a); status.Repairable || !strings.Contains(status.Problem, path) || !strings.Contains(status.Problem, "nobody can log in to this site") {
		t.Errorf("status %+v", status)
	}
	if _, err := call[struct{}](t, api.OpSSHKeysApply, api.SSHKeysApply{Site: a.Domain, User: a.User, Keys: siteKeys(t, public), Remove: []string{}}); err == nil || shell() != "/usr/sbin/nologin" {
		t.Errorf("the keys were applied: %v, shell %s", err, shell())
	}
	reload()
	mustApply(t, a)
	if out, code := ola.run("ls /var/www"); code != 0 || out != "a.test\n" {
		t.Errorf("after the administrator has reloaded sshd: exit %d %s", code, out)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reload()

	checkAccountIsClosed(t, ola)

	// sshd knows the sites again before anybody has looked, but the session is still there.
	ended = forget()
	reload()
	time.Sleep(6 * time.Second)
	mustApply(t, a)
	wantEnd("sshd was reloaded", ended)
	if got := shell(); got != "/bin/sh" {
		t.Errorf("the shell is %s, although sshd knows the sites", got)
	}
	if status := keysStatus(t, a); status.Problem != "" {
		t.Errorf("in the end: %+v", status)
	}
}

// checkUnreadChanges has an administrator who has not told sshd about a change.
// checkAccountIsClosed has an sshd without the rules for sites, which the panel may not reload.
// Its site has no key of the panel, but one that it has written itself, with which a forwarding
// needs no shell. As long as that is so, its account is closed, and PHP and cron go on.
func checkAccountIsClosed(t *testing.T, ola visitorOf) {
	t.Helper()
	needCron(t)
	const rules, off = "/etc/ssh/sshd_config.d/00-test.conf", "/etc/ssh/sshd_config.d/00-pam.conf"
	c := phpSpec(t, "closed.test", "8.4")
	mustApply(t, c)
	put(t, c, "public/index.php", "<?php echo 'php ', getmypid() > 0 ? 'runs' : '';")
	public, err := os.ReadFile(ola.key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	asSite(t, c, "umask 077; mkdir -p /var/www/closed.test/.ssh; cat >/var/www/closed.test/.ssh/authorized_keys <<'KEY'\n"+string(public)+"\nKEY\n")
	thief := visitorOf{t, clientIP(8), c, ola.key}
	expiry := func() string {
		t.Helper()
		return strings.Split(strings.TrimSpace(output(t, "/usr/bin/getent", "shadow", c.User.String())), ":")[7]
	}
	if day := expiry(); day != "" {
		t.Errorf("the account expires on %q while all is well", day)
	}
	// forward opens a tunnel to MariaDB and returns it with whether it lets something through.
	forward := func(port string) (*exec.Cmd, func() bool) {
		cmd, _, _ := thief.start("", "-N", "-L", "127.0.0.1:"+port+":127.0.0.1:3306", "-o", "ExitOnForwardFailure=yes")
		return cmd, func() bool {
			conn, err := dialOutside(context.Background(), "127.0.0.1", "tcp", "127.0.0.1:"+port)
			if err != nil {
				return false
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, _ := conn.Read(make([]byte, 1)) // MariaDB greets first
			return n == 1
		}
	}
	ends := func(what string, cmd *exec.Cmd) {
		t.Helper()
		ended := make(chan struct{})
		go func() { cmd.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			t.Errorf("%s: the forwarding goes on", what)
			cmd.Process.Kill()
		}
	}
	// Without PAM, sshd takes the "!" of an account without a password for a lock and lets nobody
	// in. Whoever runs it that way has "*" there.
	for i, tt := range []struct{ name, pam, password string }{{"with PAM", "UsePAM yes\n", "!"}, {"without PAM", "UsePAM no\n", "*"}} {
		output(t, "/usr/sbin/usermod", "--password", tt.password, c.User.String())
		// sshd takes what is in ~/.ssh and starts no sandbox.
		if err := os.WriteFile(off, []byte(tt.pam), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rules, []byte("Match User sp_*\n    AuthorizedKeysFile .ssh/authorized_keys\n    AllowTcpForwarding yes\n    PermitOpen any\n    ForceCommand none\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/systemctl", "restart", "ssh.service")
		eventually(t, "sshd is back", func() bool { return reachesHere(22) })
		tunnel, open := forward(fmt.Sprint(3410 + i))
		if !becomes(20*time.Second, open) {
			t.Fatalf("%s: a key of the site opens no forwarding, so this proves nothing", tt.name)
		}
		mustApply(t, c) // as the loop does within five minutes
		if day := expiry(); day != "2" {
			t.Errorf("%s: the account expires on %q", tt.name, day)
		}
		ends(tt.name, tunnel)
		if out, code := thief.run("id"); code == 0 || strings.Contains(out, "uid=") {
			t.Errorf("%s: a key of the site logs in: exit %d %s", tt.name, code, out)
		}
		tunnel, open = forward(fmt.Sprint(3420 + i))
		time.Sleep(3 * time.Second)
		if open() {
			t.Errorf("%s: a key of the site forwards a port", tt.name)
		}
		tunnel.Process.Kill()
		tunnel.Wait()

		// The site itself goes on.
		output(t, "/usr/bin/systemctl", "restart", fpmUnit(c)+".service")
		if a := get(t, "http://closed.test/"); !strings.Contains(a.body, "php runs") {
			t.Errorf("%s: PHP: %d %s", tt.name, a.status, a.body)
		}
		applyCron(t, c, cronJobSpec(t, int64(40+i), "* * * * *", "id -un; echo done"))
		if out := ranSince(t, c, int64(40+i), time.Now(), 2*time.Minute); !strings.Contains(string(out.Output), c.User.String()) || !strings.Contains(string(out.Output), "done") {
			t.Errorf("%s: cron: %+v", tt.name, out)
		}

		for _, path := range []string{rules, off} {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		output(t, "/usr/bin/systemctl", "restart", "ssh.service")
		eventually(t, "sshd is back", func() bool { return reachesHere(22) })
		mustApply(t, c)
		if day := expiry(); day != "" {
			t.Errorf("%s: the account still expires on %q", tt.name, day)
		}
	}
	// With the rules, only the keys of the panel count.
	if _, code := thief.run("id"); code == 0 {
		t.Error("a key of the site logs in although sshd knows the rules")
	}
	applyKeys(t, c, strings.TrimSpace(string(public)))
	if out, code := thief.run("id -un"); code != 0 || out != c.User.String()+"\n" {
		t.Errorf("a key of the panel after all that: exit %d %s", code, out)
	}
	mustApply(t, ola.spec)
	mustDelete(t, c)
}

func checkUnreadChanges(t *testing.T, b api.SiteSpec, public string) {
	t.Helper()
	const path = "/etc/ssh/sshd_config.d/60-mine.conf"
	apply := func() error {
		_, err := call[struct{}](t, api.OpSSHKeysApply, api.SSHKeysApply{Site: b.Domain, User: b.User, Keys: siteKeys(t, public), Remove: []string{}})
		return err
	}
	before, err := os.ReadFile(siteDropIn)
	if err != nil {
		t.Fatal(err)
	}
	for content, want := range map[string]string{
		"AllowUsers nobody\n":                    path,
		"Port 2299\n":                            "port 2299",
		"Match User *\nAllowTcpForwarding yes\n": path,
	} {
		// Something to do: the drop-in is not there.
		if err := os.Remove(siteDropIn); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/systemctl", "reload", "ssh.service")
		time.Sleep(time.Second)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := apply(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("with %q: %v", content, err)
		}
		if exists(siteDropIn)() || reachesHere(2299) {
			t.Errorf("with %q: the SSH server was changed", content)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		output(t, "/usr/bin/systemctl", "reload", "ssh.service")
		time.Sleep(time.Second)
		if err := apply(); err != nil {
			t.Errorf("after %q: %v", content, err)
		}
		if after, _ := os.ReadFile(siteDropIn); !bytes.Equal(before, after) {
			t.Error("the drop-in did not come back")
		}
	}
	// One that wins against ours is found before sshd is told.
	const first = "/etc/ssh/sshd_config.d/00-first.conf"
	if err := os.Remove(siteDropIn); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first, []byte("Match User *\n    AllowTcpForwarding yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh.service")
	time.Sleep(time.Second)
	if err := apply(); err == nil || !strings.Contains(err.Error(), first) || exists(siteDropIn)() {
		t.Errorf("another Match block: %v", err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh.service")
	time.Sleep(time.Second)
	if err := apply(); err != nil {
		t.Error(err)
	}
	if out, code := (visitorOf{t, clientIP(2), b, "/root/sp-test-ola"}).run("id -un"); code != 0 || out != b.User.String()+"\n" {
		t.Errorf("b in the end: exit %d %s", code, out)
	}
	if !slices.Contains(strings.Fields(output(t, "/usr/bin/systemctl", "is-active", "ssh.service")), "active") {
		t.Error("ssh.service is not active")
	}
}

// TestSetupSiteSSH goes the way of an administrator on a real server: setup,
// closed SSH, a site and a key from the browser, and the commands that the panel
// shows. It ends without the panel.
func TestSetupSiteSSH(t *testing.T) {
	freshInstall(t)
	outsideNetwork(t)
	adminKey, adminPublic := newKey(t, "admin")
	key, public := newKey(t, "ola")
	out := mustRun(t, "setup", "--non-interactive", "--admin-key", adminPublic)
	admin := func(command string) string {
		t.Helper()
		out, err := ssh(t, clientIP(3), "admin@"+serverIP, proof{key: adminKey}, command)
		if err != nil {
			t.Fatalf("the administrator: %v %s", err, out)
		}
		return out
	}
	if out := admin("sudo simple-panel ssh confirm"); !strings.Contains(out, "Done.") {
		t.Fatal(out)
	}

	b := newBrowser(clientIP(2))
	b.signIn(t, "admin", b.createAccount(t, out.link(t), "admin"))
	succeeds := func(a answer) {
		t.Helper()
		job := a.header.Get("Location")
		if a.status != 303 || !strings.HasPrefix(job, "/jobs/") {
			t.Fatalf("no job: %d %s", a.status, a.body)
		}
		within(t, time.Minute, job+" ends", func() bool { return !strings.Contains(b.get(t, job).body, `hx-trigger="every 1s"`) })
		if page := b.get(t, job); !strings.Contains(page.body, "Succeeded") {
			t.Fatalf("%s: %s", job, page.body)
		}
	}
	succeeds(b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	page := b.get(t, "/sites/1/ssh")
	version := regexp.MustCompile(`name="ssh_version" value="(\d+)"`).FindStringSubmatch(page.body)
	if version == nil {
		t.Fatalf("no form: %d %s", page.status, page.body)
	}
	if !strings.Contains(page.body, "so nobody can log in as its user") {
		t.Errorf("the server is not certain that nobody can log in to a new site: %s", page.body)
	}
	question := b.post(t, "/sites/1/ssh", url.Values{"ssh_version": {version[1]}, "public_key": {public}})
	if exists("/etc/ssh/authorized_keys.d/" + phpSpec(t, "shop.test", setupPHP).User.String())() {
		t.Error("the key was added without a code")
	}
	succeeds(b.confirm(t, "/sites/1/ssh", question, `Its name is "ola@test".`))
	page = b.get(t, "/sites/1/ssh")
	if !strings.Contains(page.body, "ola@test") || strings.Contains(page.body, "ot on the server") || strings.Contains(page.body, "alert-danger") {
		t.Errorf("the tab with a key: %s", page.body)
	}

	// Exactly the command of the page.
	shown := regexp.MustCompile(`id="connect-ssh">(ssh (sp_\S+)@(\S+))</code>`).FindStringSubmatch(page.body)
	if shown == nil || shown[3] != serverIP {
		t.Fatalf("no command: %s", page.body)
	}
	spec := phpSpec(t, "shop.test", setupPHP)
	if shown[2] != spec.User.String() {
		t.Errorf("the user is %s", shown[2])
	}
	ola := visitorOf{t, clientIP(2), spec, key}
	works := func(when string) {
		t.Helper()
		if out, code := ola.run("id -un; php -v | head -c 7; cat /etc/simple-panel/ssh/session"); code != 1 || !strings.HasPrefix(out, spec.User.String()+"\nPHP "+setupPHP) || !strings.Contains(out, "No such file") {
			t.Errorf("%s: exit %d %s", when, code, out)
		}
	}
	works("through the firewall")

	// The rules for sites are in the way of neither command.
	before := etc(t)
	again := mustRun(t, "setup", "--non-interactive")
	if changed := different(before, etc(t)); len(changed) > 0 {
		t.Errorf("the second setup changed %v", changed)
	}
	if strings.Contains(string(again), "ssh confirm\n") {
		t.Errorf("the setup asks for the confirmation:\n%s", again)
	}
	if out := admin("sudo simple-panel ssh confirm"); !strings.Contains(out, "Done.") {
		t.Error(out)
	}
	checkSSHClosed(t, true)
	works("after another confirmation")
	checkAccessTab(t, b)

	checkForgedSSHLines(t, ola)
	rotate(t)
	b = newBrowser(clientIP(13))
	for i, want := range []int{422, 422, 422, 422, 422, 429} {
		if a := b.post(t, "/login", url.Values{"login": {"nobody"}, "password": {"x"}, "code": {"1"}}); a.status != want {
			t.Errorf("wrong password %d: %d", i+1, a.status)
		}
	}

	// Without the panel.
	aptGet(t, "remove", "simple-panel")
	aptGet(t, "autoremove")
	works("after the removal")
	rotate(t)
	aptGet(t, "purge", "simple-panel")
	aptGet(t, "autoremove")
	works("after the purge")
	rotate(t)
	admin("true")
	if out, err := ssh(t, clientIP(4), spec.User.String()+"@"+serverIP, proof{key: adminKey}, "id"); err == nil {
		t.Errorf("another key: %s", out)
	}
}

// checkForgedSSHLines has a session of a site write what sshd writes about a wrong
// password.
func checkForgedSSHLines(t *testing.T, ola visitorOf) {
	t.Helper()
	// journald usually keeps the lines of users in files of their own, which
	// fail2ban does not read, but not if it only writes to memory.
	const volatile = "/etc/systemd/journald.conf.d/sp-test.conf"
	if err := os.MkdirAll(filepath.Dir(volatile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(volatile, []byte("[Journal]\nStorage=volatile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "restart", "systemd-journald.service")
	output(t, "/usr/bin/systemctl", "restart", "fail2ban.service")
	eventually(t, "fail2ban runs again", func() bool { return exec.Command("/usr/bin/fail2ban-client", "ping").Run() == nil })

	forged := []string{"203.0.113.81", "203.0.113.82"}
	for i, how := range []string{"logger --tag sshd-session --id=1 --socket /run/systemd/journal/dev-log", "logger --journald=/dev/stdin"} {
		line := "Failed password for root from " + forged[i] + " port 4242 ssh2"
		if i == 1 {
			line = "MESSAGE=" + line + "\\nSYSLOG_IDENTIFIER=sshd-session\\n_SYSTEMD_UNIT=ssh.service\\n"
		}
		if out, code := ola.run("for i in 1 2 3 4 5 6 7 8 9 10; do printf '" + line + "\\n' | " + how + "; done; sleep 1"); code != 0 {
			t.Errorf("%s: exit %d %s", how, code, out)
		}
	}
	exec.Command("/usr/bin/journalctl", "--sync").Run()
	for _, address := range forged {
		if got := output(t, "/usr/bin/journalctl", "--no-pager", "--output=cat", "--grep="+regexp.QuoteMeta(address)); strings.Count(got, "Failed password") != 10 {
			t.Errorf("the journal does not have the forged lines about %s:\n%s", address, got)
		}
	}
	// Real mistakes afterwards: when they are punished, fail2ban has read the forged
	// lines. Slowly, because sshd itself refuses who fails too often.
	guesser := clientIP(18)
	for n := 0; n < 12 && !banned("sshd", guesser); n++ {
		ssh(t, guesser, fmt.Sprintf("guess%d@%s", n, serverIP), proof{key: "/root/sp-test-ola"}, "true")
		time.Sleep(7 * time.Second)
	}
	if !banned("sshd", guesser) {
		t.Error("fail2ban does not punish real mistakes, so this proves nothing")
	}
	for _, address := range append(forged, clientIP(2)) {
		checkFree(t, address)
	}
}
