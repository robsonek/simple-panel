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
		Redis:    []api.RedisInstance{{Name: mainRedis, MemoryMB: 128}, {Name: secondRedis, MemoryMB: 64, Refuse: true}},
		Programs: []api.Program{{Name: programNamed(t, "bot"), Command: "php bot", StopMinutes: 1, Apart: true}, {Name: programNamed(t, "queue"), Command: "php worker", StopMinutes: 60, Enabled: true}},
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
	if list := redisList(t, s, site.ID); !slices.Equal(list.Instances, siteRecord(t, "a.example").Redis) || list.Apply != nil {
		t.Errorf("Redis = %+v", list)
	}
	if list := programList(t, s, site.ID); !slices.Equal(list.Programs, siteRecord(t, "a.example").Programs) || list.Apply != nil {
		t.Errorf("programs = %+v", list)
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

// restoredSite is a site that the panel still lists with these settings of its own, and whose
// restore has ended.
func restoredSite(t *testing.T, s *Store, status JobStatus) Site {
	t.Helper()
	site := createPHPSite(t, s, "a.example", "old.a.example")
	finish(t, s, JobSucceeded)
	record := siteRecord(t, "a.example")
	if _, _, err := s.AddCronJob(t.Context(), site.ID, 0, record.CronJobs[1], "x", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobFailed)
	key := record.SSHKeys[0]
	key.Name = "old laptop"
	if _, err := s.AddSSHKey(t.Context(), site.ID, 0, key, "x", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobFailed)
	if _, err := s.AddRedis(t.Context(), site.ID, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 512, Refuse: true}, false, "x", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobFailed)
	if _, err := s.AddProgram(t.Context(), site.ID, 0, program(t, "queue", "php of the panel"), false, "x", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobFailed)
	req := api.SiteRestore{Site: site.Spec.Domain, Place: api.BackupLocal, Snapshot: "x"}
	if _, err := s.RestoreSite(t.Context(), site.ID, site.Version(), req, "Restore a.example", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if status != JobQueued {
		finish(t, s, status)
	}
	site, err := s.SiteByID(t.Context(), site.ID)
	if err != nil {
		t.Fatal(err)
	}
	return site
}

func TestReplaceSite(t *testing.T) {
	for _, status := range []JobStatus{JobSucceeded, JobInterrupted, JobFailed} { // root can have finished it
		s := openTemp(t)
		before := restoredSite(t, s, status)
		site, err := s.ReplaceSite(t.Context(), before.ID, before.Version(), siteRecord(t, "a.example", "www.a.example"), "Take over", testTime)
		if err != nil {
			t.Fatal(err)
		}
		if site.ID != before.ID || site.Status() != SiteActive || site.Restored() || site.Creating() || len(site.Spec.Aliases) != 1 || site.Spec.Aliases[0].String() != "www.a.example" {
			t.Errorf("%s: site = %+v", status, site)
		}
		jobs, err := s.CronJobs(t.Context(), site.ID)
		if err != nil || len(jobs.Jobs) != 2 || jobs.Jobs[0].ID != 7 || jobs.Jobs[1].ID != 9 || jobs.Apply != nil {
			t.Errorf("%s: cron jobs = %+v, %v", status, jobs, err)
		}
		keys, err := s.SSHKeys(t.Context(), site.ID)
		if err != nil || len(keys.Keys) != 1 || keys.Keys[0].Name != "laptop" || keys.Apply != nil {
			t.Errorf("%s: keys = %+v, %v", status, keys, err)
		}
		if list := redisList(t, s, site.ID); !slices.Equal(list.Instances, siteRecord(t, "a.example").Redis) || list.Apply != nil {
			t.Errorf("%s: Redis = %+v", status, list)
		}
		if list := programList(t, s, site.ID); !slices.Equal(list.Programs, siteRecord(t, "a.example").Programs) || list.Apply != nil {
			t.Errorf("%s: programs = %+v", status, list)
		}
		if _, err := claimOldest(s, t.Context(), testTime); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: a job waits: %v", status, err)
		}
		// The name that it does not have any more is free, and the other one is not.
		if err := s.CheckNames(t.Context(), 0, staticSite(t, "old.a.example")); err != nil {
			t.Errorf("%s: %v", status, err)
		}
		if err := s.CheckNames(t.Context(), 0, staticSite(t, "www.a.example")); err == nil {
			t.Errorf("%s: a new name is not reserved", status)
		}
	}
}

