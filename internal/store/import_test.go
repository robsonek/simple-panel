package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func siteRecord(t *testing.T, names ...string) api.SiteRecord {
	t.Helper()
	schedule, err := ident.ParseCronExpr("0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	key, err := ident.ParseSSHKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUXMSOKz6vfnEt3hYZDPUmHmxsRTTFi+/dt6ffZ6lz")
	if err != nil {
		t.Fatal(err)
	}
	return api.SiteRecord{
		Spec:     staticSite(t, names...),
		CronJobs: []api.CronJob{{ID: 7, Schedule: schedule, Command: "one", Enabled: true, Overlap: true}, {ID: 9, Schedule: schedule, Command: "two"}},
		SSHKeys:  []api.SSHKey{{Name: "laptop", Key: key}},
	}
}

func TestImportSite(t *testing.T) {
	s := openTemp(t)
	seen, err := s.NewestJob(t.Context())
	if err != nil || seen != 0 {
		t.Fatal(seen, err)
	}
	site, err := s.ImportSite(t.Context(), siteRecord(t, "a.example", "www.a.example"), seen, "Take over a.example", testTime)
	if err != nil {
		t.Fatal(err)
	}
	if site.Status() != SiteActive || site.Spec.Domain.String() != "a.example" || site.Job.Title != "Take over a.example" {
		t.Errorf("site = %+v", site)
	}
	jobs, err := s.CronJobs(t.Context(), site.ID)
	if err != nil || len(jobs.Jobs) != 2 || jobs.Jobs[0].ID != 7 || !jobs.Jobs[0].Enabled || !jobs.Jobs[0].Overlap || jobs.Jobs[1].Overlap || jobs.Jobs[1].ID != 9 || jobs.Jobs[1].Enabled || jobs.Apply != nil {
		t.Errorf("cron jobs = %+v, %v", jobs, err)
	}
	keys, err := s.SSHKeys(t.Context(), site.ID)
	if err != nil || len(keys.Keys) != 1 || keys.Keys[0].Name != "laptop" {
		t.Errorf("keys = %+v, %v", keys, err)
	}
	// Nothing is left to do on the server.
	if _, err := claimOldest(s, t.Context(), testTime); !errors.Is(err, ErrNotFound) {
		t.Errorf("a job waits: %v", err)
	}
}

func TestImportSiteRenumbersCronJobs(t *testing.T) {
	s := openTemp(t)
	if _, err := s.ImportSite(t.Context(), siteRecord(t, "a.example"), 0, "", testTime); err != nil {
		t.Fatal(err)
	}
	seen, _ := s.NewestJob(t.Context())
	site, err := s.ImportSite(t.Context(), siteRecord(t, "b.example"), seen, "", testTime)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := s.CronJobs(t.Context(), site.ID)
	if err != nil || len(jobs.Jobs) != 2 || jobs.Jobs[0].ID != testTime.Unix() || jobs.Jobs[1].ID != testTime.Unix()+1 {
		t.Errorf("cron jobs = %+v, %v", jobs, err)
	}
	// The server has to learn the new numbers.
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil || job.Op != api.OpCronApply || jobs.Apply == nil || jobs.Apply.ID != job.ID {
		t.Errorf("job = %+v, %v", job, err)
	}
	// Otherwise it would keep them next to the new ones, and everything would run twice.
	var apply api.CronApply
	if err := json.Unmarshal(job.Payload, &apply); err != nil || !slices.Equal(apply.Remove, []int64{7, 9}) || len(apply.Jobs) != 2 {
		t.Errorf("request %s, %v", job.Payload, err)
	}
}

func TestImportSiteChangesNothingElse(t *testing.T) {
	s := openTemp(t)
	createSite(t, s, "a.example", "shared.example")
	seen, err := s.NewestJob(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var taken *ErrDomainTaken
	if _, err := s.ImportSite(t.Context(), siteRecord(t, "b.example", "shared.example"), seen, "", testTime); !errors.As(err, &taken) {
		t.Errorf("a name of another site: %v", err)
	}
	if _, err := s.ImportSite(t.Context(), siteRecord(t, "a.example"), seen, "", testTime); err == nil {
		t.Error("a site was imported twice")
	}
	// The list may have been made before this job deleted the site.
	createSite(t, s, "c.example")
	if _, err := s.ImportSite(t.Context(), siteRecord(t, "d.example"), seen, "", testTime); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("after another job: %v", err)
	}
	if n := s.count(t, "sites"); n != 2 {
		t.Errorf("%d sites", n)
	}
	if n := s.count(t, "cron_jobs") + s.count(t, "ssh_keys"); n != 0 {
		t.Errorf("%d cron jobs and keys", n)
	}
}

// A copy keeps the schema of the version that made it. The present one can open it, and
// takes over restored sites there as in a new database.
func TestCopyOfAnOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	makeOld(t, path, 1, oldSite(t, 3, "old.example", ""))
	var copied bytes.Buffer
	if err := Copy(t.Context(), path, &copied); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(other, copied.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	s := openAt(t, other)
	seen, err := s.NewestJob(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	site, err := s.ImportSite(t.Context(), siteRecord(t, "a.example"), seen, "Take over a.example", testTime)
	if err != nil || site.ID != 4 || site.Status() != SiteActive {
		t.Fatalf("site = %+v, %v", site, err)
	}
	keys, err := s.SSHKeys(t.Context(), site.ID)
	if err != nil || len(keys.Keys) != 1 || keys.Keys[0].Name != "laptop" {
		t.Errorf("keys = %+v, %v", keys, err)
	}
	jobs, err := s.CronJobs(t.Context(), site.ID)
	if err != nil || len(jobs.Jobs) != 2 {
		t.Errorf("cron jobs = %+v, %v", jobs, err)
	}
}
