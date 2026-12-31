package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// ErrSiteBusy means that the last job of a site has not ended, so the site
// cannot be changed yet.
var ErrSiteBusy = errors.New("another change of this site has not ended yet")

// ErrSiteChanged means that a change was made from an earlier version of the site
// than the present one.
var ErrSiteChanged = errors.New("the site was changed meanwhile")

// ErrDomainTaken means that a domain or alias belongs to another site.
type ErrDomainTaken struct {
	Name  ident.Domain
	Owner string // what the other site is called
	// First: Name is only the one with which the other site was created. The server knows it by that, so nobody can create another
	// one with it, but it is free for a site that is there.
	First bool
	// Given means that the other site gave the name up, but the change that does so
	// has not succeeded, so the server may still use it there.
	Given bool
	// Restoring means that no site has the name yet, but one with this domain is being restored.
	Restoring bool
}

func (e *ErrDomainTaken) Error() string {
	if e.Restoring {
		return fmt.Sprintf("%s is being restored from a backup, so no other site can have this name until that has ended", e.Name)
	}
	if e.First {
		return fmt.Sprintf("the site %s was created with the name %s, and the server still knows it by that", e.Owner, e.Name)
	}
	if e.Given {
		return fmt.Sprintf("%s still belongs to the site %s, until a change that takes the name away from it has succeeded", e.Name, e.Owner)
	}
	return fmt.Sprintf("%s already belongs to the site %s", e.Name, e.Owner)
}

// Site is a site as the panel wants it to be.
type Site struct {
	ID   int64
	Spec api.SiteSpec
	Job  Job // the last one that applied or deletes the site
}

// Version identifies the state of the site that a page shows. A change names the
// version it was made from, see UpdateSite. Every change adds a job, so the last
// job tells the versions apart.
func (s Site) Version() int64 { return s.Job.ID }

// Creating reports whether the site is still to be created: no job has succeeded in that yet, so
// it is no wonder if the server does not have it.
func (s Site) Creating() bool {
	if s.Job.Op != api.OpSiteApply || s.Job.Status == JobSucceeded {
		return false
	}
	var req api.SiteApply
	return json.Unmarshal(s.Job.Payload, &req) == nil && !req.Existing
}

// New reports whether the site is still to be created and the server must not have it. Then what it
// has instead was not asked for here, see api.SiteApply and ReplaceSite.
func (s Site) New() bool {
	var req api.SiteApply
	return s.Creating() && json.Unmarshal(s.Job.Payload, &req) == nil && req.New
}

// unfinishedName returns what the site was called before a job that was to give it its present name and has not succeeded, or nil.
func (s Site) unfinishedName() *api.SiteNames {
	var req api.SiteApply
	if s.Status() != SiteAttention || s.Job.Op != api.OpSiteApply || json.Unmarshal(s.Job.Payload, &req) != nil || req.Main != s.Spec.Main {
		return nil // after a failure, the site can be called as before again
	}
	return req.Before
}

// Unnamed reports whether it is not certain yet that the server has the name of the site: the job for that, or the one that creates
// the site, has not succeeded. As long as that is so, nobody can say what another name takes the place of.
func (s Site) Unnamed() bool {
	return s.Status() == SiteAttention && (s.Creating() || s.unfinishedName() != nil)
}

// Restored reports whether the last job was to bring the site back from a backup. Once that has
// ended, the settings, cron jobs, SSH keys, instances of Redis and programs here are those from before. Nothing
// may apply them then: if the site is back, those of the server take their place, see ReplaceSite.
func (s Site) Restored() bool { return s.Job.Op == api.OpSiteRestore }

// SiteStatus is the state of a site for the user.
type SiteStatus string

const (
	SiteWorking   SiteStatus = "working"   // its job waits or runs
	SiteAttention SiteStatus = "attention" // its job did not succeed
	SiteActive    SiteStatus = "active"
	SiteDisabled  SiteStatus = "disabled"
)

// Status follows from the last job. It is not stored, so the two cannot
// disagree.
func (s Site) Status() SiteStatus {
	switch {
	case s.Job.Status == JobQueued || s.Job.Status == JobRunning:
		return SiteWorking
	case s.Job.Status != JobSucceeded:
		return SiteAttention
	case s.Spec.Enabled:
		return SiteActive
	}
	return SiteDisabled
}

