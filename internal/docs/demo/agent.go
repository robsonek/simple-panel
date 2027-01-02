package demo

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// This file has the server of the demo, as the agent would describe it. What the panel has asked
// for is there: the answers come from its database wherever they can, so that the two agree.

// digest makes up a number that is the same in every run.
func digest(what ...string) [sha256.Size]byte { return sha256.Sum256([]byte(strings.Join(what, "\n"))) }

// agent answers what the pages ask for, and nothing else.
type agent struct {
	db *store.Store

	mu     sync.Mutex
	failed error // what it could not answer
}

func (a *agent) answer(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
	result, err := a.result(op, req)
	if err != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.failed = errors.Join(a.failed, fmt.Errorf("the agent of the demo: %s: %w", op, err))
	}
	return result, err
}

func (a *agent) failure() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.failed
}

func (a *agent) result(op string, req json.RawMessage) (any, error) {
	// All requests about one site name it in one of these ways.
	var about struct {
		Domain, Site *ident.Domain
		ID           int64
		Kind         string
	}
	if err := json.Unmarshal(req, &about); err != nil {
		return nil, err
	}
	sites, err := a.db.Sites(context.Background())
	if err != nil {
		return nil, err
	}
	switch op {
	case api.OpServerStatus:
		return serverStatus(), nil
	case api.OpServerSettings:
		return settings(), nil
	case api.OpDiskUsage:
		return diskUsage(sites), nil
	case api.OpServiceList:
		return services(sites), nil
	case api.OpUpdatesList:
		return updates(), nil
	case api.OpNginxCheck:
		return api.NginxCheck{}, nil
	case api.OpNotifyStatus:
		return api.NotifyStatus{On: true, Server: "smtp.example.com:587", User: "panel@example.com", From: "panel@example.com", To: "you@example.com", LastMail: now.Add(-50 * time.Hour)}, nil
	case api.OpFileList:
		return api.FileList{}, nil
	case api.OpPHPList:
		return installedPHP(), nil
	case api.OpTLSList:
		return certificates(sites), nil
	case api.OpSiteList:
		var query api.SiteListQuery
		list := api.SiteList{Sites: []api.SiteRecord{}}
		if err := json.Unmarshal(req, &query); err != nil {
			return nil, err
		}
		for _, site := range sites {
			if !slices.Contains(query.Except, site.Spec.Domain) {
				list.Sites = append(list.Sites, api.SiteRecord{Spec: site.Spec})
			}
		}
		return list, nil
	case api.OpSiteCheck:
		check := api.SiteCheck{Sites: []api.CheckedSite{}}
		for _, site := range sites {
			check.Sites = append(check.Sites, api.CheckedSite{Domain: site.Spec.Domain, Network: &site.Spec.Network})
		}
		return check, nil
	case api.OpFirewallStatus:
		return a.firewall()
	case api.OpBackupList:
		if about.Site == nil {
			list := backups("")
			for i := range list.Places {
				at := &list.Places[i]
				for _, site := range sites {
					at.Sites = append(at.Sites, api.BackupSite{Domain: site.Spec.Domain, LastSuccess: at.LastSuccess, LastSaved: at.LastSuccess})
				}
			}
			return list, nil
		}
		return backups(about.Site.String()), nil
	}

	name := cmp.Or(about.Domain, about.Site)
	if name == nil {
		return nil, errors.New("it has no answer")
	}
	i := slices.IndexFunc(sites, func(site store.Site) bool { return site.Spec.Domain == *name })
	if i < 0 {
		return nil, fmt.Errorf("there is no site %s", name)
	}
	site := sites[i]
	switch op {
	case api.OpSiteStatus:
		return api.SiteState{Exists: true, Applied: site.Spec.Fingerprint()}, nil
	case api.OpSiteNetwork:
		return network(site.Spec), nil
	case api.OpSiteCloudflare:
		names := api.CloudflareNames{}
		for _, name := range namesOf(site.Spec) {
			names.Elsewhere = append(names.Elsewhere, api.NameAddresses{Name: name, Addresses: serverAddresses})
		}
		return names, nil
	case api.OpTLSStatus:
		return certificateOf(site.Spec), nil
	case api.OpDBList:
		return databases(site.Spec), nil
	case api.OpLogsTail:
		return requests(site.Spec, about.Kind)
	case api.OpSSHKeysStatus:
		return a.keys(site)
	case api.OpRedisStatus:
		return a.redis(site)
	case api.OpProgramsStatus:
		return a.programs(site)
	case api.OpProgramOutput:
		return a.programOutput(site)
	case api.OpCronStatus:
		return a.cron(site)
	case api.OpCronOutput:
		return a.cronOutput(site, about.ID)
	}
	return nil, errors.New("it has no answer")
}