func TestReplaceSiteChangesNothingElse(t *testing.T) {
	s := openTemp(t)
	site := restoredSite(t, s, JobQueued)
	record := siteRecord(t, "a.example", "www.b.example")
	if _, err := s.ReplaceSite(t.Context(), site.ID, site.Version(), record, "", testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("while the restore waits: %v", err)
	}
	finish(t, s, JobSucceeded)
	if _, err := s.ReplaceSite(t.Context(), site.ID, site.Version()-1, record, "", testTime); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("an old version: %v", err)
	}
	if _, err := s.ReplaceSite(t.Context(), site.ID, site.Version(), siteRecord(t, "c.example"), "", testTime); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("another site: %v", err)
	}
	other := createSite(t, s, "b.example", "www.b.example")
	finish(t, s, JobSucceeded)
	var taken *ErrDomainTaken
	if _, err := s.ReplaceSite(t.Context(), site.ID, site.Version(), record, "", testTime); !errors.As(err, &taken) || taken.Owner != "b.example" {
		t.Errorf("a name of another site: %v", err)
	}
	if now, err := s.SiteByID(t.Context(), site.ID); err != nil || now.Version() != site.Version() || now.Spec.Aliases[0].String() != "old.a.example" {
		t.Errorf("site = %+v, %v", now, err)
	}
	if keys, err := s.SSHKeys(t.Context(), site.ID); err != nil || len(keys.Keys) != 1 || keys.Keys[0].Name != "old laptop" {
		t.Errorf("keys = %+v, %v", keys, err)
	}
	// A site that nobody has restored has the settings that somebody wants.
	if _, err := s.ReplaceSite(t.Context(), other.ID, other.Version(), siteRecord(t, "b.example"), "", testTime); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("a site that was not restored: %v", err)
	}
}

// What the panel still has from before a restore must not get to the server.
func TestARestoredSiteIsNotAppliedAsItWas(t *testing.T) {
	s := openTemp(t)
	site := restoredSite(t, s, JobQueued)
	if _, err := s.UpdateSite(t.Context(), site.ID, site.Version(), nil, "x", 0, testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("while it waits: %v", err)
	}
	finish(t, s, JobSucceeded)
	cron, err := s.CronJobs(t.Context(), site.ID)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := s.SSHKeys(t.Context(), site.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, settings := s.UpdateSite(t.Context(), site.ID, site.Version(), nil, "x", 0, testTime)
	_, jobs := s.ApplyCron(t.Context(), site.ID, cron.Version(), "x", 0, testTime)
	_, access := s.ApplySSHKeys(t.Context(), site.ID, keys.Version(), "x", 0, testTime)
	_, redis := s.ApplyRedis(t.Context(), site.ID, redisList(t, s, site.ID).Version(), "x", 0, testTime)
	_, programs := s.ApplyPrograms(t.Context(), site.ID, programList(t, s, site.ID).Version(), "x", 0, testTime)
	for what, err := range map[string]error{"settings": settings, "cron jobs": jobs, "keys": access, "Redis": redis, "programs": programs} {
		if !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: %v", what, err)
		}
	}
	// If the restore has failed, somebody can still begin anew or give the site up.
	if site, err = s.RecreateSite(t.Context(), site.ID, site.Version(), "x", 0, testTime); err != nil || !site.Creating() {
		t.Errorf("a new beginning: %+v, %v", site, err)
	}
	other := openTemp(t)
	site = restoredSite(t, other, JobFailed)
	if _, err := other.DeleteSite(t.Context(), site.ID, site.Version(), "x", 0, testTime); err != nil {
		t.Errorf("deletion: %v", err)
	}
}

func TestRestoreSiteNamesTheSite(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	req := api.SiteRestore{Site: domain(t, "b.example"), Place: api.BackupLocal, Snapshot: "x"}
	if _, err := s.RestoreSite(t.Context(), site.ID, site.Version(), req, "x", 0, testTime); err == nil {
		t.Error("the backup of another site was accepted")
	}
	if _, err := s.LastSiteJob(t.Context(), api.OpSiteRestore, site.Spec.Domain); !errors.Is(err, ErrNotFound) {
		t.Errorf("no restore yet: %v", err)
	}
	req.Site = site.Spec.Domain
	restored, err := s.RestoreSite(t.Context(), site.ID, site.Version(), req, "Restore a.example", 0, testTime)
	if err != nil || restored.Status() != SiteWorking || !restored.Restored() || restored.Creating() {
		t.Fatalf("%+v, %v", restored, err)
	}
	if job, err := s.LastSiteJob(t.Context(), api.OpSiteRestore, site.Spec.Domain); err != nil || job.ID != restored.Job.ID {
		t.Errorf("job = %+v, %v", job, err)
	}
	if _, err := s.RestoreSite(t.Context(), site.ID, site.Version(), req, "x", 0, testTime); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("from an old page: %v", err)
	}
	if _, err := s.RestoreSite(t.Context(), site.ID, restored.Version(), req, "x", 0, testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("twice: %v", err)
	}
}

