package store

import (
	"context"
	"fmt"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// failedDeletions selects the jobs that were to delete a database and have not succeeded, as long as that matters: the
// database can be without its user since. It does not any more after another attempt, once the database has got a new
// password, which brings the user back, or once it or its site is gone or was created again. A database is told from others
// by its name and its ID: those from before there were IDs all have the same one, see api.Database.
const failedDeletions = `SELECT failed.id FROM jobs failed
	WHERE failed.op = '` + api.OpDBDrop + `' AND failed.status IN ('failed', 'interrupted')
		AND json_extract(failed.payload, '$.Site') IN (SELECT domain FROM sites)
		AND NOT EXISTS (SELECT 1 FROM jobs later WHERE later.op = failed.op AND later.id > failed.id
			AND json_extract(later.payload, '$.Site') = json_extract(failed.payload, '$.Site')
			AND json_extract(later.payload, '$.Name') = json_extract(failed.payload, '$.Name')
			AND (later.status = 'succeeded' OR json_extract(later.payload, '$.ID') = json_extract(failed.payload, '$.ID')))
		AND NOT EXISTS (SELECT 1 FROM jobs gone WHERE gone.op = '` + api.OpSiteDelete + `' AND gone.id > failed.id AND gone.status = 'succeeded'
			AND json_extract(gone.payload, '$.Domain') = json_extract(failed.payload, '$.Site'))
		AND NOT EXISTS (SELECT 1 FROM audit WHERE action IN ('` + api.OpDBResetPassword + `', '` + api.OpDBCreate + `') AND result = '` + AuditOK + `'
			AND at > failed.finished_at AND target = json_extract(failed.payload, '$.Site') || ' ' || json_extract(failed.payload, '$.Name'))`

// AuditOK is the result of an entry of the audit log about something that has worked.
const AuditOK = "ok"

// DatabaseTarget is what the audit log says a new database or password is about.
func DatabaseTarget(site ident.Domain, name ident.DBName) string {
	return site.String() + " " + name.String()
}

// DatabaseDeletions returns the jobs that are about to delete a database of a site, and those that have failed in that and
// still matter, the newest first.
func (s *Store) DatabaseDeletions(ctx context.Context, domain ident.Domain) ([]Job, error) {
	jobs, err := s.queryJobs(ctx, selectJob+` WHERE jobs.op = ? AND json_extract(jobs.payload, '$.Site') = ?
		AND (jobs.status IN ('queued', 'running') OR jobs.id IN (`+failedDeletions+`)) ORDER BY jobs.id DESC`, api.OpDBDrop, domain.String())
	if err != nil {
		return nil, fmt.Errorf("find the deletions of databases of %s: %w", domain, err)
	}
	return jobs, nil
}