const gigabyte = 1 << 30

func serverStatus() api.ServerStatus {
	return api.ServerStatus{
		SSH: api.SSHStatus{Port: 22, Passwords: true}, MemoryMB: 7940, FreeMB: 4710, Load: [3]float64{0.42, 0.36, 0.31}, CPUs: 4,
		Disks: []api.Disk{{Path: "/", Used: 61 * gigabyte, Total: 157 * gigabyte, Percent: 41, Free: 88 * gigabyte, Files: 1_240_518, FreeFiles: 9_245_242}},
		Boot:  "demo", Started: at(time.November, 27, 4, 2), Panel: domain(panelDomain),
	}
}

// diskUsage has more in the files than the backups have: logs and caches are not in those.
func diskUsage(sites []store.Site) api.DiskUsage {
	const megabyte = 1 << 20
	var uses []api.DiskUse
	for i, site := range sites {
		use := api.DiskUse{Name: site.Spec.Domain.String(), Time: now, Days: 7, Grown: int64(i*i) * 170 * megabyte,
			Parts: map[string]int64{api.UseFiles: (int64(i*i)*400 + 640) * megabyte, api.UseLogs: int64(i+1) * 38 * megabyte}}
		if site.Spec.Kind != api.KindPHP {
			use.Parts[api.UseFiles], use.Grown = 84*megabyte, 0
		}
		for _, db := range databases(site.Spec).Databases {
			if db.Kind == api.PostgreSQL {
				use.Parts[api.UsePostgreSQL] = db.Size + 56*megabyte
				continue
			}
			use.Parts[api.UseDatabases] += db.Size * 5 / 4
		}
		uses = append(uses, use)
	}
	return api.DiskUsage{Uses: append(uses, api.DiskUse{Name: api.UseBackups, Time: now, Parts: map[string]int64{api.UseBackups: 23 * gigabyte}, Days: 7, Grown: 1400 * megabyte},
		api.DiskUse{Name: api.UseMariaDB, Time: now, Parts: map[string]int64{api.UseMariaDB: 310 * megabyte}})}
}

func settings() api.ServerSettings {
	return api.ServerSettings{ClockSynced: true, ClockKnown: true, Zone: zone, Access: &api.PanelAccess{}}
}

// network says what a site was refused. The shop has tried to send a mail through a mail server on this server.
func network(spec api.SiteSpec) api.SiteNetwork {
	answer := api.SiteNetwork{Applied: spec, Rules: api.NetworkRulesLoaded, Since: at(time.November, 27, 4, 2)}
	if spec.Domain.String() == shopSite {
		answer.Refused = []api.NetworkNote{{First: at(time.December, 20, 18, 2), Port: must(ident.ParsePort("25")), Protocols: []string{"tcp"}}}
	}
	return answer
}

