package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func programNamed(t *testing.T, name string) ident.ProgramName {
	t.Helper()
	parsed, err := ident.ParseProgramName(name)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func program(t *testing.T, name, command string) api.Program {
	t.Helper()
	return api.Program{Name: programNamed(t, name), Command: command, StopMinutes: 10, Enabled: true}
}

func programList(t *testing.T, s *Store, site int64) ProgramList {
	t.Helper()
	list, err := s.Programs(t.Context(), site)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// appliedPrograms returns the request of the oldest waiting job, which must be one to apply programs, and
// ends it like that.
func appliedPrograms(t *testing.T, s *Store, status JobStatus) api.ProgramsApply {
	t.Helper()
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil {
		t.Fatal(err)
	}
	var req api.ProgramsApply
	if err := json.Unmarshal(job.Payload, &req); err != nil || job.Op != api.OpProgramsApply || req.Remove == nil {
		t.Fatalf("job %+v: %v", job, err)
	}
	if err := s.FinishJob(t.Context(), job.ID, status, "", testTime); err != nil {
		t.Fatal(err)
	}
	return req
}

// A request has only what somebody has just decided about: the server can have the others otherwise. Only one
// that is about all has the whole list.
func TestProgramsAreStoredWithTheJobThatAppliesThem(t *testing.T) {
	s := openTemp(t)
	a, b := createPHPSite(t, s, "a.example"), createPHPSite(t, s, "b.example")
	finish(t, s, JobSucceeded)
	finish(t, s, JobSucceeded)
	if list := programList(t, s, a.ID); len(list.Programs)+len(list.Going) != 0 || list.Apply != nil || list.Version() != 0 {
		t.Errorf("a new site: %+v", list)
	}
	queue, bot := program(t, "queue", "php worker"), program(t, "bot", "php bot")
	version, err := s.AddProgram(t.Context(), a.ID, 0, queue, false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if list := programList(t, s, a.ID); !slices.Equal(list.Programs, []api.Program{queue}) || list.Version() != version || list.Apply.Status != JobQueued {
		t.Errorf("after the first one: %+v", list)
	}
	want := func(name string, programs []api.Program, isNew, remove []ident.ProgramName) {
		t.Helper()
		req := appliedPrograms(t, s, JobSucceeded)
		if req.Site != a.Spec.Domain || req.User != a.Spec.User || !slices.Equal(req.Programs, programs) || !slices.Equal(req.New, isNew) || !slices.Equal(req.Remove, remove) {
			t.Errorf("%s: request %+v", name, req)
		}
	}
	names := func(all ...api.Program) (names []ident.ProgramName) {
		for _, one := range all {
			names = append(names, one.Name)
		}
		return names
	}
	want("the first one", []api.Program{queue}, names(queue), nil)
	step := func(id int64, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		version = id
	}
	step(s.AddProgram(t.Context(), a.ID, version, bot, false, "Add", 0, testTime))
	want("the second one", []api.Program{bot}, names(bot), nil)

	// An old form changes nothing, and neither does one for a program that is there or is not.
	for name, change := range map[string]func() (int64, error){
		"an old version": func() (int64, error) {
			return s.ChangeProgram(t.Context(), a.ID, version-1, queue, "Change", 0, testTime)
		},
		"one that is there": func() (int64, error) {
			return s.AddProgram(t.Context(), a.ID, version, queue, false, "Add", 0, testTime)
		},
		"one of another site": func() (int64, error) {
			return s.ChangeProgram(t.Context(), b.ID, 0, queue, "Change", 0, testTime)
		},
	} {
		if _, err := change(); !errors.Is(err, ErrSiteChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	queue.Command, queue.StopMinutes, queue.Enabled = "php other", 180, false
	step(s.ChangeProgram(t.Context(), a.ID, version, queue, "Change", 0, testTime))
	want("a change", []api.Program{queue}, nil, nil)
	step(s.ApplyPrograms(t.Context(), a.ID, version, "Apply", 0, testTime))
	want("all of them, by the alphabet", []api.Program{bot, queue}, nil, nil)
	if all, err := s.SitesWithPrograms(t.Context()); err != nil || len(all) != 1 || !slices.Equal(all[a.ID].Programs, []api.Program{bot, queue}) || all[a.ID].Version() != version {
		t.Errorf("all sites: %+v, %v", all, err)
	}
	step(s.DeleteProgram(t.Context(), a.ID, version, queue.Name, "Delete", 0, testTime))
	want("a deletion", nil, nil, names(queue))

	// One that only the server has: it goes, or the panel takes it over.
	if _, err := s.DeleteProgram(t.Context(), b.ID, 0, queue.Name, "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req := appliedPrograms(t, s, JobSucceeded); req.Site != b.Spec.Domain || len(req.Programs) != 0 || !slices.Equal(req.Remove, names(queue)) {
		t.Errorf("request %+v", req)
	}
	step(s.AddProgram(t.Context(), a.ID, version, queue, true, "Take over", 0, testTime))
	want("taken over", []api.Program{queue}, nil, nil)
	if _, err := s.Programs(t.Context(), 99); !errors.Is(err, ErrNotFound) {
		t.Errorf("no site: %v", err)
	}
}

// Until it is certain that a program is gone, a new one with its name could be taken for it.
func TestAProgramThatStillGoesCannotBeAdded(t *testing.T) {
	for _, status := range []JobStatus{JobFailed, JobInterrupted} {
		s := openTemp(t)
		site := createPHPSite(t, s, "a.example")
		finish(t, s, JobSucceeded)
		queue := program(t, "queue", "php worker")
		var version int64
		step := func(id int64, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			version = id
		}
		refused := func(when string) {
			t.Helper()
			for _, takeOver := range []bool{true, false} {
				if _, err := s.AddProgram(t.Context(), site.ID, version, queue, takeOver, "Add", 0, testTime); !errors.Is(err, ErrSiteChanged) {
					t.Errorf("%s: added %s: %v", status, when, err)
				}
			}
			if list := programList(t, s, site.ID); !slices.Equal(list.Going, []ident.ProgramName{queue.Name}) {
				t.Errorf("%s: %s: going %v", status, when, list.Going)
			}
			// It can run, so somebody has to hear of it.
			if all, err := s.SitesWithPrograms(t.Context()); err != nil || len(all) != 1 {
				t.Errorf("%s: %s: sites with programs: %v, %v", status, when, all, err)
			}
		}
		step(s.AddProgram(t.Context(), site.ID, 0, queue, false, "Add", 0, testTime))
		appliedPrograms(t, s, JobSucceeded)
		step(s.DeleteProgram(t.Context(), site.ID, version, queue.Name, "Delete", 0, testTime))
		refused("while the deletion waits")
		appliedPrograms(t, s, status)
		refused("after a deletion that did not succeed")
		// Whatever comes next asks for the deletion as well, once, and again after that has failed.
		step(s.AddProgram(t.Context(), site.ID, version, program(t, "bot", "php bot"), false, "Add", 0, testTime))
		if req := appliedPrograms(t, s, status); !slices.Equal(req.Remove, []ident.ProgramName{queue.Name}) || len(req.Programs) != 1 {
			t.Errorf("%s: request %+v", status, req)
		}
		step(s.DeleteProgram(t.Context(), site.ID, version, queue.Name, "Delete", 0, testTime))
		if req := appliedPrograms(t, s, status); !slices.Equal(req.Remove, []ident.ProgramName{queue.Name}) {
			t.Errorf("%s: request %+v", status, req)
		}
		refused("still")
		step(s.ApplyPrograms(t.Context(), site.ID, version, "Apply", 0, testTime))
		if req := appliedPrograms(t, s, JobSucceeded); !slices.Equal(req.Remove, []ident.ProgramName{queue.Name}) {
			t.Errorf("%s: request %+v", status, req)
		}
		if list := programList(t, s, site.ID); len(list.Going) != 0 {
			t.Errorf("%s: going %v", status, list.Going)
		}
		step(s.AddProgram(t.Context(), site.ID, version, queue, false, "Add", 0, testTime))
	}
}

func TestASiteHasOnlySoManyPrograms(t *testing.T) {
	s := openTemp(t)
	site := createPHPSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	var version int64
	for i := range api.MaxPrograms {
		id, err := s.AddProgram(t.Context(), site.ID, version, program(t, fmt.Sprintf("p%d", i), "x"), false, "Add", 0, testTime)
		if err != nil {
			t.Fatal(err)
		}
		version = id
	}
	if _, err := s.AddProgram(t.Context(), site.ID, version, program(t, "more", "x"), false, "Add", 0, testTime); !errors.Is(err, ErrTooManyPrograms) {
		t.Errorf("one more: %v", err)
	}
	if n := s.count(t, "programs"); n != api.MaxPrograms {
		t.Errorf("%d programs", n)
	}
}

func TestProgramsOfASiteThatIsBeingDeleted(t *testing.T) {
	s := openTemp(t)
	site := createPHPSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	version, err := s.AddProgram(t.Context(), site.ID, 0, program(t, "queue", "x"), false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	appliedPrograms(t, s, JobSucceeded)
	if _, err := s.DeleteSite(t.Context(), site.ID, site.Version(), "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyPrograms(t.Context(), site.ID, version, "Apply", 0, testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("while the site is being deleted: %v", err)
	}
	finish(t, s, JobSucceeded)
	if n := s.count(t, "programs"); n != 0 {
		t.Errorf("%d programs are left of a deleted site", n)
	}
}

// The version before had nine migrations.
func TestSitesOfAnOldDatabaseCanHavePrograms(t *testing.T) {
	s := openOld(t, 9, siteWithJob(t, 1, "a.example"), siteWithJob(t, 2, "b.example"))
	for id, name := range map[int64]string{1: "a.example", 2: "b.example"} {
		if _, err := s.db.Exec("UPDATE sites SET spec = ? WHERE id = ?", string(mustJSON(t, withPHP(t, staticSite(t, name)))), id); err != nil {
			t.Fatal(err)
		}
		applying, err := s.AddProgram(t.Context(), id, 0, program(t, "queue", "x"), false, "Add", 0, testTime)
		if err != nil {
			t.Fatal(err)
		}
		if list := programList(t, s, id); list.Version() != applying || len(list.Programs) != 1 {
			t.Errorf("after a change of site %d: %+v", id, list)
		}
	}
	if _, err := s.db.Exec("UPDATE sites SET program_job_id = (SELECT program_job_id FROM sites WHERE id = 1) WHERE id = 2"); err == nil {
		t.Error("two sites share a job")
	}
	if _, err := s.db.Exec("INSERT INTO programs (site_id, name, command, stop_minutes, enabled) VALUES (1, 'queue', 'x', 1, 0)"); err == nil {
		t.Error("a site has the same program twice")
	}
}

// Those from before start again for new code, as until then. Each way to store one keeps what was chosen.
func TestAProgramCanBeApart(t *testing.T) {
	s := openOld(t, 10, siteWithJob(t, 1, "a.example"), "INSERT INTO programs (site_id, name, command, stop_minutes, enabled) VALUES (1, 'queue', 'x', 10, 1)")
	if _, err := s.db.Exec("UPDATE sites SET spec = ? WHERE id = 1", string(mustJSON(t, withPHP(t, staticSite(t, "a.example"))))); err != nil {
		t.Fatal(err)
	}
	queue, chat := program(t, "queue", "x"), program(t, "chat", "y")
	chat.Apart = true
	is := func(when string, want ...api.Program) {
		t.Helper()
		if list := programList(t, s, 1); !slices.Equal(list.Programs, want) {
			t.Errorf("%s: %+v", when, list.Programs)
		}
	}
	is("from before", queue)
	if _, err := s.AddProgram(t.Context(), 1, 0, chat, false, "Add", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req := appliedPrograms(t, s, JobSucceeded); !slices.Equal(req.Programs, []api.Program{chat}) {
		t.Errorf("request %+v", req)
	}
	is("added", chat, queue)
	for _, apart := range []bool{true, false} {
		queue.Apart = apart
		if _, err := s.ChangeProgram(t.Context(), 1, programList(t, s, 1).Version(), queue, "Change", 0, testTime); err != nil {
			t.Fatal(err)
		}
		if req := appliedPrograms(t, s, JobSucceeded); !slices.Equal(req.Programs, []api.Program{queue}) {
			t.Errorf("request %+v", req)
		}
		is("changed", chat, queue)
	}
}

func TestProgramsAreOnlyForSitesWithPHP(t *testing.T) {
	s := openTemp(t)
	static, err := s.CreateSite(t.Context(), staticSite(t, "static.example"), "Create", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobSucceeded)
	queue := program(t, "queue", "x")
	if _, err := s.AddProgram(t.Context(), static.ID, 0, queue, false, "Add", 0, testTime); !errors.Is(err, ErrNeedsPHP) {
		t.Errorf("a static site: %v", err)
	}
	site := createPHPSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	version, err := s.AddProgram(t.Context(), site.ID, 0, queue, false, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	appliedPrograms(t, s, JobSucceeded)
	without := func(spec *api.SiteSpec) { spec.Kind, spec.PHP = api.KindStatic, nil }
	if _, err := s.UpdateSite(t.Context(), site.ID, site.Version(), without, "Change", 0, testTime); !errors.Is(err, ErrHasPrograms) {
		t.Errorf("a site with a program becomes static: %v", err)
	}
	if _, err := s.DeleteProgram(t.Context(), site.ID, version, queue.Name, "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	for _, status := range []JobStatus{JobQueued, JobFailed} {
		if _, err := s.UpdateSite(t.Context(), site.ID, site.Version(), without, "Change", 0, testTime); !errors.Is(err, ErrHasPrograms) {
			t.Errorf("a program that still goes, its deletion %s: %v", status, err)
		}
		if status == JobQueued {
			appliedPrograms(t, s, JobFailed)
		}
	}
	if _, err := s.ApplyPrograms(t.Context(), site.ID, programList(t, s, site.ID).Version(), "Apply", 0, testTime); err != nil {
		t.Fatal(err)
	}
	appliedPrograms(t, s, JobSucceeded)
	if _, err := s.UpdateSite(t.Context(), site.ID, site.Version(), without, "Change", 0, testTime); err != nil {
		t.Errorf("without any: %v", err)
	}
}