// CreateSite stores a new site together with the job that creates it on the
// server, which does nothing if the server has the site already. The error is
// *ErrDomainTaken if another site has one of its names, or if a site with one of them is
// being restored.
//
// This and the methods below do not start the job: see jobs.Queue.Wake.
func (s *Store) CreateSite(ctx context.Context, spec api.SiteSpec, title Title, actorID int64, now time.Time) (Site, error) {
	return s.createSite(ctx, api.SiteApply{SiteSpec: spec, New: true}, title, actorID, now)
}

// TakeOverSite is CreateSite for a site that the server may have already. Somebody has confirmed
// that it gets these settings.
func (s *Store) TakeOverSite(ctx context.Context, spec api.SiteSpec, title Title, actorID int64, now time.Time) (Site, error) {
	return s.createSite(ctx, api.SiteApply{SiteSpec: spec}, title, actorID, now)
}

func (s *Store) createSite(ctx context.Context, req api.SiteApply, title Title, actorID int64, now time.Time) (Site, error) {
	var site Site
	req.Network.NoTarget = false // see insertDone
	spec := req.SiteSpec
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := checkNames(ctx, tx, 0, spec); err != nil {
			return err
		}
		if err := checkRestores(ctx, tx, spec.Domain, siteNames(spec)); err != nil {
			return err
		}
		data, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(req)
		if err != nil {
			return err
		}
		job, err := insertJob(ctx, tx, newJob(api.OpSiteApply, title, payload, actorID), now)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			"INSERT INTO sites (domain, spec, last_job_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
			spec.Domain.String(), string(data), job, millis(now), millis(now))
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := insertNames(ctx, tx, id, spec); err != nil {
			return err
		}
		site, err = siteBy(ctx, tx, "sites.id", id)
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("create site %s: %w", spec.Domain, err)
	}
	return site, nil
}

// UpdateSite changes the spec of a site and adds the job that applies it. change
// gets the stored spec, of which it must leave the domain alone; nil applies the
// site again as it is.
//
// version is the Site.Version that the user saw. If the site has another one by
// now, the error is ErrSiteChanged and nothing happens. The error can also be
// ErrNotFound, ErrSiteBusy, ErrHasRedis, ErrHasPrograms and *ErrDomainTaken.
//
// Names that the site gives up stay its own until the job has succeeded, because the
// server answers for them until then, and goes on to do so if the job fails. If that was to give the site another name, it is called
// as before again then.
func (s *Store) UpdateSite(ctx context.Context, id, version int64, change func(*api.SiteSpec), title Title, actorID int64, now time.Time) (Site, error) {
	return s.updateSite(ctx, id, version, change, false, false, title, actorID, now)
}

// UpdateSiteNoWider is UpdateSite for a form that has not said what the settings open in the network: if the site is off with
// them, the server opens nothing there that it refuses now, see api.SiteApply.
func (s *Store) UpdateSiteNoWider(ctx context.Context, id, version int64, change func(*api.SiteSpec), title Title, actorID int64, now time.Time) (Site, error) {
	return s.updateSite(ctx, id, version, change, false, true, title, actorID, now)
}

// RecreateSite is UpdateSite without a change for a site that the server does not have any more. Its
// job creates the site anew, which that of UpdateSite never does.
func (s *Store) RecreateSite(ctx context.Context, id, version int64, title Title, actorID int64, now time.Time) (Site, error) {
	return s.updateSite(ctx, id, version, nil, true, false, title, actorID, now)
}

