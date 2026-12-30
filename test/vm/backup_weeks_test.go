//go:build vm

package vm

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// A server that has kept all backups of many days keeps fewer days from now on, and one of each week and month, with the commands
// of the documentation. What restic itself finds by the same numbers is the same.
func TestPackageBackupsOfWeeksAndMonths(t *testing.T) {
	b := setUpWith(t, newDeb, newVersion)
	waitForClock(t)
	// The panel counts days, weeks and months in UTC, and restic in the time zone in which a backup was made. The panel
	// makes its own in UTC, whatever the zone of the server is, so both come to the same.
	output(t, "/usr/bin/timedatectl", "set-timezone", "Asia/Tokyo")
	b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {"shop.test"}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
	key := strings.TrimSpace(output(t, "/usr/bin/cat", localKey))
	restic := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/restic", append([]string{"-r", localRepo, "--no-cache"}, args...)...)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+key, "TZ=UTC")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("restic %q: %v\n%s", args, err, out)
		}
		return string(out)
	}
	type saved struct {
		ID   string
		Time time.Time
	}
	backups := func() (all []saved) {
		t.Helper()
		if err := json.Unmarshal([]byte(restic("snapshots", "--json", "--host", "shop.test")), &all); err != nil {
			t.Fatal(err)
		}
		return all
	}
	since := func(before []saved) (gone, added int) {
		t.Helper()
		now := backups()
		for _, old := range before {
			if !slices.ContainsFunc(now, func(s saved) bool { return s.ID == old.ID }) {
				gone++
			}
		}
		return gone, len(now) - len(before) + gone
	}
	const every = 2 // days
	for days := 150; days > 0; days -= every {
		put(t, phpSpec(t, "shop.test", setupPHP), "version", time.Now().AddDate(0, 0, -days).String())
		restic("backup", "--quiet", "--host", "shop.test", "--time", time.Now().UTC().AddDate(0, 0, -days).Format(time.DateTime), "/var/www/shop.test")
	}
	mustRun(t, "backup", "retention", "--days", "200")
	before := backups()

	mustRun(t, "backup", "run")
	if gone, added := since(before); gone != 0 || added != 1 {
		t.Errorf("with 200 days %d backups have gone and %d are new", gone, added)
	}

	before = backups()
	newest := slices.MaxFunc(before, func(a, b saved) int { return a.Time.Compare(b.Time) })
	if _, offset := newest.Time.Zone(); offset != 0 {
		t.Errorf("the panel has made a backup in another time zone than UTC: %s", newest.Time)
	}
	out := mustDocumented(t, "sudo simple-panel backup retention")
	t.Logf("%s", out)
	if !strings.Contains(out, "Backups are kept for 200 days, and the newest one of each of the last 8 weeks and 12 months that have one.") || !strings.Contains(out, "Backups on this server: ") {
		t.Errorf("how it is:\n%s", out)
	}
	if gone, added := since(before); gone != 0 || added != 0 {
		t.Errorf("a look has deleted %d backups and made %d", gone, added)
	}

	out = mustDocumented(t, "sudo simple-panel backup retention --days 30 --weeks 8 --months 12", "--days 30", "--days 14 --yes")
	t.Logf("%s", out)
	left := backups()
	weeks, months := map[[2]int]bool{}, map[string]bool{}
	for _, snap := range left {
		year, week := snap.Time.UTC().ISOWeek()
		weeks[[2]int{year, week}], months[snap.Time.UTC().Format("2006-01")] = true, true
	}
	allMonths := map[string]bool{}
	for _, snap := range before {
		allMonths[snap.Time.UTC().Format("2006-01")] = true
	}
	if len(left) >= len(before)/2 || len(weeks) < 8 || len(months) != len(allMonths) {
		t.Errorf("of %d backups %d are left, of %d weeks and %d of %d months", len(before), len(left), len(weeks), len(months), len(allMonths))
	}
	// The command for an append-only place, which the documentation also has, finds nothing more to delete.
	documentation, err := os.ReadFile("/tmp/backups.md")
	if err != nil || !strings.Contains(string(documentation), "add `--keep-weekly 8 --keep-monthly 12`") {
		t.Fatalf("the documentation says something else: %v", err)
	}
	var groups []struct{ Remove []saved }
	if err := json.Unmarshal([]byte(restic("forget", "--dry-run", "--json", "--group-by", "host", "--host", "shop.test", "--keep-within", "14d", "--keep-daily", "14", "--keep-weekly", "8", "--keep-monthly", "12")), &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || len(groups[0].Remove) != 0 {
		t.Errorf("restic would delete more: %+v", groups)
	}

	// Fewer need an answer.
	if out, err := simplePanel("backup", "retention", "--weeks", "1"); err == nil || !strings.Contains(out, "for good") || !strings.Contains(out, "use --yes") {
		t.Errorf("fewer weeks without an answer: %v\n%s", err, out)
	}
	if gone, _ := since(left); gone != 0 {
		t.Errorf("%d backups have gone without an answer", gone)
	}

	mustRun(t, "backup", "run")
	if gone, _ := since(left); gone > 1 { // the last one of the week, unless a new day has begun
		t.Errorf("after that, %d backups have gone", gone)
	}

	left = backups()
	mustRun(t, "backup", "retention", "--weeks", "0", "--months", "0", "--yes")
	if gone, _ := since(left); gone == 0 || len(left)-gone < 7 {
		t.Errorf("without weeks and months %d of %d have gone", gone, len(left))
	}
	if got := string(readOptional("/etc/simple-panel/backup/retention")); got != "14 days 0 weeks 0 months\n" {
		t.Errorf("the file has %q", got)
	}
	restic("check")
}
