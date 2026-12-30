//go:build vm

package vm

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const usageUnit = "simple-panel-usage.service"

// asksFor has the agent measure a site, and returns what it says at once.
func asksFor(t *testing.T, spec api.SiteSpec) api.DiskUsage {
	t.Helper()
	usage, err := call[api.DiskUsage](t, api.OpDiskUsage, api.DiskUsageQuery{Site: &spec.Domain, Measure: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Uses) != 1 || usage.Uses[0].Name != spec.Domain.String() {
		t.Fatalf("%s is missing in %+v", spec.Domain, usage)
	}
	return usage
}

// measured returns the next number of a site. That can take a minute, because it is not measured again before.
func measured(t *testing.T, spec api.SiteSpec) api.DiskUse {
	t.Helper()
	began := time.Now()
	for time.Since(began) < 3*time.Minute {
		if usage := asksFor(t, spec); !usage.Measuring() && usage.Uses[0].Time.After(began) {
			return usage.Uses[0]
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("%s is not measured", spec.Domain)
	return api.DiskUse{}
}

// du is what the usual program says, in bytes.
func du(t *testing.T, path string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(strings.Fields(output(t, "/usr/bin/du", "--summarize", "--block-size=1", path))[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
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
	put(t, a, "public/index.php", `<?php if (isset($_GET["kill"])) { exec("kill -9 -1"); } echo "ok";`)
	if out := asSite(t, a, `cd /var/www/a.test && mkdir -p many deep closed && for d in $(seq 60); do mkdir many/$d; (cd many/$d && seq 1000 | xargs touch); done
		dd if=/dev/zero of=large bs=1M count=4 status=none; ln large second; truncate -s 5T holes; ln -s /var/www/b.test other; ln -s / everything; mkfifo pipe
		python3 -c 'import os; os.chdir("deep"); [(os.mkdir("n" * 100), os.chdir("n" * 100)) for i in range(300)]'`); strings.TrimSpace(out) != "" {
		t.Fatal(out)
	}
	first := measured(t, a)
	if want := du(t, "/var/www/a.test"); first.Parts[api.UseFiles] != want || first.AtLeast || first.Failed != "" {
		t.Errorf("the files take %+v, but du says %d", first, want)
	}
	if first.Parts[api.UseLogs] == 0 || first.Parts[api.UseDatabases] < 20_000_000 || first.Bytes() < 24<<20 {
		t.Errorf("%+v", first)
	}

	// A closed directory does not make it smaller without a word, and neither does another disk.
	asSite(t, a, "mv /var/www/a.test/many/1 /var/www/a.test/closed/ && chmod 000 /var/www/a.test/closed")
	if closed := measured(t, a); !closed.AtLeast || closed.Parts[api.UseFiles] >= first.Parts[api.UseFiles] {
		t.Errorf("with a closed directory: %+v", closed)
	}

	// While it counts: what is it, and what can it see? The site cannot end it.
	uid := siteUser(t, a).Uid
	running := func() string {
		t.Helper()
		pid := "0"
		within(t, 2*time.Minute, "the count to run", func() bool {
			asksFor(t, a)
			pid = property(t, usageUnit, "MainPID")
			// Before that name, it is systemd that still prepares the service, as root.
			return pid != "0" && exists("/proc/"+pid+"/root/var/count/files/many")() && string(readOptional("/proc/"+pid+"/comm")) == "simple-panel\n"
		})
		return pid
	}
	// More files, so that it takes some seconds.
	asSite(t, a, `cd /var/www/a.test/many && for d in $(seq 100 220); do mkdir $d; (cd $d && seq 1000 | xargs touch); done`)
	pid := running()
	state := processStatus(t, pid)
	if state["Uid"][0] != fmt.Sprint(uid) || state["CapEff"][0] != "0000000000000000" || state["CapBnd"][0] != "0000000000000000" || state["NoNewPrivs"][0] != "1" {
		t.Errorf("the count runs as %v", state)
	}
	for path, want := range map[string]string{"/var": "count", "/var/count": "files"} {
		entries, err := os.ReadDir("/proc/" + pid + "/root" + path)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if got := strings.Join(names, " "); got != want {
			t.Errorf("it sees %q in %s, want %q", got, path, want)
		}
	}
	get(t, "http://a.test/index.php?kill=1")
	within(t, time.Minute, "the end of the count", func() bool { return !asksFor(t, a).Measuring() })
	before := asksFor(t, a).Uses[0]
	if before.Failed != "" {
		t.Errorf("after the site has killed all that it can: %+v", before)
	}

	// A backup, a restore or a deletion does not wait for it.
	running()
	release := lockSite(t, a)
	locked := time.Now()
	within(t, 5*time.Second, "the end of the count", func() bool { return property(t, usageUnit, "ActiveState") != "active" })
	time.Sleep(3 * time.Second)
	release()
	asSite(t, a, "rm /var/www/a.test/holes") // the last backup would read all of it
	// The agent looks at the lock once a second. A count that ends before that is a right one.
	if now := asksFor(t, a).Uses[0]; now.Time.After(locked.Add(2*time.Second)) || now.Failed != "" {
		t.Errorf("something was recorded: %+v", now)
	}
	running()
	mustDelete(t, a)
	if left := remains(t, a, uid); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

// The agent measures by itself, soon after its start.
func TestTheAgentCountsSitesByItself(t *testing.T) {
	needWebBase(t)
	// A count of an agent that was killed.
	output(t, "/usr/bin/systemd-run", "--quiet", "--collect", "--unit="+usageUnit, "/usr/bin/sleep", "3000")
	webServer(t)
	eventually(t, "the end of the count that was left behind", func() bool { return property(t, usageUnit, "ActiveState") != "active" })
	a := phpSpec(t, "a.test", "8.4")
	mustApply(t, a)
	within(t, 5*time.Minute, "a number of everything", func() bool {
		usage, err := call[api.DiskUsage](t, api.OpDiskUsage, api.DiskUsageQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, use := range usage.Uses {
			if use.Failed != "" {
				t.Fatalf("%+v", use)
			}
			if use.Time.IsZero() || use.Bytes() == 0 && use.Name != api.UseBackups {
				return false
			}
		}
		return len(usage.Uses) == 3
	})
}
