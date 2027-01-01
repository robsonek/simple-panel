package agent

import (
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// The web process holds the password of the backup repository, so it can put a record of
// its own into a backup and then restore it. checkRecord is the gate that keeps the
// charset, the collation and the password hash of a database in such a record from
// breaking out of the SQL that a restore runs as root: createForRestore writes CHARACTER
// SET and COLLATE without quotes, and the hash goes into IDENTIFIED BY PASSWORD. A crafted
// value must be refused before any of that SQL is built.
func TestACraftedBackupRecordDoesNotInjectSQL(t *testing.T) {
	s := newServer(t)
	d := domain(t, "a.test")
	base := func() *siteRecord {
		return &siteRecord{Version: recordVersion, SiteRecord: api.SiteRecord{
			Spec: phpSite(t, "a.test"), CronJobs: []api.CronJob{}, SSHKeys: []api.SSHKey{},
		}, Databases: []databaseRecord{{
			Name: dbName(t, "shop"), User: dbName(t, "shop"),
			Hash:    "*0000000000000000000000000000000000000000",
			Charset: "utf8mb4", Collation: "utf8mb4_general_ci",
		}}}
	}
	if err := s.checkRecord(base(), d); err != nil {
		t.Fatalf("a valid record is refused: %v", err)
	}
	for _, bad := range []string{
		"utf8; DROP DATABASE mysql", "utf8mb4` WITH GRANT", "utf8'", "a b", "utf8\nx", "utf8/**/x", "", strings.Repeat("a", 65), "UTF8",
	} {
		r := base()
		r.Databases[0].Charset = bad
		if err := s.checkRecord(r, d); err == nil {
			t.Errorf("a backup whose database has the charset %q was accepted for a restore", bad)
		}
		r = base()
		r.Databases[0].Collation = bad
		if err := s.checkRecord(r, d); err == nil {
			t.Errorf("a backup whose database has the collation %q was accepted for a restore", bad)
		}
	}
	for _, bad := range []string{
		"", "*0000", "*" + strings.Repeat("G", 40), "' OR '1'='1", "*" + strings.Repeat("0", 40) + "X", strings.Repeat("0", 41), "*abc",
	} {
		r := base()
		r.Databases[0].Hash = bad
		if err := s.checkRecord(r, d); err == nil {
			t.Errorf("a backup whose database has the password hash %q was accepted for a restore", bad)
		}
	}
}
