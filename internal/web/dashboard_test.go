package web

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// serverPanel is a panel whose agent says that all is well, until a test changes that.
type serverPanel struct {
	*panel
	status   api.ServerStatus
	settings api.ServerSettings
	services api.ServiceList
	updates  api.UpdatesList
	backups  api.BackupList
	certs    api.TLSList
	files    api.FileList
	firewall api.FirewallStatus
	nginx    api.NginxCheck
	notify   api.NotifyStatus
	broken   map[string]string           // states of sites by domain; "gone" is not on the server
	silent   map[string]bool             // operations that get no answer
	networks map[string]*api.NetworkSpec // of the sites by domain; not known without one, and all are closed without any
	usage    func(*api.DiskUsage)
	measured []api.DiskUsageQuery // what pages have asked to have measured
}

func newServerPanel(t *testing.T) *serverPanel {
	t.Helper()
	p := &serverPanel{panel: sitesPanel(t), silent: map[string]bool{}, broken: map[string]string{}}
	p.now = func() time.Time { return p.time }
	hour := func(n int) time.Time { return p.time.Add(time.Duration(n) * time.Hour) }
	p.status = api.ServerStatus{
		SSH: api.SSHStatus{Port: 22}, MemoryMB: 4000, FreeMB: 1000, CPUs: 2, Load: [3]float64{0.42, 0.5, 0.6}, Boot: "one", Started: hour(-100),
		Disks: []api.Disk{{Path: "/", Used: 40 << 30, Total: 100 << 30, Percent: 41}},
	}
	p.settings, p.notify = goodSettings(), api.NotifyStatus{On: true, Server: "smtp.example.com:587", User: "me", From: "panel@example.com", To: "ola@example.com"}
	for _, name := range []string{api.ServiceNginx, api.ServiceMariaDB, api.ServiceFail2ban, api.ServiceCron} {
		p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: name}, State: api.ServiceRuns, Since: hour(-100)})
	}
	p.firewall = api.FirewallStatus{Installed: true, Active: true, Refuses: true, IPv6: true, Fixed: []api.FixedPort{{Port: "22", Proto: "tcp", Purpose: api.SSHPurpose, Open: true}}}
	p.updates = api.UpdatesList{Refreshed: hour(-2), Tried: hour(-2), Security: true}
	for name, host := range map[string]string{api.SourceSury: "packages.sury.org", api.SourceNginx: "nginx.org", api.SourceMariaDB: "dlm.mariadb.com", api.SourcePanel: "panel.example"} {
		p.updates.Sources = append(p.updates.Sources, api.UpdateSource{Name: name, Host: host, Auto: true, Really: true, Pattern: "x"})
	}
	p.backups = api.BackupList{Ready: true, Hours: 24, Next: hour(10), Places: []api.BackupPlace{
		{Name: api.BackupLocal, Address: "/somewhere", LastRun: hour(-8), LastSuccess: hour(-8), Checked: hour(-50)}, {Name: api.BackupRemote, Address: "/elsewhere", LastRun: hour(-8), LastSuccess: hour(-8), Checked: hour(-50)}}}
	p.certs = api.TLSList{Certificates: []api.UsedCertificate{{NotAfter: hour(24 * 60)}}}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.silent[op] {
			return nil, rpc.Failed("no", nil)
		}
		switch op {
		case api.OpServerStatus:
			return p.status, nil
		case api.OpServerSettings:
			return p.settings, nil
		case api.OpServiceList:
			return p.services, nil
		case api.OpUpdatesList:
			return p.updates, nil
		case api.OpBackupList:
			var query api.BackupQuery
			if err := json.Unmarshal(req, &query); err != nil || query.Site == nil {
				return p.backups, err
			}
			list := p.backups
			list.Places = slices.Clone(list.Places)
			for i := range list.Places {
				at := &list.Places[i]
				for _, one := range append(slices.Clone(at.Sites), at.Failing...) {
					if one.Domain == *query.Site {
						at.Site = &one
					}
				}
				at.Sites = nil
			}
			return list, nil
		case api.OpTLSList:
			return p.certs, nil
		case api.OpFileList:
			return p.files, nil
		case api.OpSiteCheck:
			reach := func(domain ident.Domain) *api.NetworkSpec {
				if p.networks == nil {
					return &api.NetworkSpec{}
				}
				return p.networks[domain.String()]
			}
			check := api.SiteCheck{Sites: []api.CheckedSite{}}
			sites, err := p.Store.Sites(context.Background())
			for _, site := range sites {
				if state := p.broken[site.Spec.Domain.String()]; state != "gone" {
					check.Sites = append(check.Sites, api.CheckedSite{Domain: site.Spec.Domain, State: state, Network: reach(site.Spec.Domain), Text: map[bool]string{true: "MariaDB may not be running."}[state == api.SiteRestoring]})
				}
			}
			return check, err
		case api.OpFirewallStatus:
			return p.firewall, nil
		case api.OpNginxCheck:
			return p.nginx, nil
		case api.OpNotifyStatus:
			return p.notify, nil
		case api.OpServerVersions:
			return api.ServerVersions{Versions: map[string]string{"debian": "13.2", "nginx": "1.28.0"}}, nil
		case api.OpSiteUsage:
			return usageFor(req)
		case api.OpDiskUsage:
			return p.diskUsage(req)
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		}
		return nil, nil
	})
	return p
}

func (p *serverPanel) source(name string) *api.UpdateSource {
	for i := range p.updates.Sources {
		if p.updates.Sources[i].Name == name {
			return &p.updates.Sources[i]
		}
	}
	p.t.Fatalf("no source %s", name)
	return nil
}

