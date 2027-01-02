package store

import (
	"context"
	"fmt"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// failedDeletion is the condition for a job of the table jobs that was to delete a database and has not succeeded, as long as
// that matters: the database can be without its user since. It does not any more after another attempt, once the database has
// got a new password, which brings the user back, or once it or its site is gone or was created again. A database is told
// from others by its name and its ID. The audit log has its name behind what the site was called then, which can have changed since: a name
// belongs to one database of the server at a time.
//
// Every lookup in here has an index in schema.sql, and SQLite only takes it for conditions that are written as there.
const failedDeletion = `jobs.op = '` + api.OpDBDrop + `' AND jobs.status IN ('failed', 'interrupted')
	AND json_extract(jobs.payload, '$.Site') IN (SELECT domain FROM sites)
	AND NOT EXISTS (SELECT 1 FROM jobs later WHERE later.op = '` + api.OpDBDrop + `' AND later.id > jobs.id
		AND json_extract(later.payload, '$.Site') = json_extract(jobs.payload, '$.Site')
		AND json_extract(later.payload, '$.Name') = json_extract(jobs.payload, '$.Name')
		AND (later.status = 'succeeded' OR json_extract(later.payload, '$.ID') = json_extract(jobs.payload, '$.ID')))
	AND NOT EXISTS (SELECT 1 FROM jobs gone WHERE gone.op = '` + api.OpSiteDelete + `' AND gone.id > jobs.id AND gone.status = 'succeeded'
		AND json_extract(gone.payload, '$.Domain') = json_extract(jobs.payload, '$.Site'))
	AND NOT EXISTS (SELECT 1 FROM audit WHERE action IN ('` + api.OpDBResetPassword + `', '` + api.OpDBCreate + `') AND result = '` + AuditOK + `'
		AND at > jobs.finished_at AND substr(target, instr(target, ' ') + 1) = json_extract(jobs.payload, '$.Name'))`

// failedDeletions selects those of all sites, for Tidy.
const failedDeletions = "SELECT jobs.id FROM jobs WHERE " + failedDeletion

// deletionsOfSite selects those of one site, and the deletions there that wait or run. It looks only at jobs of this site.
const deletionsOfSite = selectJob + ` WHERE jobs.op = '` + api.OpDBDrop + `' AND json_extract(jobs.payload, '$.Site') = ?
	AND (jobs.status IN ('queued', 'running') OR ` + failedDeletion + `) ORDER BY jobs.id DESC`

// AuditOK is the result of an entry of the audit log about something that has worked.
const AuditOK = "ok"

// DatabaseTarget is what the audit log says a new database or password is about.
func DatabaseTarget(site ident.Domain, name ident.DBName) string {
	return site.String() + " " + name.String()
}

// DatabaseChanges returns the jobs that open the databases of a site to other addresses or close them, the newest first.
func (s *Store) DatabaseChanges(ctx context.Context, domain ident.Domain) ([]Job, error) {
	jobs, err := s.queryJobs(ctx, selectJob+" WHERE op = ? AND json_extract(payload, '$.Site') = ? ORDER BY jobs.id DESC", api.OpDBRemote, domain.String())
	if err != nil {
		return nil, fmt.Errorf("find who was let in to databases of %s: %w", domain, err)
	}
	return jobs, nil
}

// DatabaseInstallations returns the jobs that install the server for a kind of databases, the newest first.
func (s *Store) DatabaseInstallations(ctx context.Context) ([]Job, error) {
	jobs, err := s.queryJobs(ctx, selectJob+" WHERE op = ? ORDER BY jobs.id DESC", api.OpDBInstall)
	if err != nil {
		return nil, fmt.Errorf("find the installations of database servers: %w", err)
	}
	return jobs, nil
}

// DatabaseDeletions returns the jobs that are about to delete a database of a site, and those that have failed in that and
// still matter, the newest first.
func (s *Store) DatabaseDeletions(ctx context.Context, domain ident.Domain) ([]Job, error) {
	jobs, err := s.queryJobs(ctx, deletionsOfSite, domain.String())
	if err != nil {
		return nil, fmt.Errorf("find the deletions of databases of %s: %w", domain, err)
	}
	return jobs, nil
}