func services(sites []store.Site) api.ServiceList {
	started := at(time.November, 27, 4, 2)
	list := []api.ServiceState{
		{ServiceRef: api.ServiceRef{Name: api.ServiceNginx}, State: api.ServiceRuns, Since: at(time.December, 9, 6, 24)},
		{ServiceRef: api.ServiceRef{Name: api.ServiceMariaDB}, State: api.ServiceRuns, Since: at(time.December, 15, 7, 35)},
		{ServiceRef: api.ServiceRef{Name: api.ServiceFail2ban}, State: api.ServiceRuns, Since: started},
		{ServiceRef: api.ServiceRef{Name: api.ServiceCron}, State: api.ServiceRuns, Since: started},
	}
	for _, site := range sites {
		if site.Spec.PHP == nil || !site.Spec.Enabled {
			continue
		}
		since := at(time.December, 12, 6, 31)
		if site.Spec.Domain.String() == shopSite {
			since = at(time.December, 21, 9, 17)
		}
		list = append(list, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns, Since: since})
	}
	for _, site := range sites {
		if site.Spec.Domain.String() == blogSite { // which has a database there, see below
			list = append(list, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePostgreSQL, Site: &site.Spec.Domain}, State: api.ServiceRuns, Since: at(time.December, 12, 6, 31)})
		}
	}
	return api.ServiceList{Services: list}
}

func updates() api.UpdatesList {
	source := func(name, host string) api.UpdateSource {
		return api.UpdateSource{Name: name, Host: host, Auto: true, Really: true}
	}
	const oldPHP, newPHP = "8.4.15-1+0~20261120.42+debian13~1.gbp1a2b3c", "8.4.16-1+0~20261218.43+debian13~1.gbp4d5e6f"
	return api.UpdatesList{
		Pending: []api.Update{
			{Name: "libssl3t64", From: "3.5.4-1~deb13u1", To: "3.5.4-1~deb13u2", Source: api.SourceSecurity},
			{Name: "openssl", From: "3.5.4-1~deb13u1", To: "3.5.4-1~deb13u2", Source: api.SourceSecurity},
			{Name: "nginx", From: "1.29.4-1~trixie", To: "1.29.5-1~trixie", Source: api.SourceNginx},
			{Name: "php8.4-cli", From: oldPHP, To: newPHP, Source: api.SourceSury},
			{Name: "php8.4-common", From: oldPHP, To: newPHP, Source: api.SourceSury},
			{Name: "php8.4-fpm", From: oldPHP, To: newPHP, Source: api.SourceSury},
		},
		Refreshed: at(time.December, 21, 6, 12), Tried: at(time.December, 21, 6, 12), Security: true,
		Sources: []api.UpdateSource{
			source(api.SourceNginx, "nginx.org"), source(api.SourceSury, "packages.sury.org"),
			source(api.SourceMariaDB, "dlm.mariadb.com"), source(api.SourcePostgreSQL, "apt.postgresql.org"),
			source(api.SourceRedis, "packages.redis.io"), source(api.SourcePanel, "robsonek.github.io"),
		},
		Last: &api.UpdatesRun{
			Sources: []string{api.SourceMariaDB}, Began: at(time.December, 15, 7, 35), Ended: at(time.December, 15, 7, 36),
			Updates: []api.Update{{Name: "mariadb-server", From: "1:11.8.4+maria~deb13", To: "1:11.8.5+maria~deb13", Source: api.SourceMariaDB}},
		},
	}
}