func TestTheDashboardIsTheFirstPage(t *testing.T) {
	p := newServerPanel(t)
	p.activeSite("a.example")
	page := p.get("/")
	p.wantSameReport(page)
	wantText(t, "dashboard", page, "Dashboard", "Everything that the panel checks is in order", "3.9 GB", "41%", "Sites 1 active", "Updates Up to date", "Last backup 23 Dec 2026, 02:01 UTC", "Load 0.42 on 2 processors")
	if len(shownOn(page)) > 0 || strings.Contains(page.body, "status-red") || strings.Contains(page.body, "status-orange") || strings.Contains(page.body, "Needs attention") {
		t.Errorf("a warning although all is well: %s", page.text())
	}
	if menu := p.get("/sites"); !strings.Contains(menu.body, `<a href="/">Dashboard</a>`) || !strings.Contains(menu.body, `<a href="/server">Server</a>`) {
		t.Error("the menu has no way there")
	}
}

// serverTrouble is something that the dashboard warns about.
type serverTrouble struct {
	name   string
	change func(p *serverPanel, site store.Site)
	path   string // where its button leads; %d is the site
	want   []string
}

// serverTroubles has one for each thing that can be wrong with a server and a site on it.
func serverTroubles() []serverTrouble {
	return []serverTrouble{
		{"SSH", func(p *serverPanel, _ store.Site) { p.status.SSH.Stale = true }, "", []string{"it has not read them since", "sudo simple-panel setup", "Log in to the server, keep that session open"}},
		{"a guard in the kernel", func(p *serverPanel, _ store.Site) {
			p.status.Unguarded = []api.Unguarded{{About: api.UnguardedKernel, What: "sites can open sockets of unusual kinds: no such program"}, {About: api.UnguardedPorts, What: "sites can open ports"}}
		}, "/server", []string{"The kernel does not keep sites from all that it should", "no such program; sites can open ports.", "sudo systemctl restart simple-panel-agent"}},
		{"a site at the name", func(p *serverPanel, _ store.Site) {
			p.status.Unguarded = []api.Unguarded{{About: api.UnguardedName, What: "systemd tells somebody: a program of the user sp_x has the name"}}
		}, "/server", []string{"A site can learn what this server starts", "Systemd tells somebody: a program of the user sp_x has the name.", "turn that site off", "A restart of the server ends it as well"}},
		{"a start without guards", func(p *serverPanel, _ store.Site) {
			p.status.Unguarded = []api.Unguarded{{About: api.UnguardedStart, What: "when the server started, the unit did not do its work"}}
		}, "/server", []string{"Sites may not have been kept from all that they should", "When the server started, the unit did not do its work.", "sudo systemctl status simple-panel-guard"}},
		{"no rules for the network", func(p *serverPanel, _ store.Site) {
			p.status.NetworkProblem = "the rules for what sites reach in the network could not be brought up to date: no"
		}, "/server", []string{"The rules for what sites reach in the network are missing or out of date", "could not be brought up to date: no.", "and they may not start after a restart of the server", "sudo systemctl status simple-panel-network"}},
		{"sites that do not start", func(p *serverPanel, _ store.Site) {
			p.status.NetworkProblem, p.status.NetworkInPlace, p.status.NetworkIdle = "the rules are there again, but these sites do not start: b.example", true, "b.example"
		}, "/server", []string{"Some sites do not start", "still do not start: b.example. The logs of each site say why."}},
		{"a site of which a file cannot be read", func(p *serverPanel, _ store.Site) {
			p.status.NetworkProblem, p.status.NetworkInPlace = "it cannot be told whether all sites wait for the rules: input/output error", true
		}, "/server", []string{"It is not known whether all sites wait for their rules", "input/output error. The rules are in place."}},
		{"sites that have waited", func(p *serverPanel, _ store.Site) { p.status.NetworkWaited = "a.example, b.example" }, "/server", []string{"Some sites did not start with the server", "could not be loaded: a.example, b.example.", "journalctl --boot --unit=simple-panel-network"}},
		{"a module", func(p *serverPanel, _ store.Site) {
			p.status.Unguarded = []api.Unguarded{{About: api.UnguardedModule, What: "the kernel has the module smc"}}
		}, "/server", []string{"has a module that no site needs", "when the server restarts"}},

		{"nobody gets in to a database", func(p *serverPanel, _ store.Site) {
			p.status.Databases = []api.DatabaseTrouble{{Site: domain("a.example"), Name: "blog"}, {Site: domain("a.example"), Name: "shop"}}
		}, "/sites/1/databases", []string{"Direct access is on, but nobody gets in", "cannot connect to blog and shop. The tab Databases of the site says why.", "Go to the site"}},
		{"somebody may still get in to one", func(p *serverPanel, _ store.Site) {
			p.status.Databases = []api.DatabaseTrouble{{Site: domain("a.example"), Name: "shop", Open: true}}
		}, "/sites/1/databases", []string{"Direct access is off, but somebody may still get in", "may still get in to shop. Do not wait: on the tab Databases of the site, unfold Turn on and choose New password"}},
		{"no backups", func(p *serverPanel, _ store.Site) { p.backups = api.BackupList{} }, "/backups", []string{"makes no backups"}},
		{"old backup", func(p *serverPanel, _ store.Site) { p.backups.Places[0].LastSuccess = p.time.Add(-49 * time.Hour) }, "/backups", []string{"On this server", "more than 48 hours"}},
		{"old hourly backup", func(p *serverPanel, _ store.Site) {
			p.backups.Hours = 1
			p.backups.Places[1].Error = "the bucket is gone"
		}, "/backups", []string{"Remote: the last backup did not succeed", "The bucket is gone", "more than 6 hours old"}},
		{"first backup overdue", func(p *serverPanel, _ store.Site) {
			p.backups.Hours = 6
			p.status.Started = p.time.Add(-13 * time.Hour)
			p.backups.Places[0].LastSuccess, p.backups.Places[0].LastRun = time.Time{}, time.Time{}
		}, "/backups", []string{"more than 12 hours", "no backup of everything has ended here"}},
		{"never a backup", func(p *serverPanel, _ store.Site) {
			p.backups.Places[0].LastSuccess, p.backups.Places[0].LastRun = time.Time{}, time.Time{}
		}, "/backups", []string{"no backup of everything has ended here"}},
		{"failed backup", func(p *serverPanel, _ store.Site) { p.backups.Places[1].Error = "the bucket is gone" }, "/backups", []string{"Remote: the last backup did not succeed.", "The bucket is gone."}},
		{"damaged backup", func(p *serverPanel, _ store.Site) { p.backups.Places[1].CheckError = "pack 12 is damaged" }, "/backups", []string{"pack 12 is damaged"}},
		{"nothing expires", func(p *serverPanel, _ store.Site) { p.backups.Places[1].ExpiryError = "the clock is wrong" }, "/backups", []string{"Remote", "no old one is deleted", "the clock is wrong."}},
		{"no remote", func(p *serverPanel, _ store.Site) { p.backups.Places = p.backups.Places[:1] }, "/backups", []string{"only on this server"}},
		{"no schedule", func(p *serverPanel, _ store.Site) { p.backups.Next = time.Time{} }, "/backups", []string{"No backup is scheduled"}},

		{"certificate", func(p *serverPanel, site store.Site) {
			p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: p.time.Add(13 * 24 * time.Hour)})
		}, "/sites/%d/tls", []string{"a.example", "ends on 5 Jan 2027"}},
		{"expired certificate", func(p *serverPanel, site store.Site) {
			p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: p.time.Add(-time.Hour)})
		}, "/sites/%d/tls", []string{"a.example", "has expired"}},
		{"no certificate", func(p *serverPanel, site store.Site) {
			p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain})
		}, "/sites/%d/tls", []string{"a.example", "no certificate"}},
		{"a certificate that never came", func(p *serverPanel, site store.Site) {
			p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: p.time.Add(1000 * 24 * time.Hour), SelfSigned: true})
		}, "/sites/%d/tls", []string{"a.example has no trusted certificate"}},
		{"certificate of the panel", func(p *serverPanel, _ store.Site) { p.certs.Certificates[0].NotAfter = p.time.Add(24 * time.Hour) }, "", []string{"certificate of the panel", "sudo simple-panel setup"}},

		{"files of an earlier version", func(p *serverPanel, _ store.Site) { p.files.Problems = []string{"fail2ban: no"} }, "/server", []string{"could not be written", "fail2ban: no."}},
		{"something else about files", func(p *serverPanel, _ store.Site) {
			p.files.Notes = []string{"fail2ban does not know the port", "The kernel allows too much"}
		}, "/server", []string{"Something about the files of the panel is not as it should be", "fail2ban does not know the port. The kernel allows too much."}},
		{"disk", func(p *serverPanel, _ store.Site) { p.status.Disks[0].Percent = 90 }, "/server/disk", []string{"90%", "/", "backups on this server stop"}},
		{"PHP", func(p *serverPanel, _ store.Site) { p.time = time.Date(2029, 1, 2, 0, 0, 0, 0, time.UTC); fresh(p) }, "/sites/%d/settings", []string{"a.example", "PHP 8.4 has been at its end of life since 31 Dec 2028"}},
		{"a job that failed", func(p *serverPanel, site store.Site) {
			p.submitApply(site)
			p.finish(store.JobFailed, "nginx rejected it")
		}, "/sites/%d", []string{"a.example", "last change"}},

		{"a mistake in a file for nginx", func(p *serverPanel, _ store.Site) {
			p.nginx.Problem = `nginx: [emerg] unknown directive "gzipp" in /etc/nginx/simple-panel.d/a.example/own.conf:1`
		}, "/server", []string{"nginx cannot start again", "own.conf:1", "sudo simple-panel nginx reload"}},
		{"files of a site", func(p *serverPanel, _ store.Site) { p.broken["a.example"] = api.SiteNoFiles }, "/sites/%d", []string{"The files of a.example are gone", "/var/www/a.example"}},
		{"user of a site", func(p *serverPanel, _ store.Site) { p.broken["a.example"] = api.SiteNoUser }, "/sites/%d", []string{"The system user of a.example is gone"}},
		{"a restore that was cut off", func(p *serverPanel, _ store.Site) { p.broken["a.example"] = api.SiteRestoring }, "/sites/%d", []string{"A restore of a.example was cut off", "MariaDB may not be running"}},
		{"a record that cannot be read", func(p *serverPanel, _ store.Site) { p.broken["a.example"] = api.SiteUnknown }, "/sites/%d", []string{"It is not known how a.example is"}},
		{"a site that only has backups", func(p *serverPanel, site store.Site) {
			p.broken["a.example"] = "gone"
			p.backups.Deleted = []api.DeletedSite{{Domain: site.Spec.Domain, Last: p.time}}
		}, "/sites/%d/backups", []string{"a.example is not on this server any more", "There are backups of it. Restore the site"}},
		{"a site that is not there", func(p *serverPanel, _ store.Site) { p.broken["a.example"] = "gone" }, "/sites/%d", []string{"a.example is not on this server"}},
		{"a site that is not complete", func(p *serverPanel, _ store.Site) { p.broken["a.example"] = api.SiteIncomplete }, "/sites/%d", []string{"a.example was not completely created"}},
		{"a change that was cut off", func(p *serverPanel, _ store.Site) { p.broken["a.example"] = api.SiteCutOff }, "/sites/%d", []string{"The last change of a.example is not finished"}},

		{"service", func(p *serverPanel, _ store.Site) { p.services.Services[1].State = api.ServiceFailed }, "/server", []string{"MariaDB", "does not run"}},
		{"service with an old program", func(p *serverPanel, _ store.Site) {
			p.services.Services[0].OldSince, p.services.Services[0].OldReason = time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC), "nginx rejected the configuration: <b>"
		}, "/server", []string{"nginx still runs the program from before an update", "nginx rejected the configuration: <b>.", "4 Mar 2026, 05:06 UTC", "every 15 minutes"}},
		{"service that is off", func(p *serverPanel, _ store.Site) { p.services.Services[2].State = api.ServiceOff }, "/server", []string{"fail2ban", "turned off"}},
		{"service that does not start again", func(p *serverPanel, _ store.Site) { p.services.Services[1].Disabled = true }, "/server", []string{"MariaDB", "does not start again with the server"}},
		{"a missing service", func(p *serverPanel, _ store.Site) { p.services.Services[1].State = api.ServiceMissing }, "/server", []string{"MariaDB is not installed", "no site reaches its databases on MariaDB", "sudo simple-panel setup"}},
		{"another cron", func(p *serverPanel, _ store.Site) {
			p.services.Services[3].State, p.services.Services[3].Instead = api.ServiceMissing, "cronie"
		}, "/server", []string{"cron was replaced by cronie", "cannot tell whether they do", "sudo apt-get install cron"}},
		{"a missing PHP of a site", func(p *serverPanel, site store.Site) {
			p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceMissing})
		}, "/sites/%d/server", []string{"PHP of a.example is not installed", "Apply the settings of the site again"}},
		{"a service that never ends its start", func(p *serverPanel, _ store.Site) {
			p.services.Services[1].State, p.services.Services[1].Since = api.ServiceStarting, p.time.Add(-11*time.Minute)
		}, "/server", []string{"MariaDB does not come to the end of its start"}},
		{"updates that are held back", func(p *serverPanel, _ store.Site) {
			p.updates.Kept, p.updates.Held, p.updates.KeptSince = []string{"mine", "sudo"}, []string{"mine"}, p.time.Add(-73*time.Hour)
		}, "/server", []string{"Updates of sudo are held back", "since 20 Dec 2026"}},
		{"PHP of a site", func(p *serverPanel, site store.Site) {
			p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceFailed})
		}, "/server", []string{"PHP of a.example", "does not run"}},
		{"restart needed", func(p *serverPanel, _ store.Site) {
			p.status.Reboot = &api.RebootNeeded{Since: p.time, Packages: []string{"linux-image-6.13"}}
		}, "/server", []string{"has to be restarted", "linux-image-6.13"}},

		{"manual mode", func(p *serverPanel, _ store.Site) {
			*p.source("nginx") = api.UpdateSource{Name: "nginx", Host: "nginx.org"}
		}, "/server", []string{"Automatic updates of nginx are turned off", "No update is waiting right now. Security updates from this source wait as well, until somebody installs them on the page Server."}},
		{"manual mode that does not work", func(p *serverPanel, _ store.Site) { p.source("nginx").Auto = false }, "/server", []string{"Automatic updates of nginx are turned off, but go on"}},
		{"automatic mode that does not work", func(p *serverPanel, _ store.Site) { p.source("sury").Really = false }, "/server", []string{"PHP", "not installed by themselves"}},
		{"security updates are off", func(p *serverPanel, _ store.Site) { p.updates.Security = false }, "/server", []string{"Security updates of Debian are not installed by themselves"}},
		{"security updates that do not come", func(p *serverPanel, _ store.Site) {
			p.updates.Overdue, p.updates.OverdueSince = []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7"}, p.time.Add(-73*time.Hour)
		}, "/server", []string{"have been waiting since 20 Dec 2026", "a5 and 2 more", "unattended-upgrades.log"}},
		{"manual mode while all is off", func(p *serverPanel, _ store.Site) {
			*p.source("nginx"), p.updates.Off = api.UpdateSource{Name: "nginx", Host: "nginx.org"}, []string{"apt-daily-upgrade.timer does not run"}
		}, "/server", []string{"Automatic updates of nginx are turned off"}},
		{"manual mode while versions do not go together", func(p *serverPanel, _ store.Site) {
			*p.source("nginx"), p.updates.Unmet = api.UpdateSource{Name: "nginx", Host: "nginx.org"}, true
		}, "/server", []string{"Automatic updates of nginx are turned off"}},
		{"MariaDB that does not answer", func(p *serverPanel, site store.Site) { p.status.Silent = silentMariaDB(site.Spec.Domain.String()) }, "/server",
			[]string{"MariaDB runs, but does not answer", "no site reaches its databases on MariaDB", "sudo journalctl --unit=mariadb"}},
		{"a PostgreSQL that does not answer", func(p *serverPanel, site store.Site) { p.silentPostgres(site.Spec.Domain.String()) }, "/server",
			[]string{"PostgreSQL of a.example runs, but does not answer", "the site cannot reach its databases there"}},
		{"a script that hangs", func(p *serverPanel, _ store.Site) {
			p.updates.Busy, p.updates.Script = true, &api.PackageScript{Package: "mariadb-server", Command: "sh mariadb-server.postinst", Waits: "systemctl start mariadb", PID: "4711", Since: p.time.Add(-2 * time.Hour)}
		}, "/server", []string{"script of the package mariadb-server has been running", "sh mariadb-server.postinst", "systemctl start mariadb", "sudo kill 4711"}},
		{"dpkg that hangs", func(p *serverPanel, _ store.Site) {
			p.updates.Busy, p.updates.Script = true, &api.PackageScript{Command: "/usr/bin/dpkg --unpack x.deb", Since: p.time.Add(-2 * time.Hour)}
		}, "/server", []string{"Work on packages has been going on since", "Do not end dpkg itself"}},
		{"versions that do not go together", func(p *serverPanel, _ store.Site) { p.updates.Unmet = true }, "/server", []string{"versions of some packages do not go together"}},
		{"everything is off", func(p *serverPanel, _ store.Site) { p.updates.Off = []string{"apt-daily-upgrade.timer does not run"} }, "/server", []string{"No updates are installed by themselves", "apt-daily-upgrade.timer"}},
		{"a repository without a signature", func(p *serverPanel, _ store.Site) {
			p.updates.Problems = []api.SourceProblem{{Source: "sury", Message: "Missing key"}}
		}, "/server", []string{"PHP (packages.sury.org)", "Missing key"}},
		{"a repository that was changed", func(p *serverPanel, _ store.Site) {
			p.source("mariadb").Altered = "/etc/apt/sources.list.d/simple-panel-mariadb.sources"
		}, "/server", []string{"simple-panel-mariadb.sources", "sudo simple-panel setup"}},
		{"a repository of the panel that nobody understands", func(p *serverPanel, _ store.Site) {
			*p.source("panel") = api.UpdateSource{Name: "panel", Auto: true, Altered: "/etc/apt/sources.list.d/simple-panel.sources"}
		}, "/server", []string{"simple-panel.sources does not say", "install.sh"}},
		{"a key that ends", func(p *serverPanel, _ store.Site) {
			p.source("nginx").KeyEnds, p.source("nginx").KeyProblem = p.time.Add(20*24*time.Hour), "connection refused"
		}, "/server", []string{"The key of the repository of nginx ends on 12 Jan 2027", "connection refused."}},
		{"old lists", func(p *serverPanel, _ store.Site) {
			p.updates.Refreshed, p.updates.Tried = p.time.Add(-73*time.Hour), p.time.Add(-73*time.Hour)
		}, "/server", []string{"not been looked for since 20 Dec 2026"}},
		{"no lists at all", func(p *serverPanel, _ store.Site) { p.updates.Refreshed, p.updates.Tried = time.Time{}, time.Time{} }, "/server", []string{"Updates were never looked for"}},
		{"half an installation", func(p *serverPanel, _ store.Site) { p.updates.Unfinished = []string{"libc6"} }, "/server", []string{"libc6", "only half installed"}},
		{"an installation that failed", func(p *serverPanel, _ store.Site) {
			p.updates.Last = &api.UpdatesRun{Began: p.time, Ended: p.time, Error: "not installed: nginx"}
		}, "/server", []string{"not installed: nginx"}},
		{"mails that do not go out", func(p *serverPanel, _ store.Site) {
			p.notify.Failing, p.notify.Since, p.notify.Long = "the mail server says no", p.time.Add(-time.Hour), true
		}, "/server", []string{"No mails about problems go out", "Since 23 Dec 2026", "the mail server says no.", "sudo simple-panel notify test"}},
		{"settings of the mails that nobody can read", func(p *serverPanel, _ store.Site) { p.notify = api.NotifyStatus{On: true, Broken: true} }, "/server", []string{"No mails about problems go out", "sudo simple-panel notify setup"}},
		{"nobody looks", func(p *serverPanel, _ store.Site) { p.notify.Stopped = true }, "/server", []string{"Nobody looks for problems to send a mail about", "sudo systemctl enable simple-panel-notify.timer"}},
		{"an installation that was cut off", func(p *serverPanel, _ store.Site) { p.updates.Last = &api.UpdatesRun{Began: p.time} }, "/server", []string{"was cut off"}},
	}
}

