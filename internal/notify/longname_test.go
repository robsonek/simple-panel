package notify_test

import (
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/notify"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/rpc/rpctest"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web"
)

// A site with the longest name that one can have goes the whole way, from what the agent says to the text of the mail: its
// backup fails, it goes missing, comes back and is deleted.
func TestASiteWithTheLongestName(t *testing.T) {
	name := strings.Repeat(strings.Repeat("a", 60)+".", 3) + strings.Repeat("b", api.MaxSiteDomain-3*61-len(".test")) + ".test"
	domain, err := ident.ParseDomain(name)
	if err != nil || len(name) != api.MaxSiteDomain {
		t.Fatalf("%d bytes, %v", len(name), err)
	}
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	hours := func(n int) time.Time { return now.Add(-time.Duration(n) * time.Hour) }
	db, err := store.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	finish := func() {
		t.Helper()
		jobs, err := db.UnfinishedJobs(t.Context())
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%v, %v", jobs, err)
		}
		if _, err := db.StartJob(t.Context(), jobs[0].ID, now); err != nil {
			t.Fatal(err)
		}
		if err := db.FinishJob(t.Context(), jobs[0].ID, store.JobSucceeded, "", now); err != nil {
			t.Fatal(err)
		}
	}
	site, err := db.CreateSite(t.Context(), api.SiteSpec{Domain: domain, User: ident.DeriveSiteUser(domain), Kind: api.KindStatic, Enabled: true, TLS: api.TLSSpec{Mode: api.TLSSelfSigned}}, "x", 0, now)
	if err != nil {
		t.Fatal(err)
	}
	finish()

	there, fails := true, false
	agent := rpc.NewClient(rpctest.Start(t, func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpServerStatus:
			return api.ServerStatus{SSH: api.SSHStatus{Port: 22}, Started: hours(100), Disks: []api.Disk{{Path: "/", Used: 1, Total: 100, Percent: 1}}}, nil
		case api.OpDiskUsage:
			return api.DiskUsage{Looked: now, Disks: []api.DiskUse{{Disk: api.Disk{Path: "/", Used: 1, Total: 100, Percent: 1}}}}, nil
		case api.OpServiceList:
			return api.ServiceList{}, nil
		case api.OpUpdatesList:
			return api.UpdatesList{Refreshed: hours(2), Tried: hours(2), Security: true}, nil
		case api.OpBackupList: // it leaves out a site that it does not have
			list := api.BackupList{Ready: true, Hours: 24, Next: hours(-10)}
			for _, place := range []string{api.BackupLocal, api.BackupRemote} {
				at := api.BackupPlace{Name: place, Address: "/x", Checked: hours(8), LastRun: hours(8), LastSuccess: hours(8), Own: &api.PlaceItself{LastSuccess: hours(8)}}
				if there {
					one := api.BackupSite{Domain: domain, LastSuccess: hours(32)}
					if fails {
						one.Error = "the table orders cannot be read"
						at.Failing = []api.BackupSite{one}
					}
					at.Sites = []api.BackupSite{one}
				}
				list.Places = append(list.Places, at)
			}
			return list, nil
		case api.OpTLSList:
			return api.TLSList{}, nil
		case api.OpFileList:
			return api.FileList{}, nil
		case api.OpFirewallStatus:
			return api.FirewallStatus{Installed: true, Active: true, Incoming: "deny"}, nil
		case api.OpSiteCheck:
			check := api.SiteCheck{Sites: []api.CheckedSite{}}
			if there {
				check.Sites = append(check.Sites, api.CheckedSite{Domain: domain})
			}
			return check, nil
		case api.OpNginxCheck:
			return api.NginxCheck{}, nil
		case api.OpServerSettings:
			return api.ServerSettings{MemoryMB: 8000, SwapMB: 2047, FreeMB: 20000, ClockSynced: true, ClockKnown: true, Database: &api.DatabaseMemory{PoolMB: 1024, DataMB: 700}}, nil
		case api.OpNotifyStatus:
			return api.NotifyStatus{On: true}, nil
		case api.OpServerVersions:
			return api.ServerVersions{}, nil
		case api.OpSiteUsage:
			return api.SiteUsages{Sites: []api.SiteUsage{{Domain: domain}}}, nil
		}
		return nil, nil
	}))
	w := notify.NewWalk(t)
	// looks looks for some hours and wants one mail with these titles, or none.
	looks := func(what, want string) {
		t.Helper()
		var got []string
		for range 40 {
			r, err := web.ServerReport(t.Context(), web.Deps{Store: db, Agent: agent, Log: slog.New(slog.DiscardHandler), Version: "1", Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			r = status.Report{}
			if err := json.Unmarshal(data, &r); err != nil {
				t.Fatal(err)
			}
			if titles, text := w.Look(r); titles != "" {
				if got = append(got, titles); !strings.Contains(text, name) {
					t.Errorf("%s: the mail does not say which site it is about:\n%s", what, text)
				}
			}
			if n := w.OfServer(); n > 0 {
				t.Fatalf("%s: %d problems count for the server: %+v, %+v", what, n, r.Problems, r.Unknown)
			}
		}
		if strings.Join(got, " | ") != strings.ReplaceAll(want, "SITE", name) {
			t.Errorf("%s:\n%q, want\n%q", what, got, want)
		}
	}
	looks("all is well", "")
	fails = true
	looks("its backup fails", "new: The last backup of SITE did not succeed")
	there = false
	looks("it is missing", "new: SITE is not on this server any more; unknown: The last backup of SITE did not succeed")
	there = true
	looks("it is back", "gone: SITE is not on this server any more; still: The last backup of SITE did not succeed")
	if _, err := db.DeleteSite(t.Context(), site.ID, site.Version(), "x", 0, now); err != nil {
		t.Fatal(err)
	}
	finish()
	there = false
	looks("it is deleted", "gone: The last backup of SITE did not succeed")
}