func installedPHP() api.PHPList {
	usual := []string{"bcmath", "curl", "gd", "igbinary", "intl", "mbstring", "mysql", "opcache", "readline", "redis", "sqlite3", "xml", "zip"}
	return api.PHPList{
		Versions: []ident.PHPVersion{must(ident.ParsePHPVersion("8.4")), must(ident.ParsePHPVersion("8.5"))},
		Extensions: map[string][]string{
			"8.4": slices.Sorted(slices.Values(append([]string{"imagick", "pgsql"}, usual...))),
			"8.5": usual,
		},
		Broken: []ident.PHPVersion{}, Outdated: map[string][]string{}, GhostscriptKnown: true,
		Packages: map[string]api.PHPPackage{
			"7.4": {Version: "7.4.33", Built: at(time.December, 15, 18, 32)},
			"8.0": {Version: "8.0.30", Built: at(time.December, 15, 19, 5)},
			"8.1": {Version: "8.1.34", Built: at(time.December, 15, 19, 40)},
			"8.2": {Version: "8.2.37", Built: at(time.December, 14, 9, 12)},
			"8.3": {Version: "8.3.38", Built: at(time.December, 18, 8, 25)},
			"8.4": {Version: "8.4.15", Built: at(time.November, 20, 7, 48)},
			"8.5": {Version: "8.5.14", Built: at(time.December, 18, 9, 30)},
			"8.6": {Version: "8.6.1", Built: at(time.December, 18, 10, 2)},
		},
	}
}

// wikiEnds is when the certificate ends that somebody has uploaded, which the dashboard warns of.
var wikiEnds = at(time.December, 30, 12, 0)

// ends is when the certificate of a site ends. Let's Encrypt gives one for 90 days, and it is
// renewed a month before its end.
func ends(name string) time.Time {
	if name == wikiSite {
		return wikiEnds
	}
	if name == appSite {
		return at(time.December, 18, 7, 6).AddDate(0, 0, 90)
	}
	days := 34 + int(digest("certificate", name)[0])%50
	return time.Date(now.Year(), now.Month(), now.Day()+days, 5, 12, 0, 0, time.UTC)
}

func certificates(sites []store.Site) api.TLSList {
	list := api.TLSList{Certificates: []api.UsedCertificate{{NotAfter: ends(panelDomain)}}}
	for _, site := range sites {
		if site.Spec.Enabled {
			list.Certificates = append(list.Certificates, api.UsedCertificate{Site: &site.Spec.Domain, NotAfter: ends(site.Spec.Domain.String())})
		}
	}
	return list
}

// fingerprint is that of the certificate of a site.
func fingerprint(name string) string {
	var pairs []string
	for _, b := range digest("certificate", name) {
		pairs = append(pairs, fmt.Sprintf("%02X", b))
	}
	return strings.Join(pairs, ":")
}

func certificateOf(spec api.SiteSpec) api.TLSState {
	name := spec.Domain.String()
	cert := api.Certificate{Source: spec.TLS.Mode, Names: namesOf(spec), Issuer: "R12, Let's Encrypt", NotBefore: ends(name).AddDate(0, 0, -90), NotAfter: ends(name), Fingerprint: fingerprint(name)}
	state := api.TLSState{Mode: spec.TLS.Mode, Certificate: &cert, Redirect: spec.Enabled}
	for _, name := range namesOf(spec) {
		state.Names = append(state.Names, api.TLSName{Name: name, Covered: true})
	}
	if spec.TLS.Mode == api.TLSCustom {
		cert.Issuer, cert.NotBefore = "Example Issuing CA, Example Trust Services", ends(name).AddDate(-1, 0, 0)
		state.Uploaded = &cert
		return state
	}
	state.Checked = cert.NotBefore.Add(time.Hour)
	return state
}

// reachBlog is who reaches the database of the blog without SSH.
var reachBlog = []netip.Prefix{netip.MustParsePrefix("203.0.113.9/32"), netip.MustParsePrefix("2001:db8:1:2::/64")}

// reachStats is the same for its database in PostgreSQL, which has this port.
var reachStats = []netip.Prefix{netip.MustParsePrefix("198.51.100.24/32")}

const statsPort = "20000"