func TestTheDashboardWarns(t *testing.T) {
	const link = `href="%s"`
	for _, tt := range serverTroubles() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel() // each case looks at a server of its own in many states
			p := newServerPanel(t)
			site := p.activeSite("a.example")
			tt.change(p, site)
			page := p.get("/")
			wantText(t, tt.name, page, tt.want...)
			p.wantSameReport(page)
			if strings.Contains(page.text(), "is in order") {
				t.Errorf("all is well, too: %s", page.text())
			}
			defer p.wantNothingTakenForGone(nil)
			path := tt.path
			if strings.Contains(path, "%d") {
				path = fmt.Sprintf(path, site.ID)
			}
			if path == "" {
				return
			}
			found := false
			for n := range page.nodes() {
				href, _, _ := strings.Cut(attr(n, "href"), "#")
				found = found || href == path && strings.Contains(attr(n, "class"), "btn")
				// Or it can be solved right here.
				found = found || path == "/server" && slices.Contains([]string{"/server/services/restart", "/server/updates/install"}, attr(n, "action"))
			}
			if !found {
				t.Errorf("no button to "+link, path)
			}
			if path == "/server" || path == diskPath {
				p.wantOnTheServerPage()
			}
		})
	}
}

// inTheLists is how the page Server says by itself what it does not repeat as a warning.
var inTheLists = map[string]string{
	"service-off": "turned off", "service-replaced": "Replaced by", "service-old-program": "Running in the old version",
	"updates-off": "Automatic updates: on, but not for", "updates-held": "Held back:",
}

