//go:build vm

package vm

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const usageUnit = "simple-panel-usage.service"

// used returns what the agent says that a site takes.
func used(t *testing.T, spec api.SiteSpec) api.SiteUse {
	t.Helper()
	usage, err := call[api.DiskUsage](t, api.OpDiskUsage, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(usage.Sites, func(s api.SiteUse) bool { return s.Domain == spec.Domain })
	if i < 0 {
		t.Fatalf("%s is missing in %+v", spec.Domain, usage)
	}
	return usage.Sites[i]
}

// du is what the usual program says, in bytes and in files.
func du(t *testing.T, path string) api.Amount {
	t.Helper()
	var all [2]int64
	for i, how := range []string{"--block-size=1", "--inodes"} {
		n, err := strconv.ParseInt(strings.Fields(output(t, "/usr/bin/du", "--summarize", how, path))[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		all[i] = n
	}
	return api.Amount{Bytes: all[0], Files: all[1]}
}

// filesIn is what the files right in a directory take.
func filesIn(t *testing.T, dir string) (all api.Amount) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		all.Bytes, all.Files = all.Bytes+info.Sys().(*syscall.Stat_t).Blocks*512, all.Files+1
	}
	return all
}

// lockSite holds the lock of a site as a backup does.
func lockSite(t *testing.T, spec api.SiteSpec) (release func()) {
	t.Helper()
	f, err := os.OpenFile("/run/simple-panel-site-"+spec.User.String()+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() { f.Close() }
}

func TestWhatSitesTakeOfTheDisk(t *testing.T) {
	webServer(t)
	a, b := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	mustApply(t, a)
	mustApply(t, b)
	name := parse(t, ident.ParseDBName, "shop")
	if _, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: a.Domain, Name: name, User: name}); err != nil {
		t.Fatal(err)
	}
	sql(t, "USE shop; CREATE TABLE shop.x (v LONGTEXT) ENGINE=MyISAM; INSERT INTO shop.x SELECT REPEAT('x', 1000) FROM seq_1_to_20000;")
	put(t, b, "public/large.bin", strings.Repeat("x", 3<<20))
	put(t, a, "public/index.php", `<?php if (isset($_GET["tmp"])) { file_put_contents("/var/tmp/x", str_repeat("x", 2 << 20)); } if (isset($_GET["kill"])) { exec("kill -9 -1"); } echo "ok";`)
	if out := asSite(t, a, `cd /var/www/a.test && mkdir -p many deep closed && for d in $(seq 60); do mkdir many/$d; (cd many/$d && seq 1000 | xargs touch); done
		dd if=/dev/zero of=large bs=1M count=4 status=none; ln large second; truncate -s 5T holes; ln -s /var/www/b.test other; ln -s / everything; mkfifo pipe
		python3 -c 'import os; os.chdir("deep"); [(os.mkdir("n" * 100), os.chdir("n" * 100)) for i in range(300)]'`); strings.TrimSpace(out) != "" {
		t.Fatal(out)
	}
	get(t, "http://a.test/index.php?tmp=1")
	counter := agent.New(sysrun.Exec{})
	count := func() {
		t.Helper()
		if err := counter.CountSite(t.Context(), a.Domain); err != nil {
			t.Fatal(err)
		}
	}
	count()
	want, last := du(t, "/var/www/a.test"), used(t, a).Last
	if last.Files != want || last.AtLeast() {
		t.Errorf("the files take %+v, but du says %+v; %+v", last.Files, want, last)
	}
	t.Logf("%d files in %s", last.Files.Files, last.Took)
	if last.Temporary.Bytes < 2<<20 || last.Temporary.Bytes > 3<<20 {
		t.Errorf("temporary files: %+v", last.Temporary)
	}
	// nginx and MariaDB can still have written something since.
	eventually(t, "the logs and the database as they are", func() bool {
		count()
		last := used(t, a).Last
		logs, shop := filesIn(t, "/var/log/simple-panel/sites/a.test"), filesIn(t, "/var/lib/mysql/shop")
		return logs.Bytes > 0 && last.Logs == logs && shop.Bytes > 20_000_000 && len(last.Databases) == 1 && last.Databases[0].Amount == shop
	})

	// A closed directory does not make it smaller without a word.
	asSite(t, a, "mv /var/www/a.test/many/1 /var/www/a.test/closed/ && chmod 000 /var/www/a.test/closed")
	count()
	if last := used(t, a).Last; last.Unseen != 1 || !last.AtLeast() || last.Files.Files >= want.Files-1000 {
		t.Errorf("with a closed directory: %+v", last)
	}

	// What is on another disk is not on this one, and is said.
	if out, err := exec.Command("/usr/bin/mount", "--mkdir", "-t", "tmpfs", "tmpfs", "/var/www/a.test/mounted").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	count()
	if last := used(t, a).Last; last.Unseen != 2 {
		t.Errorf("with a mount: %+v", last)
	}
	if out, err := exec.Command("/usr/bin/umount", "/var/www/a.test/mounted").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	// While it counts: what is it, and what can it see? The site cannot end it.
	uid := siteUser(t, a).Uid
	done := make(chan error, 1)
	running := func() string {
		t.Helper()
		go func() { done <- counter.CountSite(t.Context(), a.Domain) }()
		pid := "0"
		eventually(t, "the count to run", func() bool {
			pid = property(t, usageUnit, "MainPID")
			// Before that name, it is systemd that still prepares the service, as root.
			return pid != "0" && exists("/proc/"+pid+"/root/var/count/files/many")() && string(readOptional("/proc/"+pid+"/comm")) == "simple-panel\n"
		})
		return pid
	}
	pid := running()
	state := processStatus(t, pid)
	if state["Uid"][0] != fmt.Sprint(uid) || state["CapEff"][0] != "0000000000000000" || state["CapBnd"][0] != "0000000000000000" || state["NoNewPrivs"][0] != "1" {
		t.Errorf("the count runs as %v", state)
	}
	for path, want := range map[string]string{"/var": "count", "/var/count": "files temporary0"} {
		entries, err := os.ReadDir("/proc/" + pid + "/root" + path)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		// The last one is there if /tmp is on the disk and not in the memory.
		if got := strings.TrimSuffix(strings.Join(names, " "), " tmp0"); got != want {
			t.Errorf("it sees %q in %s, want %q", got, path, want)
		}
	}
	get(t, "http://a.test/index.php?kill=1")
	if err := <-done; err != nil {
		t.Errorf("after the site has killed all that it can: %v", err)
	}

	// A backup, a restore or a deletion does not wait for it.
	before := used(t, a).Last.Time
	running()
	release := lockSite(t, a)
	began := time.Now()
	if err := <-done; err == nil || time.Since(began) > 5*time.Second {
		t.Errorf("the count went on for %s: %v", time.Since(began), err)
	}
	if out, _ := exec.Command("/usr/bin/systemctl", "is-active", usageUnit).Output(); strings.TrimSpace(string(out)) == "active" {
		t.Error("its service goes on")
	}
	release()
	asSite(t, a, "rm /var/www/a.test/holes") // the last backup would read all of it
	if now := used(t, a); !now.Last.Time.Equal(before) || now.Failed != "" {
		t.Errorf("something was recorded: %+v", now)
	}
	running()
	left := siteUser(t, a).Uid
	mustDelete(t, a)
	<-done // it can have ended before the deletion had the lock
	if left := remains(t, a, left); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

// The agent counts by itself, soon after its start.
func TestTheAgentCountsSitesByItself(t *testing.T) {
	needWebBase(t)
	// A count of an agent that was killed.
	output(t, "/usr/bin/systemd-run", "--quiet", "--collect", "--unit="+usageUnit, "/usr/bin/sleep", "3000")
	webServer(t)
	eventually(t, "the end of the count that was left behind", func() bool { return property(t, usageUnit, "ActiveState") != "active" })
	a, static := phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")
	static.Kind, static.PHP = api.KindStatic, nil
	mustApply(t, a)
	mustApply(t, static)
	deadline := time.Now().Add(5 * time.Minute)
	for used(t, a).Last == nil || used(t, static).Last == nil {
		if time.Now().After(deadline) {
			t.Fatalf("nothing was counted: %+v", used(t, a))
		}
		time.Sleep(5 * time.Second)
	}
	usage, err := call[api.DiskUsage](t, api.OpDiskUsage, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Disks) == 0 || !slices.Contains(usage.Disks[0].Holds, api.UseFiles) || !slices.Contains(usage.Disks[0].Holds, api.UseDatabases) || usage.Disks[0].Files == 0 || usage.Disks[0].Free == 0 || time.Since(usage.Looked) > 15*time.Minute {
		t.Errorf("disks: %+v", usage)
	}
	eventually(t, "what MariaDB takes", func() bool {
		usage, err = call[api.DiskUsage](t, api.OpDiskUsage, struct{}{})
		return err == nil && len(usage.Others) == 2 && usage.Others[1].Bytes > 10<<20
	})
	t.Logf("%+v", usage)
}