func (s *Store) updateSite(ctx context.Context, id, version int64, change func(*api.SiteSpec), create, noWider bool, title Title, actorID int64, now time.Time) (Site, error) {
	var site Site
	err := s.write(ctx, func(tx *sql.Tx) (err error) {
		if site, err = idleSite(ctx, tx, id, version); err != nil {
			return err
		}
		if site.Restored() && !create {
			return ErrSiteChanged
		}
		isNew := create || site.New()
		create = create || site.Creating()
		spec := site.Spec
		if change != nil {
			change(&spec)
		}
		if spec.Domain != site.Spec.Domain {
			return errors.New("the domain of a site cannot change")
		}
		if err := checkNames(ctx, tx, id, spec); err != nil {
			return err
		}
		if err := checkRestores(ctx, tx, ident.Domain{}, newNames(site.Spec, spec)); err != nil {
			return err
		}
		if spec.PHP == nil && site.Spec.PHP != nil {
			if redis, err := redisInstances(ctx, tx, id); err != nil {
				return err
			} else if len(redis) > 0 {
				return ErrHasRedis
			}
			// Also one that still goes: without PHP there would be no tab on which to delete it again.
			if list, err := readPrograms(ctx, tx, id); err != nil {
				return err
			} else if len(list.Programs)+len(list.Going) > 0 {
				return ErrHasPrograms
			}
		}
		data, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sites SET spec = ?, updated_at = ? WHERE id = ?", string(data), millis(now), id); err != nil {
			return err
		}
		if err := insertNames(ctx, tx, id, spec); err != nil {
			return err
		}
		payload, err := json.Marshal(api.SiteApply{SiteSpec: spec, Existing: !create, New: isNew, NoWiderNetwork: noWider && !spec.Enabled, Before: namesBefore(site, spec)})
		if err != nil {
			return err
		}
		site, err = setSiteJob(ctx, tx, id, newJob(api.OpSiteApply, title, payload, actorID), now)
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("update site %d: %w", id, err)
	}
	return site, nil
}