// leadsTo reports whether a text is where a link to an ID leads: in the element that has it, or in the section of which it
// is the heading.
func leadsTo(page response, id, text string) bool {
	for n := range page.nodes() {
		if attr(n, "id") != id {
			continue
		}
		if n.Data == "h2" {
			n = n.Parent
		}
		for c := range n.Descendants() {
			if c.Type == html.TextNode && strings.Contains(c.Data, text) {
				return true
			}
		}
	}
	return false
}

// buttonOf returns where the button of a warning on the dashboard leads, or "".
func buttonOf(home response, title string) string {
	for n := range home.nodes() {
		if n.Data == "a" && slices.Contains(strings.Fields(attr(n, "class")), "btn") && n.LastChild != nil && n.LastChild.FirstChild != nil && n.LastChild.FirstChild.Data == ": "+title {
			return attr(n, "href")
		}
	}
	return ""
}

// inHTML writes a text as a page does.
func inHTML(t *testing.T, text texts.Text) string {
	t.Helper()
	written, err := texts.English().HTML(text)
	if err != nil {
		t.Fatal(err)
	}
	return string(written)
}

// firstWords are those of a text before a point in time, which is an element of its own.
func firstWords(text texts.Text) string {
	return strings.TrimSpace(timeInText.Split(texts.InEnglish(text), 2)[0])
}