// The restore of a site that is not listed is only known by its job.
func TestARestoreKeepsTheNameOfTheSite(t *testing.T) {
	s := openTemp(t)
	other := createSite(t, s, "b.example")
	finish(t, s, JobSucceeded)
	req := api.SiteRestore{Site: domain(t, "a.example"), Place: api.BackupLocal, Snapshot: "x"}
	id, err := s.RestoreUnlisted(t.Context(), req, "Restore a.example", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(when string, err error) {
		t.Helper()
		var taken *ErrDomainTaken
		if !errors.As(err, &taken) || !taken.Restoring || taken.Name.String() != "a.example" {
			t.Errorf("%s: %v", when, err)
		}
	}
	alias := func(spec *api.SiteSpec) { spec.Aliases = append(spec.Aliases, req.Site) }
	create := func(names ...string) error {
		_, err := s.CreateSite(t.Context(), staticSite(t, names...), "", 0, testTime)
		return err
	}
	for _, step := range []string{"waits", "runs"} {
		if step == "runs" {
			if _, err := claimOldest(s, t.Context(), testTime); err != nil {
				t.Fatal(err)
			}
		}
		jobs := s.count(t, "jobs")
		refused(step+", creation", create("a.example"))
		refused(step+", another name", create("c.example", "a.example"))
		_, err := s.TakeOverSite(t.Context(), staticSite(t, "a.example"), "", 0, testTime)
		refused(step+", takeover", err)
		_, err = s.UpdateSite(t.Context(), other.ID, version(t, s, other.ID), alias, "", 0, testTime)
		refused(step+", change", err)
		refused(step+", form", s.CheckNames(t.Context(), 0, staticSite(t, "a.example")))
		refused(step+", form of a change", s.CheckNames(t.Context(), other.ID, staticSite(t, "b.example", "a.example")))
		_, err = s.RestoreUnlisted(t.Context(), req, "", 0, testTime)
		refused(step+", second restore", err)
		if n := s.count(t, "jobs"); n != jobs {
			t.Errorf("%s: %d jobs were added", step, n-jobs)
		}
	}
	if err := create("d.example"); err != nil {
		t.Errorf("another site: %v", err)
	}
	if err := s.FinishJob(t.Context(), id, JobFailed, "", testTime); err != nil {
		t.Fatal(err)
	}
	if err := create("a.example"); err != nil {
		t.Errorf("after it: %v", err)
	}
	var taken *ErrDomainTaken
	if _, err := s.RestoreUnlisted(t.Context(), req, "", 0, testTime); !errors.As(err, &taken) || taken.Restoring {
		t.Errorf("a restore behind the creation: %v", err)
	}
}

// The server had a site already that was to be created. The panel takes its settings over, and
// only then.
func TestReplaceSiteThatWasNotCreated(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	if _, err := s.ReplaceSite(t.Context(), site.ID, site.Version(), siteRecord(t, "a.example"), "", testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("while it waits: %v", err)
	}
	finish(t, s, JobFailed)
	if site, err := s.ReplaceSite(t.Context(), site.ID, site.Version(), siteRecord(t, "a.example", "www.a.example"), "", testTime); err != nil || site.Status() != SiteActive || len(site.Spec.Aliases) != 1 {
		t.Errorf("%+v, %v", site, err)
	}
	taken, err := s.TakeOverSite(t.Context(), staticSite(t, "b.example"), "", 0, testTime)
	if err != nil || taken.New() || !taken.Creating() {
		t.Fatalf("%+v, %v", taken, err)
	}
	finish(t, s, JobFailed)
	if _, err := s.ReplaceSite(t.Context(), taken.ID, taken.Version(), siteRecord(t, "b.example"), "", testTime); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("a takeover that somebody has confirmed: %v", err)
	}
}

func TestSiteIsCreated(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	if err := s.SiteIsCreated(t.Context(), site.ID, site.Version()); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("while it waits: %v", err)
	}
	finish(t, s, JobInterrupted)
	if err := s.SiteIsCreated(t.Context(), site.ID, site.Version()+1); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("another version: %v", err)
	}
	if err := s.SiteIsCreated(t.Context(), site.ID, site.Version()); err != nil {
		t.Fatal(err)
	}
	now, err := s.SiteByID(t.Context(), site.ID)
	if err != nil || now.New() || now.Creating() || now.Status() != SiteAttention || now.Version() != site.Version() || now.Spec.Fingerprint() != site.Spec.Fingerprint() {
		t.Errorf("site = %+v, %v", now, err)
	}
	if err := s.SiteIsCreated(t.Context(), site.ID, site.Version()); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("a site that is there: %v", err)
	}
}
