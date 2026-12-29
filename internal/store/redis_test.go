package store

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

var mainRedis, secondRedis = ident.RedisNames()[0], ident.RedisNames()[1]

// withPHP makes a site one with PHP.
func withPHP(t *testing.T, spec api.SiteSpec) api.SiteSpec {
	t.Helper()
	version, err := ident.ParsePHPVersion("8.4")
	if err != nil {
		t.Fatal(err)
	}
	spec.Kind, spec.PHP = api.KindPHP, &api.PHPSpec{Version: version, MemoryMB: 256}
	return spec
}

func createPHPSite(t *testing.T, s *Store, names ...string) Site {
	t.Helper()
	site, err := s.CreateSite(t.Context(), withPHP(t, staticSite(t, names...)), Title("Create "+names[0]), 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	return site
}

func redisList(t *testing.T, s *Store, site int64) RedisList {
	t.Helper()
	list, err := s.Redis(t.Context(), site)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// appliedRedis returns the request of the oldest waiting job, which must be one to apply instances of
// Redis, and ends it like that.
func appliedRedis(t *testing.T, s *Store, status JobStatus) api.RedisApply {
	t.Helper()
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil {
		t.Fatal(err)
	}
	var req api.RedisApply
	if err := json.Unmarshal(job.Payload, &req); err != nil || job.Op != api.OpRedisApply || req.Remove == nil {
		t.Fatalf("job %+v: %v", job, err)
	}
	if err := s.FinishJob(t.Context(), job.ID, status, "", testTime); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestRedisIsStoredWithTheJobThatAppliesIt(t *testing.T) {
	s := openTemp(t)
	a, b := createPHPSite(t, s, "a.example"), createPHPSite(t, s, "b.example")
	finish(t, s, JobSucceeded)
	finish(t, s, JobSucceeded)
	if list := redisList(t, s, a.ID); len(list.Instances)+len(list.Going) != 0 || list.Apply != nil || list.Version() != 0 {
		t.Errorf("a new site: %+v", list)
	}
	queue := api.RedisInstance{Name: secondRedis, MemoryMB: 64, Refuse: true}
	cache := api.RedisInstance{Name: mainRedis, MemoryMB: 256}

	first, err := s.AddRedis(t.Context(), a.ID, 0, queue, false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if list := redisList(t, s, a.ID); !slices.Equal(list.Instances, []api.RedisInstance{queue}) || list.Version() != first || list.Apply.Status != JobQueued {
		t.Errorf("after the first one: %+v", list)
	}
	second, err := s.AddRedis(t.Context(), a.ID, first, cache, false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	req := appliedRedis(t, s, JobSucceeded)
	if req.Site != a.Spec.Domain || req.User != a.Spec.User || !slices.Equal(req.Instances, []api.RedisInstance{queue}) || len(req.Remove) != 0 {
		t.Errorf("request %+v", req)
	}
	// Only what somebody has asked for: the other one can be different on the server.
	if req = appliedRedis(t, s, JobSucceeded); !slices.Equal(req.Instances, []api.RedisInstance{cache}) {
		t.Errorf("request %+v", req)
	}

	// An old form changes nothing, and neither does one for an instance that is there or is not.
	for name, change := range map[string]func() (int64, error){
		"an old version": func() (int64, error) {
			return s.ChangeRedis(t.Context(), a.ID, first, cache, "Change", 0, testTime)
		},
		"one that is there": func() (int64, error) { return s.AddRedis(t.Context(), a.ID, second, cache, false, "Add", 0, testTime) },
		"one of another site": func() (int64, error) {
			return s.ChangeRedis(t.Context(), b.ID, 0, cache, "Change", 0, testTime)
		},
	} {
		if _, err := change(); !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	cache.MemoryMB, cache.Refuse = 512, true
	third, err := s.ChangeRedis(t.Context(), a.ID, second, cache, "Change", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if req = appliedRedis(t, s, JobSucceeded); !slices.Equal(req.Instances, []api.RedisInstance{cache}) || len(req.Remove) != 0 {
		t.Errorf("request %+v", req)
	}
	// In the order of their names, whichever was there first.
	if all, err := s.SitesWithRedis(t.Context()); err != nil || len(all) != 1 || !slices.Equal(all[a.ID].Instances, []api.RedisInstance{cache, queue}) || all[a.ID].Version() != third {
		t.Errorf("all sites: %+v, %v", all, err)
	}
	if _, err := s.RemoveRedis(t.Context(), a.ID, third, queue.Name, "Remove", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req = appliedRedis(t, s, JobSucceeded); len(req.Instances) != 0 || !slices.Equal(req.Remove, []ident.RedisName{queue.Name}) {
		t.Errorf("request %+v", req)
	}
	// One that only the server has.
	if _, err := s.RemoveRedis(t.Context(), b.ID, 0, queue.Name, "Remove", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req = appliedRedis(t, s, JobSucceeded); req.Site != b.Spec.Domain || len(req.Instances) != 0 || !slices.Equal(req.Remove, []ident.RedisName{queue.Name}) {
		t.Errorf("request %+v", req)
	}
	if _, err := s.Redis(t.Context(), 99); !errors.Is(err, ErrNotFound) {
		t.Errorf("no site: %v", err)
	}
}

// Names come back, unlike the numbers of cron jobs. Until it is certain that an instance is gone, a new
// one with its name would get its data, which somebody has confirmed to delete. And the agent refuses a
// request in which one goes and stays.
func TestAnInstanceThatStillGoesCannotBeAdded(t *testing.T) {
	for _, status := range []JobStatus{JobFailed, JobInterrupted} {
		s := openTemp(t)
		site := createPHPSite(t, s, "a.example")
		finish(t, s, JobSucceeded)
		cache := api.RedisInstance{Name: mainRedis, MemoryMB: 256}
		add := func(version int64, instance api.RedisInstance) (int64, error) {
			return s.AddRedis(t.Context(), site.ID, version, instance, false, "Add", 0, testTime)
		}
		version, err := add(0, cache)
		if err != nil {
			t.Fatal(err)
		}
		appliedRedis(t, s, JobSucceeded)
		if version, err = s.RemoveRedis(t.Context(), site.ID, version, cache.Name, "Remove", 0, testTime); err != nil {
			t.Fatal(err)
		}
		going := func(when string, want ...ident.RedisName) {
			t.Helper()
			if list := redisList(t, s, site.ID); !slices.Equal(list.Going, want) {
				t.Errorf("%s, %s: going %v, want %v", status, when, list.Going, want)
			}
		}
		going("queued", mainRedis)
		if _, err := add(version, cache); !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: added while the removal waits: %v", status, err)
		}
		appliedRedis(t, s, status)
		going("not removed", mainRedis)
		if _, err := add(version, cache); !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: added after a removal that did not succeed: %v", status, err)
		}
		// Whatever comes next asks for the removal as well, and once more after that has failed.
		if version, err = add(version, api.RedisInstance{Name: secondRedis, MemoryMB: 64, Refuse: true}); err != nil {
			t.Fatal(err)
		}
		if req := appliedRedis(t, s, status); !slices.Equal(req.Remove, []ident.RedisName{mainRedis}) || len(req.Instances) != 1 {
			t.Errorf("%s: request %+v", status, req)
		}
		if version, err = s.RemoveRedis(t.Context(), site.ID, version, mainRedis, "Remove", 0, testTime); err != nil {
			t.Fatal(err)
		}
		if req := appliedRedis(t, s, status); !slices.Equal(req.Remove, []ident.RedisName{mainRedis}) {
			t.Errorf("%s: request %+v", status, req)
		}
		if version, err = s.ApplyRedis(t.Context(), site.ID, version, "Apply", 0, testTime); err != nil {
			t.Fatal(err)
		}
		if req := appliedRedis(t, s, JobSucceeded); !slices.Equal(req.Remove, []ident.RedisName{mainRedis}) {
			t.Errorf("%s: request %+v", status, req)
		}
		going("removed")
		if _, err := add(version, cache); err != nil {
			t.Errorf("%s: %v", status, err)
		}
	}
}

func TestRedisOfASiteThatIsBeingDeleted(t *testing.T) {
	s := openTemp(t)
	site := createPHPSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	version, err := s.AddRedis(t.Context(), site.ID, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 256}, false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	appliedRedis(t, s, JobSucceeded)
	if _, err := s.DeleteSite(t.Context(), site.ID, site.Version(), "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyRedis(t.Context(), site.ID, version, "Apply", 0, testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("while the site is being deleted: %v", err)
	}
	finish(t, s, JobSucceeded)
	if n := s.count(t, "redis_instances"); n != 0 {
		t.Errorf("%d instances are left of a deleted site", n)
	}
}

// 0.2 had eight migrations.
func TestSitesOfAnOldDatabaseCanHaveRedis(t *testing.T) {
	s := openOld(t, 8, siteWithJob(t, 1, "a.example"), siteWithJob(t, 2, "b.example"))
	for id, name := range map[int64]string{1: "a.example", 2: "b.example"} {
		if _, err := s.db.Exec("UPDATE sites SET spec = ? WHERE id = ?", string(mustJSON(t, withPHP(t, staticSite(t, name)))), id); err != nil {
			t.Fatal(err)
		}
		if list := redisList(t, s, id); len(list.Instances) != 0 || list.Version() != 0 {
			t.Errorf("site %d: %+v", id, list)
		}
		applying, err := s.AddRedis(t.Context(), id, 0, api.RedisInstance{Name: mainRedis, MemoryMB: 256}, false, "Add", 0, testTime)
		if err != nil {
			t.Fatal(err)
		}
		if list := redisList(t, s, id); list.Version() != applying || len(list.Instances) != 1 {
			t.Errorf("after a change of site %d: %+v", id, list)
		}
	}
	// A job applies the instances of one site only.
	if _, err := s.db.Exec("UPDATE sites SET redis_job_id = (SELECT redis_job_id FROM sites WHERE id = 1) WHERE id = 2"); err == nil {
		t.Error("two sites share a job")
	}
	if _, err := s.db.Exec("INSERT INTO redis_instances (site_id, name, memory_mb, refuse) VALUES (1, 'main', 16, 0)"); err == nil {
		t.Error("a site has the same instance twice")
	}
}

// Whoever adds an instance has not seen one of the server with the same name. What comes later has.
func TestOnlyANewInstanceIsAskedForAsNew(t *testing.T) {
	s := openTemp(t)
	site := createPHPSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	cache := api.RedisInstance{Name: mainRedis, MemoryMB: 256}
	version, err := s.AddRedis(t.Context(), site.ID, 0, cache, false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []JobStatus{JobQueued, JobFailed} {
		if list := redisList(t, s, site.ID); !slices.Equal(list.Adding, []ident.RedisName{mainRedis}) {
			t.Errorf("%s: adding %v", status, list.Adding)
		}
		if status == JobQueued {
			if req := appliedRedis(t, s, JobFailed); !slices.Equal(req.New, []ident.RedisName{mainRedis}) {
				t.Errorf("request %+v", req)
			}
		}
	}
	if version, err = s.ApplyRedis(t.Context(), site.ID, version, "Apply", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req := appliedRedis(t, s, JobSucceeded); req.New != nil || len(req.Instances) != 1 || len(redisList(t, s, site.ID).Adding) != 0 {
		t.Errorf("request %+v", req)
	}
	if _, err := s.AddRedis(t.Context(), site.ID, version, api.RedisInstance{Name: secondRedis, MemoryMB: 64}, true, "Add", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req := appliedRedis(t, s, JobSucceeded); req.New != nil || len(req.Instances) != 1 || req.Instances[0].Name != secondRedis {
		t.Errorf("taken over: %+v", req)
	}
}

// The page and the store look at different moments, so the store looks at the kind itself.
func TestRedisIsOnlyForSitesWithPHP(t *testing.T) {
	s := openTemp(t)
	static, err := s.CreateSite(t.Context(), staticSite(t, "static.example"), "Create", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobSucceeded)
	cache := api.RedisInstance{Name: mainRedis, MemoryMB: 256}
	jobs := s.count(t, "jobs")
	if _, err := s.AddRedis(t.Context(), static.ID, 0, cache, false, "Add", 0, testTime); !errors.Is(err, ErrNeedsPHP) {
		t.Errorf("a static site: %v", err)
	}
	site := createPHPSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	without := func(spec *api.SiteSpec) { spec.Kind, spec.PHP = api.KindStatic, nil }
	version, err := s.AddRedis(t.Context(), site.ID, 0, cache, false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSite(t.Context(), site.ID, site.Version(), without, "Change", 0, testTime); !errors.Is(err, ErrHasRedis) {
		t.Errorf("a site with Redis becomes static: %v", err)
	}
	if n := s.count(t, "redis_instances"); n != 1 || s.count(t, "jobs") != jobs+2 {
		t.Errorf("%d instances", n)
	}
	if _, err := s.RemoveRedis(t.Context(), site.ID, version, mainRedis, "Remove", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSite(t.Context(), site.ID, site.Version(), without, "Change", 0, testTime); err != nil {
		t.Errorf("without any: %v", err)
	}
}

// What was asked for by name goes to the server alone. Everything is only sent if somebody asks for that.
func TestOnlyApplyingSendsAllInstances(t *testing.T) {
	s := openTemp(t)
	site := createPHPSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	cache, queue := api.RedisInstance{Name: mainRedis, MemoryMB: 256}, api.RedisInstance{Name: secondRedis, MemoryMB: 64, Refuse: true}
	version := int64(0)
	for _, instance := range []api.RedisInstance{cache, queue} {
		var err error
		if version, err = s.AddRedis(t.Context(), site.ID, version, instance, false, "Add", 0, testTime); err != nil {
			t.Fatal(err)
		}
		appliedRedis(t, s, JobSucceeded)
	}
	version, err := s.ApplyRedis(t.Context(), site.ID, version, "Apply", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if req := appliedRedis(t, s, JobSucceeded); !slices.Equal(req.Instances, []api.RedisInstance{cache, queue}) {
		t.Errorf("request %+v", req)
	}
	if version, err = s.RemoveRedis(t.Context(), site.ID, version, mainRedis, "Remove", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req := appliedRedis(t, s, JobFailed); len(req.Instances) != 0 {
		t.Errorf("a removal: %+v", req)
	}
	// The site has no other one any more, but the server still has this one.
	if version, err = s.RemoveRedis(t.Context(), site.ID, version, secondRedis, "Remove", 0, testTime); err != nil {
		t.Fatal(err)
	}
	for _, status := range []JobStatus{JobQueued, JobFailed, JobInterrupted, JobSucceeded} {
		if status != JobQueued {
			appliedRedis(t, s, status)
		}
		all, err := s.SitesWithRedis(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if list, some := all[site.ID]; some != (status != JobSucceeded) || some && len(list.Going) != 2 {
			t.Errorf("%s: %t, %+v", status, some, list)
		}
		if status != JobQueued && status != JobSucceeded {
			if version, err = s.ApplyRedis(t.Context(), site.ID, version, "Apply", 0, testTime); err != nil {
				t.Fatal(err)
			}
		}
	}
}