var timeInText = regexp.MustCompile(`\d+ [A-Z][a-z]{2} \d{4}`)

// wantOnTheServerPage makes sure that the page has everything for which the dashboard leads there: what is dangerous on
// top, and the rest in the section to which the link goes, never within something folded whose line does not say it.
func (p *serverPanel) wantOnTheServerPage() {
	p.t.Helper()
	h, err := p.pageHealth(p.t.Context())
	if err != nil {
		p.t.Fatal(err)
	}
	page := p.get("/server")
	_, text, _ := strings.Cut(page.text(), " Server ")
	if len(h.Advice) == 0 && len(h.Warnings) == 0 {
		p.t.Error("there is nothing that the page could show")
	}
	for _, w := range h.Warnings {
		if w.Path != "/server" && w.Path != diskPath {
			continue
		}
		title := inHTML(p.t, w.Title)
		bar := strings.Contains(page.body, "<strong>"+title+".</strong>")
		row := strings.Contains(page.body, "</span></span> "+title+"</summary>")
		switch {
		case w.Kind == "danger" && (!bar || row):
			p.t.Errorf("%s: not on top, or below as well: %s", texts.InEnglish(w.Title), text)
		case w.Kind != "danger" && bar:
			p.t.Errorf("%s: it is on top, and can wait", texts.InEnglish(w.Title))
		case w.Listed && (row || !strings.Contains(strings.ToLower(text), strings.ToLower(inTheLists[w.Key]))):
			p.t.Errorf("%s: no list says it, or it is there twice: %s", texts.InEnglish(w.Title), text)
		case w.Kind != "danger" && !w.Listed && !row:
			p.t.Errorf("%s: not in its section: %s", texts.InEnglish(w.Title), text)
		}
		if w.Section != "" && !leadsTo(page, w.Section, firstWords(w.Title)) && !w.Listed {
			p.t.Errorf("%s: the link of the dashboard leads past it, to %s", texts.InEnglish(w.Title), w.Section)
		}
		if w.Command != "" && !strings.Contains(page.body, html.EscapeString(w.Command)) {
			p.t.Errorf("%s: the command is missing: %s", texts.InEnglish(w.Title), w.Command)
		}
	}
}