// DeleteSite adds the job that deletes a site from the server. The site stays
// until that has succeeded. For version and the errors see UpdateSite.
func (s *Store) DeleteSite(ctx context.Context, id, version int64, title Title, actorID int64, now time.Time) (Site, error) {
	var site Site
	err := s.write(ctx, func(tx *sql.Tx) (err error) {
		if site, err = idleSite(ctx, tx, id, version); err != nil {
			return err
		}
		data, err := json.Marshal(api.SiteRef{Domain: site.Spec.Domain})
		if err != nil {
			return err
		}
		site, err = setSiteJob(ctx, tx, id, newJob(api.OpSiteDelete, title, data, actorID), now)
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("delete site %d: %w", id, err)
	}
	return site, nil
}

// RestoreSite adds the job that brings a site back that the server does not have any more. What the
// panel has for the site stays until ReplaceSite. For version and the errors see UpdateSite.
func (s *Store) RestoreSite(ctx context.Context, id, version int64, req api.SiteRestore, title Title, actorID int64, now time.Time) (Site, error) {
	var site Site
	err := s.write(ctx, func(tx *sql.Tx) (err error) {
		if site, err = idleSite(ctx, tx, id, version); err != nil {
			return err
		}
		if req.Site != site.Spec.Domain {
			return errors.New("the backup is one of another site")
		}
		if err := checkRestores(ctx, tx, req.Site, namesToRestore(req)); err != nil {
			return err
		}
		data, err := json.Marshal(req)
		if err != nil {
			return err
		}
		site, err = setSiteJob(ctx, tx, id, newJob(api.OpSiteRestore, title, data, actorID), now)
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("restore site %d: %w", id, err)
	}
	return site, nil
}

// RestoreUnlisted adds the job that brings a site back which is not in this database, and was called so in the backup. The error is
// *ErrDomainTaken if it is by now, if another site has its domain, or if it is being restored
// already.
func (s *Store) RestoreUnlisted(ctx context.Context, req api.SiteRestore, called ident.Domain, title Title, actorID int64, now time.Time) (jobID int64, err error) {
	if called != req.Site {
		req.Called = called
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		if err := checkNames(ctx, tx, 0, api.SiteSpec{Domain: req.Site, Main: req.Called}); err != nil {
			return err
		}
		if err := checkRestores(ctx, tx, req.Site, namesToRestore(req)); err != nil {
			return err
		}
		data, err := json.Marshal(req)
		if err != nil {
			return err
		}
		jobID, err = insertJob(ctx, tx, newJob(api.OpSiteRestore, title, data, actorID), now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("restore site %s: %w", req.Site, err)
	}
	return jobID, nil
}

// forgetDeletedSites removes the sites whose deletion has succeeded, and with
// them their names.
func forgetDeletedSites(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sites WHERE EXISTS (
		SELECT 1 FROM jobs WHERE jobs.id = last_job_id AND op = ? AND status = 'succeeded')`, api.OpSiteDelete)
	return err
}

// namesBefore returns what a site is called as long as the job for spec has not succeeded, or nil if that does not change its name.
func namesBefore(site Site, spec api.SiteSpec) *api.SiteNames {
	before := site.Spec.AllNames()
	if names := site.unfinishedName(); names != nil {
		before = *names // that one can still be what the server has, and what the application knows
	}
	if before.Main == spec.Main {
		return nil
	}
	return &before
}

// takeNamesBack gives a site its earlier names again after a job that was to give it another one and has failed. The next change of
// anything would bring the new one along otherwise.
func takeNamesBack(ctx context.Context, tx *sql.Tx, jobID int64) error {
	site, err := siteBy(ctx, tx, "last_job_id", jobID)
	if errors.Is(err, ErrNotFound) || err == nil && site.Job.Op != api.OpSiteApply {
		return nil
	}
	if err != nil {
		return err
	}
	var req api.SiteApply
	if err := json.Unmarshal(site.Job.Payload, &req); err != nil {
		return err
	}
	if req.Before == nil {
		return nil
	}
	data, err := json.Marshal(site.Spec.Called(*req.Before))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sites SET spec = ? WHERE id = ?", string(data), site.ID); err != nil {
		return err
	}
	return releaseNames(ctx, tx, jobID)
}

// releaseNames makes the names available that a site has given up, once this job has
// applied its spec.
func releaseNames(ctx context.Context, tx *sql.Tx, jobID int64) error {
	site, err := siteBy(ctx, tx, "last_job_id", jobID)
	if errors.Is(err, ErrNotFound) || err == nil && site.Job.Op != api.OpSiteApply {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM site_names WHERE site_id = ?", site.ID); err != nil {
		return err
	}
	return insertNames(ctx, tx, site.ID, site.Spec)
}

// Sites returns all sites, sorted by what they are called.
func (s *Store) Sites(ctx context.Context) ([]Site, error) {
	rows, err := s.db.QueryContext(ctx, selectSite)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	defer rows.Close()
	var sites []Site
	for rows.Next() {
		site, err := scanSite(rows)
		if err != nil {
			return nil, fmt.Errorf("list sites: %w", err)
		}
		sites = append(sites, site)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	slices.SortFunc(sites, func(x, y Site) int { return strings.Compare(x.Spec.Name().String(), y.Spec.Name().String()) })
	return sites, nil
}

// SiteByID returns a site, or ErrNotFound.
func (s *Store) SiteByID(ctx context.Context, id int64) (Site, error) {
	return siteBy(ctx, s.db, "sites.id", id)
}

// queryer is a *sql.DB or *sql.Tx.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func siteBy(ctx context.Context, db queryer, column string, id int64) (Site, error) {
	site, err := scanSite(db.QueryRowContext(ctx, selectSite+" WHERE "+column+" = ?", id))
	if err != nil {
		return Site{}, fmt.Errorf("read site with %s %d: %w", column, id, notFound(err))
	}
	return site, nil
}

// idleSite returns a site that can be changed and still has this version.
func idleSite(ctx context.Context, tx *sql.Tx, id, version int64) (Site, error) {
	site, err := siteBy(ctx, tx, "sites.id", id)
	switch {
	case err != nil:
	case site.Version() != version:
		err = ErrSiteChanged
	case site.Status() == SiteWorking:
		err = ErrSiteBusy
	}
	return site, err
}

func setSiteJob(ctx context.Context, tx *sql.Tx, id int64, j NewJob, now time.Time) (Site, error) {
	job, err := insertJob(ctx, tx, j, now)
	if err != nil {
		return Site{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sites SET last_job_id = ? WHERE id = ?", job, id); err != nil {
		return Site{}, err
	}
	return siteBy(ctx, tx, "sites.id", id)
}

func siteNames(spec api.SiteSpec) []ident.Domain {
	return spec.Names()
}

// CheckNames returns the error that CreateSite, for the ID 0, or UpdateSite would return because
// of the names of a spec, for a form that is not to be stored yet.
func (s *Store) CheckNames(ctx context.Context, id int64, spec api.SiteSpec) error {
	err := s.read(ctx, func(tx *sql.Tx) error {
		if err := checkNames(ctx, tx, id, spec); err != nil {
			return err
		}
		created, names := spec.Domain, siteNames(spec)
		if id != 0 {
			site, err := siteBy(ctx, tx, "sites.id", id)
			if err != nil {
				return err
			}
			created, names = ident.Domain{}, newNames(site.Spec, spec)
		}
		return checkRestores(ctx, tx, created, names)
	})
	if err != nil {
		return fmt.Errorf("names of %s: %w", spec.Domain, err)
	}
	return nil
}

// checkNames makes sure that no site but the one with this ID has the names. The
// table would refuse them too, but not say whose they are.
func checkNames(ctx context.Context, tx *sql.Tx, id int64, spec api.SiteSpec) error {
	if id == 0 {
		var other int64
		switch err := tx.QueryRowContext(ctx, "SELECT id FROM sites WHERE domain = ?", spec.Domain.String()).Scan(&other); {
		case err == nil:
			site, err := siteBy(ctx, tx, "sites.id", other)
			if err != nil {
				return err
			}
			if !slices.Contains(siteNames(site.Spec), spec.Domain) { // otherwise it cannot get the name afterwards either
				return &ErrDomainTaken{Name: spec.Domain, Owner: site.Spec.Name().String(), First: true}
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	for _, name := range siteNames(spec) {
		var owner int64
		err := tx.QueryRowContext(ctx, "SELECT site_id FROM site_names WHERE name = ? AND site_id <> ?", name.String(), id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		other, err := siteBy(ctx, tx, "sites.id", owner)
		if err != nil {
			return err
		}
		return &ErrDomainTaken{Name: name, Owner: other.Spec.Name().String(), Given: !slices.Contains(siteNames(other.Spec), name)}
	}
	return nil
}

// newNames returns the names that a site gets with a change.
func newNames(before, after api.SiteSpec) []ident.Domain {
	return slices.DeleteFunc(siteNames(after), func(name ident.Domain) bool { return slices.Contains(siteNames(before), name) })
}

// namesToRestore are the names of a site in its backup, as far as the job knows them.
func namesToRestore(req api.SiteRestore) []ident.Domain {
	if req.Called != (ident.Domain{}) {
		return []ident.Domain{req.Called}
	}
	return []ident.Domain{req.Site}
}

// checkRestores makes sure that no site is being restored that is called by one of these names, or that was created as created, which is
// not set for a site that is there. If the panel does not list that site, only the job knows of it. Whatever came after that job would be
// applied to the restored site.
func checkRestores(ctx context.Context, tx *sql.Tx, created ident.Domain, names []ident.Domain) error {
	rows, err := tx.QueryContext(ctx, "SELECT payload FROM jobs WHERE status IN ('queued', 'running') AND op = ?", api.OpSiteRestore)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return err
		}
		var req api.SiteRestore
		if err := json.Unmarshal(payload, &req); err != nil {
			return err
		}
		if req.Site == created {
			return &ErrDomainTaken{Name: created, Restoring: true}
		}
		for _, name := range namesToRestore(req) {
			if slices.Contains(names, name) {
				return &ErrDomainTaken{Name: name, Restoring: true}
			}
		}
	}
	return rows.Err()
}

// insertNames reserves the names of a site that it does not have yet. checkNames must
// have accepted them.
func insertNames(ctx context.Context, tx *sql.Tx, id int64, spec api.SiteSpec) error {
	for _, name := range siteNames(spec) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO site_names (name, site_id) VALUES (?, ?) ON CONFLICT DO NOTHING", name.String(), id); err != nil {
			return err
		}
	}
	return nil
}

// selectSite selects what scanSite reads.
const selectSite = "SELECT " + jobColumns + ", sites.id, spec FROM sites JOIN jobs ON jobs.id = last_job_id LEFT JOIN users ON users.id = actor_id"

func scanSite(row scanner) (Site, error) {
	var site Site
	var spec string
	job, err := scanJob(row, &site.ID, &spec)
	if err != nil {
		return Site{}, err
	}
	site.Job = job
	if err := json.Unmarshal([]byte(spec), &site.Spec); err != nil {
		return Site{}, fmt.Errorf("the stored spec of site %d: %w", site.ID, err)
	}
	return site, nil
}