func databases(spec api.SiteSpec) api.DBList {
	name := spec.Domain.String()
	size, ok := map[string]int64{blogSite: 188_416_000, shopSite: 641_728_512, wikiSite: 97_320_960, autumnSite: 2_834_432}[name]
	if !ok {
		return api.DBList{Connections: 75, NextConnections: 75}
	}
	db := must(ident.ParseDBName(strings.ReplaceAll(name, ".", "_")))
	list := api.DBList{
		Databases:   []api.Database{{Name: db, User: db, ID: "1", Passwords: 1, Size: size}},
		Connections: 75, NextConnections: 75, PostgresConnections: 97,
	}
	if name == blogSite {
		list.Databases[0].Remote = &api.RemoteAccess{From: reachBlog, Passwords: 1}
		other := must(ident.ParseDBName("stats"))
		list.Databases = append(list.Databases, api.Database{Name: other, User: other, Kind: api.PostgreSQL, ID: "2", Passwords: 1, Size: 13_002_342,
			Remote: &api.RemoteAccess{From: reachStats, ReadOnly: true, Passwords: 1}})
		list.PostgresPort, list.PostgresCertificate = 20000, "a file that the demo does not have"
		list.Certificate = "a file that the demo does not have"
		list.Postgres = true
	}
	return list
}

func (a *agent) keys(site store.Site) (status api.SSHKeysStatus, err error) {
	list, err := a.db.SSHKeys(context.Background(), site.ID)
	for _, key := range list.Keys {
		status.Keys = append(status.Keys, api.PresentKey{ID: key.Key.Fingerprint(), Name: key.Name})
	}
	status.Closed = len(status.Keys) == 0
	return status, err
}

// redis says that all instances are there. The cache is full, as a cache is after some weeks.
func (a *agent) redis(site store.Site) (api.RedisStatus, error) {
	const megabyte = 1 << 20
	list, err := a.db.Redis(context.Background(), site.ID)
	status := api.RedisStatus{Version: "8.12.2"}
	for _, instance := range list.Instances {
		one := api.RedisInstanceStatus{RedisInstance: instance, State: api.ServiceRuns, Socket: api.RedisSocket(site.Spec.User, instance.Name),
			LimitBytes: int64(instance.MemoryMB) * megabyte, UsedBytes: 21_390_000}
		if !instance.Refuse {
			one.UsedBytes, one.Evicted = one.LimitBytes*99/100, 18_264
		}
		status.Instances = append(status.Instances, one)
	}
	return status, err
}

func (a *agent) firewall() (api.FirewallStatus, error) {
	list, err := a.db.Firewall(context.Background())
	status := api.FirewallStatus{Installed: true, Active: true, Refuses: true, IPv6: true,
		Fixed: []api.FixedPort{
			{Port: "22", Proto: "tcp", Purpose: api.SSHPurpose, Open: true},
			{Port: "80", Proto: "tcp", Purpose: "Websites", Open: true},
			{Port: "443", Proto: "tcp", Purpose: "Websites and the panel", Open: true},
			{Port: "443", Proto: "udp", Purpose: "Websites with HTTP/3", Open: true},
			{Port: api.MariaDBPort, Proto: "tcp", Purpose: api.DatabasesPurpose, Open: true},
			{Port: statsPort, Proto: "tcp", Purpose: api.DatabasesPurpose, Open: true},
		},
		Databases: reachBlog, DatabaseSites: []ident.Domain{domain(blogSite)},
		PostgresPorts: []string{statsPort}, Postgres: []api.OpenPostgres{{Port: statsPort, Site: domain(blogSite), From: reachStats}},
		Services: []api.Service{
			{Port: "22", Proto: "tcp", Program: "sshd"}, {Port: "80", Proto: "tcp", Program: "nginx"}, {Port: "443", Proto: "tcp", Program: "nginx"},
			{Port: "443", Proto: "udp", Program: "nginx"}, {Port: "3000", Proto: "tcp", Program: "node", Local: true}, {Port: "3306", Proto: "tcp", Program: "mariadbd"}, {Port: statsPort, Proto: "tcp", Program: "postgres"},
			{Port: "8025", Proto: "tcp", Program: "mailpit"}, {Port: "9100", Proto: "tcp", Program: "node_exporter"},
		},
	}
	status.Rules = list.Rules()
	return status, err
}