// The rows of the services go by the first name of a site, and the warnings by the present one.
func TestTheBarOfASiteWithAnotherNameHasItsButton(t *testing.T) {
	for name, cause := range map[string]func(p *fullSitePanel){
		"does not run":    func(p *fullSitePanel) { p.services.Services[4].State = api.ServiceFailed },
		"does not answer": func(p *fullSitePanel) { p.silentPostgres("shop.example") },
	} {
		p := newCalmSite(t)
		cause(p.fullSitePanel)
		p.isCalledOtherwise()
		for _, path := range []string{"/", "/server"} {
			page := p.get(path)
			_, bar, _ := strings.Cut(page.body, "alert-danger notice")
			if bar, _, _ = strings.Cut(bar, "<section"); !strings.Contains(bar, name) || !strings.Contains(bar, `action="/server/services/restart"`) {
				t.Errorf("%s: no button for a service that %s: %s", path, name, bar)
			}
		}
	}
}

// Who has to do something about a certificate depends on where it is from.
func TestTheWarningAboutACertificateSaysWhereItIsFrom(t *testing.T) {
	const uploaded, ordered = "You have uploaded it", "It is from Let's Encrypt"
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	for _, tt := range []struct {
		mode       string
		selfSigned bool
		want       string
	}{
		{api.TLSLetsEncrypt, false, ordered},
		{api.TLSCustom, false, uploaded},
		{api.TLSCustom, true, uploaded}, // of an authority of somebody's own
		{api.TLSSelfSigned, true, "The server has signed it itself. Apply the settings of the site again"},
		{"", true, "The server has signed it itself. Apply the settings of the site again"},
	} {
		stored, err := p.Store.SiteByID(t.Context(), site.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Store.UpdateSite(t.Context(), site.ID, stored.Version(), func(spec *api.SiteSpec) { spec.TLS.Mode = tt.mode }, "Change", 0, p.time); err != nil {
			t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
		p.certs.Certificates = []api.UsedCertificate{{Site: &site.Spec.Domain, NotAfter: p.time.Add(9 * day), SelfSigned: tt.selfSigned}}
		page := p.get("/")
		wantText(t, tt.mode, page, "The certificate of a.example ends on 1 Jan 2027", tt.want)
		for _, other := range []string{uploaded, ordered, "signed it itself"} {
			if !strings.Contains(tt.want, other) && strings.Contains(page.text(), other) {
				t.Errorf("%q: also %q", tt.mode, other)
			}
		}
	}
	for selfSigned, want := range map[bool]string{false: ordered, true: "The server has signed it itself"} {
		p.certs.Certificates = []api.UsedCertificate{{NotAfter: p.time.Add(9 * day), SelfSigned: selfSigned}}
		wantText(t, "the panel", p.get("/"), "The certificate of the panel ends on 1 Jan 2027", want, "sudo simple-panel setup")
	}
	// Browsers that have trusted it let nobody past the warning at the domain.
	p.certs.Certificates = []api.UsedCertificate{{NotAfter: p.time.Add(-day)}}
	wantText(t, "the panel, expired", p.get("/"), "The certificate of the panel has expired", "The command renews the certificate, or says what is in the way. Only if", "sudo simple-panel setup")
	gone := domain("gone.example") // which the panel does not have
	p.certs.Certificates = []api.UsedCertificate{{Site: &gone, NotAfter: p.time.Add(9 * day)}}
	wantText(t, "a site that the panel does not know", p.get("/"), "If it is from Let's Encrypt, it should have been renewed by now.", "If it is your own, you have to replace it yourself.")
}

// The domain of a site can lead elsewhere while its other names have a certificate. It is a site that nobody opens at its name.
func TestACertificateThatIsNotForTheDomainOfItsSite(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.certs.Certificates = append(p.certs.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: p.time.Add(80 * day), NotForDomain: true})
	const lacks, ends = "a.example has no trusted certificate", "The certificate of a.example ends on"
	page := p.get("/")
	if wantText(t, "the dashboard", page, lacks, "is only for its other names"); strings.Contains(page.text(), ends) {
		t.Errorf("it does not end soon: %s", page.text())
	}
	// It can be so for good, and then its end has to be said as well.
	p.certs.Certificates[1].NotAfter = p.time.Add(2 * day)
	wantText(t, "shortly before the end", p.get("/"), lacks, ends, "should have been renewed")
	p.certs.Certificates[1].NotAfter = p.time.Add(-day)
	wantText(t, "after the end", p.get("/"), lacks, "The certificate of a.example has expired")
}

// fresh moves everything that depends on the time to the present one.
func fresh(p *serverPanel) {
	p.updates.Refreshed, p.updates.Tried = p.time, p.time
	p.certs.Certificates[0].NotAfter = p.time.AddDate(1, 0, 0)
	p.backups.Next = p.time.Add(time.Hour)
	for i := range p.backups.Places {
		p.backups.Places[i].LastRun, p.backups.Places[i].LastSuccess, p.backups.Places[i].Checked = p.time, p.time, p.time
	}
	p.signIn()
}

// submitApply has a site applied again.
func (p *serverPanel) submitApply(site store.Site) {
	p.t.Helper()
	if res := p.post(sitePath(site)+"/apply", "version", p.version()); res.StatusCode != 303 {
		p.t.Fatalf("apply: %d %s", res.StatusCode, res.text())
	}
}

func TestTheDashboardLooksAtTheWaysIn(t *testing.T) {
	for want, change := range map[string]func(*serverPanel){
		"This server has no firewall":                    func(p *serverPanel) { p.firewall = api.FirewallStatus{} },
		"The firewall is off":                            func(p *serverPanel) { p.firewall.Active = false },
		"The firewall lets in whatever no rule is about": func(p *serverPanel) { p.firewall.Refuses = false },
		"No SSH server runs":                             func(p *serverPanel) { p.status.SSH.Down = true },
		"it has not read them since What it accepts":     func(p *serverPanel) { p.status.SSH.Stale = true },
		"Do not have it read them yet":                   func(p *serverPanel) { p.status.SSH.Stale, p.status.SSH.OtherPort = true, true },
		"Nobody can log in to a.example over SSH":        func(p *serverPanel) { p.status.SSH.ShutOut = []ident.Domain{domain("a.example")} },
	} {
		p := newServerPanel(t)
		if page := p.get("/"); strings.Contains(page.text(), want) || !strings.Contains(page.text(), "is in order") {
			t.Errorf("all is well: %s", page.text())
		}
		change(p)
		page := p.get("/")
		wantText(t, want, page, want)
		p.wantSameReport(page)
		if strings.Contains(page.text(), "is in order") {
			t.Errorf("%s: %s", want, page.text())
		}
		p.wantNothingTakenForGone(nil)
	}
}

// What nobody could look at is not in order.
func TestTheDashboardSaysWhatItCannotCheck(t *testing.T) {
	for op, want := range map[string]string{
		api.OpServerStatus:   "the disks",
		api.OpBackupList:     "the backups",
		api.OpTLSList:        "the certificates",
		api.OpUpdatesList:    "the updates",
		api.OpServiceList:    "the services",
		api.OpFileList:       "the files of the panel",
		api.OpFirewallStatus: "the firewall",
		api.OpSiteCheck:      "the sites",
		api.OpNginxCheck:     "the configuration of nginx",
		api.OpServerSettings: "the settings of the server",
	} {
		p := newServerPanel(t)
		p.silent[op] = true
		page := p.get("/")
		wantText(t, op, page, "could not be checked", want)
		p.wantSameReport(page)
		if strings.Contains(page.text(), "is in order") {
			t.Errorf("%s: %s", op, page.text())
		}
	}
	p := newServerPanel(t)
	p.updates.Unknown = "E: Unmet dependencies"
	wantText(t, "pending updates", p.get("/"), "Unmet dependencies")
	p.updates.Looking = true // it is only not known yet
	page := p.get("/")
	wantText(t, "updates that apt is still looking for", page, "could not be checked", "the pending updates", "Unmet dependencies")
	if p.wantSameReport(page); p.serverReport().ExitCode() != 2 {
		t.Errorf("%+v", p.serverReport().Problems)
	}
	p = newServerPanel(t)
	p.status.Disks = nil
	wantText(t, "no disks", p.get("/"), "could not be checked", "the disks")
	p.status.Disks, p.status.UnknownDisks = []api.Disk{{Path: "/", Percent: 41}}, []string{"/var/lib/mysql", "/boot"}
	for _, path := range []string{"/", "/server"} {
		page := p.get(path)
		wantText(t, "some disks, "+path, page, "could not be checked", "the disk with /var/lib/mysql and /boot", "The reason is in the log of the agent", "Disk with /boot Not known")
		if strings.Contains(page.text(), "is in order") || strings.Contains(page.text(), "the disks") {
			t.Errorf("%s: %s", path, page.text())
		}
	}
	p.status.UnknownDisks = nil
	// The same for the number of updates.
	p = newServerPanel(t)
	p.updates.Unmet = true
	*p.source("nginx") = api.UpdateSource{Name: "nginx", Host: "nginx.org"}
	page = p.get("/")
	if wantText(t, "updates", page, "Updates Error: Not known", "How many are waiting is not known"); strings.Contains(page.text(), "None pending") || strings.Contains(page.text(), "No update is waiting") {
		t.Errorf("%s", page.text())
	}
	p.silent[api.OpServerStatus], p.status.Disks = false, nil
	// One reason is enough.
	for _, op := range []string{api.OpFileList, api.OpServerStatus, api.OpBackupList, api.OpTLSList, api.OpUpdatesList, api.OpServiceList} {
		p.silent[op] = true
	}
	page = p.get("/")
	if n := strings.Count(page.text(), "could not be checked"); n != 1 {
		t.Errorf("said %d times: %s", n, page.text())
	}
}

// Only the dashboard asks for all of that.
func TestTheListOfSitesDoesNotWaitForTheDashboard(t *testing.T) {
	p := newServerPanel(t)
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		switch op {
		case api.OpUpdatesList, api.OpServiceList, api.OpTLSList, api.OpBackupList, api.OpFileList, api.OpServerSettings:
			t.Errorf("the list of sites asks for %s", op)
		case api.OpServerStatus:
			return p.status, nil
		case api.OpSiteList:
			return api.SiteList{}, nil
		}
		return nil, nil
	})
	p.get("/sites")
}

// Each reason belongs to what it is about.
func TestTheDashboardDoesNotMixReasons(t *testing.T) {
	p := newServerPanel(t)
	p.status.Disks = nil
	p.files.Looking = true
	page := p.get("/")
	wantText(t, "/", page, "could not be checked", "the disks: The reason is in the log of the agent.", "the files of the panel: The agent has started")
	if n := strings.Count(page.text(), "could not be checked"); n != 1 {
		t.Errorf("said %d times", n)
	}
	p.files.Notes = []string{"x"}
	if text := p.get("/").text(); strings.Contains(text, "could not be written") {
		t.Errorf("%s", text)
	}
}

// Nobody notices a mistake until nginx starts again, and then the panel is gone as well.
func TestAMistakeForNginxIsOnTheServerPage(t *testing.T) {
	p := newServerPanel(t)
	if page := p.get("/server"); strings.Contains(page.body, "alert-") {
		t.Error("a section about nginx although all is well")
	}
	p.nginx.Problem = "nginx: [emerg] unexpected end of file in /etc/nginx/simple-panel.d/a.example/own.conf:3"
	page := p.get("/server")
	if wantText(t, "server", page, "nginx cannot start again", "own.conf:3", "nginx reload"); !strings.Contains(page.body, "alert-danger") {
		t.Errorf("%s", page.body)
	}
	if buttonOf(p.get("/"), "nginx cannot start again with its present files") != "/server" {
		t.Error("the dashboard does not lead there")
	}
	p.nginx = api.NginxCheck{Unknown: "It is still being tested."}
	for _, path := range []string{"/", "/server"} {
		page := p.get(path)
		if wantText(t, path, page, "the configuration of nginx", "It is still being tested."); strings.Contains(page.text(), "is in order") {
			t.Errorf("%s: %s", path, page.text())
		}
	}
}