// The backups of everything begin every six hours, and all of them succeed.
var lastBackup = at(time.December, 21, 6, 0)

const (
	localBackups  = "/var/backups/simple-panel"
	remoteBackups = "s3:https://s3.example.com/backups/" + panelDomain
	keptDays      = 30
)

func snapshot(name, place string, when time.Time, reason string) api.BackupSnapshot {
	id := digest("backup", name, place, when.String())
	// The files of a site grow little by little.
	size := int64(24_000_000) + int64(digest("size", name)[0])*3_100_000 + (when.Unix()-now.AddDate(0, -2, 0).Unix())*7
	return api.BackupSnapshot{Place: place, ID: hex.EncodeToString(id[:]), Time: when, Size: size, Reason: reason}
}

// restoredFrom is the backup that was put back into the blog.
var restoredFrom = snapshot(blogSite, api.BackupLocal, at(time.December, 3, 12, 0).Add(41*time.Second), "")

// backups is what is known about all backups, or also about those of one site.
func backups(name string) api.BackupList {
	place := func(name, address string, took time.Duration) api.BackupPlace {
		return api.BackupPlace{Name: name, Address: address, LastRun: lastBackup.Add(took), LastSuccess: lastBackup.Add(took), Checked: at(time.December, 20, 0, 9)}
	}
	list := api.BackupList{Ready: true, Keep: api.BackupKeep{Days: keptDays, Weeks: 8, Months: 12}, Hours: 6, Next: lastBackup.Add(6 * time.Hour),
		Places: []api.BackupPlace{place(api.BackupLocal, localBackups, 52*time.Second), place(api.BackupRemote, remoteBackups, 3*time.Minute)},
		Deleted: []api.DeletedSite{{Domain: domain(goneSite), Last: at(time.December, 11, 16, 30),
			Places: []string{api.BackupLocal, api.BackupRemote}, Expires: true}},
	}
	if name == "" {
		return list
	}
	add := func(place string, when time.Time, reason string) {
		list.Snapshots = append(list.Snapshots, snapshot(name, place, when, reason))
	}
	// Those of three days, and then one for each day.
	for when := lastBackup; when.After(now.AddDate(0, 0, -keptDays)); when = when.Add(-6 * time.Hour) {
		if now.Sub(when) < 3*24*time.Hour || when.Hour() == 0 {
			add(api.BackupRemote, when.Add(2*time.Minute+9*time.Second), "")
			add(api.BackupLocal, when.Add(41*time.Second), "")
		}
	}
	if name == blogSite {
		list.LastRestore = &api.BackupRestored{Began: at(time.December, 3, 15, 22), Ended: at(time.December, 3, 15, 23)}
		add(api.BackupLocal, at(time.December, 3, 15, 22), api.BackupBeforeRestore)
	}
	first := map[string]time.Time{appSite: at(time.December, 17, 13, 52)}[name]
	last := now
	if name == goneSite {
		last = list.Deleted[0].Last
		add(api.BackupRemote, last, api.BackupBeforeDeletion)
		add(api.BackupLocal, last, api.BackupBeforeDeletion)
	}
	list.Snapshots = slices.DeleteFunc(list.Snapshots, func(b api.BackupSnapshot) bool { return b.Time.Before(first) || b.Time.After(last) })
	slices.SortStableFunc(list.Snapshots, func(x, y api.BackupSnapshot) int { return y.Time.Compare(x.Time) })
	list.Newest = &list.Snapshots[0]
	for i, place := range list.Places {
		if at := slices.IndexFunc(list.Snapshots, func(b api.BackupSnapshot) bool { return b.Place == place.Name }); at >= 0 && name != goneSite {
			list.Places[i].Site = &api.BackupSite{Domain: domain(name), LastSuccess: list.Snapshots[at].Time}
		}
	}
	return list
}