// The first page after the setup must not begin with a warning that goes away by itself.
func TestANewServerLooksForUpdatesSoon(t *testing.T) {
	p := newServerPanel(t)
	p.updates.Refreshed, p.updates.Tried, p.updates.Soon = time.Time{}, time.Time{}, true
	page := p.get("/")
	if wantText(t, "dashboard", page, "Updates Not known yet", "Nothing needs you right now."); len(shownOn(page)) > 0 || strings.Contains(page.text(), "is in order") {
		t.Errorf("dashboard: %s", page.text())
	}
	wantText(t, "server", p.get("/server"), "The server looks for updates in a few minutes")
	p.updates.Soon = false
	wantText(t, "later", p.get("/"), "Updates were never looked for")
}

// Nothing beside a site says that it is active if it is not.
func TestNoGreenLabelForABrokenSite(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	for state, want := range map[string]string{api.SiteNoFiles: "Files are gone", api.SiteNoUser: "Its user is gone", "gone": "Not on the server", api.SiteIncomplete: "Not complete", api.SiteCutOff: "Not complete", api.SiteRestoring: "Being put back", api.SiteUnknown: "Not known"} {
		p.broken["a.example"] = state
		for _, path := range []string{"/sites", sitePath(site), sitePath(site) + "/cron"} {
			page := p.get(path)
			if wantText(t, state+", "+path, page, want); strings.Contains(page.body, ">Active<") {
				t.Errorf("%s: %s is active: %s", state, path, page.text())
			}
		}
	}
	// It is being changed, or the server does not say.
	p.broken["a.example"] = api.SiteBusy
	wantText(t, "busy", p.get("/sites"), "Active")
	p.broken["a.example"] = ""
	p.silent[api.OpSiteCheck] = true
	wantText(t, "no answer", p.get("/sites"), "Active", "It could not be checked whether these sites are complete on the server")
	wantText(t, "no answer, its page", p.get(sitePath(site)+"/cron"), "Active, not checked")
	// A job is about to change that.
	p.silent[api.OpSiteCheck] = false
	p.submitApply(site)
	p.broken["a.example"] = "gone"
	for _, path := range []string{"/", "/sites"} {
		if text := p.get(path).text(); strings.Contains(text, "not on this server") || strings.Contains(text, "Not on the server") {
			t.Errorf("%s, while a job is at work: %s", path, text)
		}
	}
	// Its creation has failed, which the page says anyway.
	p.finish(store.JobSucceeded, "")
	p.createSite("domain", "b.example")
	p.broken["b.example"], p.broken["a.example"] = "gone", ""
	p.finish(store.JobFailed, "nginx rejected it")
	page := p.get("/")
	if wantText(t, "a creation that failed", page, "b.example needs attention"); strings.Contains(page.text(), "not on this server") {
		t.Errorf("two warnings for one thing: %s", page.text())
	}
	p.broken["b.example"] = api.SiteIncomplete
	page = p.get("/")
	if wantText(t, "a creation that was cut off", page, "b.example was not completely created"); strings.Contains(page.text(), "needs attention") {
		t.Errorf("two warnings for one thing: %s", page.text())
	}
}
