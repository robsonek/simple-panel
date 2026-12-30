package demo

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// This file has what has happened in the demo until now, which the panel keeps in its database.
// Everything goes there through the same functions as in the panel, only at other times. All names
// and addresses are among those that are reserved for examples.

// now is when all visits of the demo take place. A new one needs a look at the pages, because
// certificates and PHP versions come to their end with time.
var now = time.Date(2026, 12, 21, 9, 41, 30, 0, time.UTC)

// at returns a time of the year of the demo.
func at(month time.Month, day, hour, minute int) time.Time {
	return time.Date(now.Year(), month, day, hour, minute, 0, 0, time.UTC)
}

const (
	panelDomain = "panel.example.com"

	// The accounts, and whoever has none.
	admin, support, stranger = "admin", "support", "(unknown)"
)

var addresses = map[string]string{admin: "192.0.2.17", support: "2001:db8:51:7::24", stranger: "203.0.113.80"}

// must is for made-up data that is part of this program: whatever is wrong with it, every run fails.
func must[T any](value T, err error) T {
	if err != nil {
		panic(fmt.Sprintf("demo: %v", err))
	}
	return value
}

func domain(name string) ident.Domain { return must(ident.ParseDomain(name)) }

// story writes the past into the database of the panel. After the first error it does nothing more.
type story struct {
	ctx   context.Context
	db    *store.Store
	users map[string]int64
	err   error

	// For the accounts. Their secrets are other ones in every run, and end with the database.
	accounts *auth.Service
	clock    time.Time
	devices  map[string]auth.TOTP
	password string
}

// try does one thing unless something has failed before.
func (s *story) try(what func() error) {
	if s.err == nil {
		s.err = what()
	}
}

// noted adds an entry to the audit log.
func (s *story) noted(when time.Time, who, action, target, result string) {
	s.try(func() error {
		return s.db.AppendAudit(s.ctx, store.AuditEntry{At: when, Actor: who, Action: action, Target: target, Addr: addresses[who], Result: result})
	})
}

// change is a change that somebody has made in the panel.
type change struct {
	at    time.Time
	who   string
	op    string
	title texts.Text
	about string // for the audit log, if that is not the title
	took  time.Duration
	log   []string
	fails string // the message, if it has failed
}

// done has add store the job of a change, and then lets it run.
func (s *story) done(c change, add func(user int64) (job int64, err error)) {
	var id int64
	s.try(func() (err error) {
		id, err = add(s.users[c.who])
		return err
	})
	if c.about == "" {
		c.about = texts.InEnglish(c.title)
	}
	s.noted(c.at, c.who, c.op, c.about, fmt.Sprintf("queued as job %d", id))
	s.try(func() error {
		_, err := s.db.StartJob(s.ctx, id, c.at)
		return err
	})
	for i, line := range c.log {
		s.try(func() error {
			return s.db.AppendJobLog(s.ctx, id, c.at.Add(c.took*time.Duration(i)/time.Duration(len(c.log))), line)
		})
	}
	status := store.JobSucceeded
	if c.fails != "" {
		status = store.JobFailed
	}
	s.try(func() error { return s.db.FinishJob(s.ctx, id, status, c.fails, c.at.Add(c.took)) })
}

// titled is the title of a job as the panel stores it.
func (s *story) titled(title texts.Text) store.Title {
	text := ""
	s.try(func() (err error) {
		text, err = texts.Marshal(title)
		return err
	})
	return store.NewTitle(texts.InEnglish(title), text)
}

// asked is done for a job that changes nothing in the database of the panel.
func (s *story) asked(c change, request any) {
	s.done(c, func(user int64) (int64, error) {
		payload, err := json.Marshal(request)
		if err != nil {
			return 0, err
		}
		return s.db.CreateTitledJob(s.ctx, c.op, s.titled(c.title), payload, user, c.at)
	})
}

// site returns the site with this name as it is now.
func (s *story) site(name string) (site store.Site) {
	s.try(func() error {
		sites, err := s.db.Sites(s.ctx)
		if err != nil {
			return err
		}
		for _, site = range sites {
			if site.Spec.Domain.String() == name {
				return nil
			}
		}
		return fmt.Errorf("there is no site %s", name)
	})
	return site
}

const selfSignedYet = "There is no certificate from Let's Encrypt yet, so the site has a self-signed one."

// created adds a site.
func (s *story) created(when time.Time, who string, spec api.SiteSpec) {
	spec.User, spec.Enabled = ident.DeriveSiteUser(spec.Domain), true
	name := spec.Domain.String()
	log := []string{"Preparing the user and the directories of the site", "Closing the network of the site", "Testing the configuration"}
	if spec.PHP != nil {
		log = append(log, "Starting PHP")
	}
	log = append(log, "Reloading nginx", "Checking where the names lead")
	if name == appSite { // its name came later, see below
		log = append(log, selfSignedYet, noRecord, "The panel checks this every 15 minutes and orders the certificate by itself.")
	} else {
		log = append(log, "Ordering a certificate from Let's Encrypt for "+strings.Join(namesOf(spec), ", "), covers(spec))
	}
	s.done(change{at: when, who: who, op: api.OpSiteApply, title: texts.Of("titles.site_create", "site", name), took: 14 * time.Second, log: log}, func(user int64) (int64, error) {
		site, err := s.db.CreateSite(s.ctx, spec, s.titled(texts.Of("titles.site_create", "site", name)), user, when)
		return site.Job.ID, err
	})
}

func namesOf(spec api.SiteSpec) []string {
	names := []string{spec.Domain.String()}
	for _, alias := range spec.Aliases {
		names = append(names, alias.String())
	}
	return names
}

func covers(spec api.SiteSpec) string {
	return "The certificate of Let's Encrypt covers " + strings.Join(namesOf(spec), ", ") + "."
}

// changed changes the settings of a site.
func (s *story) changed(when time.Time, who string, title texts.Text, name string, edit func(*api.SiteSpec), log ...string) {
	site := s.site(name)
	log = append([]string{"Preparing the user and the directories of the site", "Testing the configuration"}, log...)
	s.done(change{at: when, who: who, op: api.OpSiteApply, title: title, took: 4 * time.Second, log: append(log, "Reloading nginx")}, func(user int64) (int64, error) {
		site, err := s.db.UpdateSite(s.ctx, site.ID, site.Version(), edit, s.titled(title), user, when)
		return site.Job.ID, err
	})
}

// cron adds a cron job to a site.
func (s *story) cron(when time.Time, who, name, schedule, command string, enabled, overlap bool) {
	site := s.site(name)
	c := change{at: when, who: who, op: api.OpCronApply, title: texts.Of("titles.cron_change", "site", name), took: 2 * time.Second, log: []string{"Setting up the cron jobs of " + name}}
	job := api.CronJob{Schedule: must(ident.ParseCronExpr(schedule)), Command: command, Enabled: enabled, Overlap: overlap}
	c.about = fmt.Sprintf("%s job %d added: %s", name, when.Unix(), command) // see store.AddCronJob
	s.done(c, func(user int64) (int64, error) {
		list, err := s.db.CronJobs(s.ctx, site.ID)
		if err != nil {
			return 0, err
		}
		_, id, err := s.db.AddCronJob(s.ctx, site.ID, list.Version(), job, s.titled(c.title), user, when)
		return id, err
	})
}

// redis adds an instance of Redis to a site.
func (s *story) redis(when time.Time, who, name string, instance api.RedisInstance, does string, log ...string) {
	site := s.site(name)
	c := change{at: when, who: who, op: api.OpRedisApply, title: texts.Of("titles.redis_add", "site", name), took: time.Duration(1+len(log)*11) * time.Second, log: append(log, "Setting up Redis for "+name)}
	c.about = fmt.Sprintf("%s Redis %s added: %d MB, %s", name, instance.Name, instance.MemoryMB, does)
	s.done(c, func(user int64) (int64, error) {
		list, err := s.db.Redis(s.ctx, site.ID)
		if err != nil {
			return 0, err
		}
		return s.db.AddRedis(s.ctx, site.ID, list.Version(), instance, false, s.titled(c.title), user, when)
	})
}

// program adds a program that runs all the time to a site.
func (s *story) program(when time.Time, who, name, program, command string) {
	site := s.site(name)
	c := change{at: when, who: who, op: api.OpProgramsApply, title: texts.Of("titles.program_add", "name", program, "site", name), took: time.Second, log: []string{"Setting up the programs of " + name}}
	c.about = fmt.Sprintf("%s program %s added: %s", name, program, command)
	s.done(c, func(user int64) (int64, error) {
		list, err := s.db.Programs(s.ctx, site.ID)
		if err != nil {
			return 0, err
		}
		added := api.Program{Name: must(ident.ParseProgramName(program)), Command: command, StopMinutes: api.DefaultStopMinutes, Enabled: true}
		return s.db.AddProgram(s.ctx, site.ID, list.Version(), added, false, s.titled(c.title), user, when)
	})
}

// key adds an SSH key to a site.
func (s *story) key(when time.Time, who, name, owner string) {
	site, key := s.site(name), exampleKey(owner)
	c := change{at: when, who: who, op: api.OpSSHKeysApply, title: texts.Of("titles.ssh_change", "site", name), took: 2 * time.Second, log: []string{"Setting up SSH for " + name}}
	c.about = fmt.Sprintf("%s SSH key added: %s (%s)", name, owner, key.Fingerprint())
	s.done(c, func(user int64) (int64, error) {
		list, err := s.db.SSHKeys(s.ctx, site.ID)
		if err != nil {
			return 0, err
		}
		return s.db.AddSSHKey(s.ctx, site.ID, list.Version(), api.SSHKey{Name: owner, Key: key}, s.titled(c.title), user, when)
	})
}

// exampleKey returns a public key of which nobody has the private one: it is made from the name.
func exampleKey(owner string) ident.SSHKey {
	var blob []byte
	number := digest("ssh key", owner)
	for _, part := range [][]byte{[]byte("ssh-ed25519"), number[:]} {
		blob = append(binary.BigEndian.AppendUint32(blob, uint32(len(part))), part...)
	}
	return must(ident.ParseSSHKey("ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob)))
}

// opened adds a rule of the firewall.
func (s *story) opened(when time.Time, who, port, from, note string) {
	network := must(ident.ParseNetwork(from))
	rule := api.FirewallRule{Port: must(ident.ParsePort(port)), Proto: "tcp", From: &network, Note: note}
	c := change{at: when, who: who, op: api.OpFirewallApply, title: texts.Of("titles.port_open_to", "port", port+"/tcp", "from", from), took: time.Second}
	s.done(c, func(user int64) (int64, error) {
		list, err := s.db.Firewall(s.ctx)
		if err != nil {
			return 0, err
		}
		return s.db.ChangePort(s.ctx, list.Version(), rule.Port, rule.Proto, []api.FirewallRule{rule}, nil, s.titled(c.title), user, when)
	})
}

// The sites.
const (
	mainSite   = "example.com"
	blogSite   = "blog.example.com"
	shopSite   = "shop.example.com"
	wikiSite   = "wiki.example.com"
	appSite    = "app.example.com"
	autumnSite = "autumn.example.com" // turned off
	goneSite   = "old.example.com"    // deleted
)

const noRecord = appSite + " has no DNS record."

func php(version, preset string) *api.PHPSpec {
	return &api.PHPSpec{Version: must(ident.ParsePHPVersion(version)), Preset: preset, MemoryMB: 256, UploadMB: 64, MaxExecSec: 60, MaxInputVars: 3000, MaxChildren: 5}
}

func publicDir(path string) ident.PublicDir { return must(ident.ParsePublicDir(path)) }

// past tells everything, and ends with the visitor of the demo, who signs in.
func (s *story) past() *http.Cookie {
	letsEncrypt := api.TLSSpec{Mode: api.TLSLetsEncrypt}

	s.invited(at(time.September, 14, 9, 12), admin)
	s.asked(change{at: at(time.September, 14, 9, 20), who: admin, op: api.OpPHPInstall, title: texts.Of("titles.php_install", "version", "8.4"), took: 96 * time.Second,
		log: []string{"Checking the package repository of PHP", "Installing PHP 8.4", "PHP 8.4 is installed"}}, api.PHPRef{Version: must(ident.ParsePHPVersion("8.4"))})
	s.created(at(time.September, 14, 9, 31), admin, api.SiteSpec{Domain: domain(mainSite), Kind: api.KindStatic, Aliases: []ident.Domain{domain("www." + mainSite)},
		PublicDir: publicDir("public"), TLS: letsEncrypt, Access: api.AccessSpec{MainDomainOnly: true, HTTP3: true,
			Redirects: []api.Redirect{{From: "/imprint.html", To: "/about/imprint.html", Code: 301}, {From: "/jobs", To: "/about/work-with-us.html", Code: 302}}}})
	s.key(at(time.September, 14, 9, 36), admin, mainSite, "Office computer")
	s.created(at(time.September, 14, 9, 48), admin, api.SiteSpec{Domain: domain(goneSite), Kind: api.KindStatic, PublicDir: publicDir("public"), TLS: letsEncrypt})
	s.created(at(time.September, 15, 8, 12), admin, api.SiteSpec{Domain: domain(blogSite), Kind: api.KindPHP, PHP: php("8.4", api.PresetWordPress),
		PublicDir: publicDir("public"), TLS: letsEncrypt, Access: api.AccessSpec{HTTP3: true}})
	s.noted(at(time.September, 15, 8, 14), admin, api.OpDBCreate, blogSite+" blog_example_com", "ok")
	s.key(at(time.September, 15, 8, 16), admin, blogSite, "Office computer")
	s.cron(at(time.September, 15, 8, 31), admin, blogSite, "*/5 * * * *", cronWordPress, true, false)
	s.asked(change{at: at(time.September, 15, 8, 40), who: admin, op: api.OpPHPExtensionAdd, title: texts.Of("titles.extension_add", "name", "imagick", "version", "8.4"), took: 31 * time.Second,
		log: []string{"Checking the package repository of PHP", "Installing the extension imagick for PHP 8.4", "Restarting the PHP of " + blogSite}},
		api.PHPExtensionRef{Version: must(ident.ParsePHPVersion("8.4")), Extension: must(ident.ParsePHPExtension("imagick"))})
	s.created(at(time.September, 18, 13, 5), admin, api.SiteSpec{Domain: domain(autumnSite), Kind: api.KindPHP, PHP: php("8.4", api.PresetGeneral), PublicDir: publicDir("public"), TLS: letsEncrypt})
	s.asked(change{at: at(time.September, 21, 7, 58), who: admin, op: api.OpBackupSchedule, title: texts.Of("titles.backup_every_hours", "n", 6), took: time.Second, log: []string{"Backups run every 6 hours"}}, api.BackupSchedule{Hours: 6})

	s.invited(at(time.October, 2, 9, 50), support)
	s.created(at(time.October, 2, 10, 2), support, api.SiteSpec{Domain: domain(shopSite), Kind: api.KindPHP, PHP: php("8.5", api.PresetLaravel), PublicDir: publicDir("current/public"), TLS: letsEncrypt})
	s.noted(at(time.October, 2, 10, 4), support, api.OpDBCreate, shopSite+" shop_example_com", "ok")
	s.key(at(time.October, 2, 10, 6), support, shopSite, "Deployment")
	s.cron(at(time.October, 2, 10, 21), support, shopSite, "* * * * *", cronLaravel, true, true)
	s.cron(at(time.October, 2, 10, 24), support, shopSite, "30 2 * * *", cronReport, true, false)
	s.changed(at(time.October, 6, 11, 47), support, texts.Of("titles.php_limits", "site", shopSite), shopSite, func(spec *api.SiteSpec) {
		limits := *spec.PHP
		limits.MemoryMB, limits.MaxChildren = 384, 12
		spec.PHP = &limits
	}, "Starting PHP")

	s.redis(at(time.October, 6, 12, 2), support, shopSite, api.RedisInstance{Name: ident.RedisNames()[0], MemoryMB: 256}, "removes data when it is full",
		"Checking the package repository of Redis", "Installing Redis")
	s.redis(at(time.October, 6, 12, 5), support, shopSite, api.RedisInstance{Name: ident.RedisNames()[1], MemoryMB: 128, Refuse: true}, "refuses new data when it is full")
	s.program(at(time.October, 6, 12, 14), support, shopSite, "horizon", programHorizon)
	search := api.NetworkAccess{Network: must(ident.ParseNetwork("10.0.0.5")), Port: new(must(ident.ParsePort("9200")))}
	s.changed(at(time.October, 7, 9, 20), admin, texts.Of("titles.network_allow", "network", texts.Of("sites_network.address_port", "address", search.Network.Addr(), "port", *search.Port), "site", shopSite), shopSite, func(spec *api.SiteSpec) { spec.Network.Networks = []api.NetworkAccess{search} }, "Changing what the site reaches in the network")

	s.created(at(time.October, 8, 12, 15), admin, api.SiteSpec{Domain: domain(wikiSite), Kind: api.KindPHP, PHP: php("8.4", api.PresetGeneral), PublicDir: publicDir(""), TLS: letsEncrypt})
	s.noted(at(time.October, 8, 12, 17), admin, api.OpDBCreate, wikiSite+" wiki_example_com", "ok")
	s.noted(at(time.October, 8, 12, 26), admin, api.OpTLSUpload, wikiSite, "ok, SHA-256 "+fingerprint(wikiSite))
	s.changed(at(time.October, 8, 12, 27), admin, texts.Of("titles.tls_uploaded", "site", wikiSite), wikiSite, func(spec *api.SiteSpec) { spec.TLS.Mode = api.TLSCustom })
	s.noted(at(time.October, 8, 12, 31), admin, "site.access", wikiSite, "password set for the user team")
	s.changed(at(time.October, 8, 12, 31), admin, texts.Of("titles.access_password", "site", wikiSite), wikiSite, func(spec *api.SiteSpec) {
		// No password has this hash.
		spec.Access.BasicAuth = &api.BasicAuth{User: "team", Hash: "$6$demo$" + strings.Repeat(".", 86)}
	})
	s.noted(at(time.October, 8, 12, 33), admin, "site.access", wikiSite, "blocked addresses added: 203.0.113.64/26")
	s.changed(at(time.October, 8, 12, 33), admin, texts.Of("titles.access_change", "site", wikiSite), wikiSite, func(spec *api.SiteSpec) {
		spec.Access.BlockedIPs = []netip.Prefix{netip.MustParsePrefix("203.0.113.64/26")}
	})
	s.cron(at(time.October, 8, 12, 44), admin, wikiSite, "15 * * * *", cronWiki, true, false)
	s.cron(at(time.October, 8, 12, 49), admin, wikiSite, "0 4 * * 0", cronExport, true, false)
	s.cron(at(time.October, 8, 12, 52), admin, wikiSite, "0 3 1 * *", cronOldPages, false, false)
	s.opened(at(time.October, 21, 14, 3), admin, "9100", "198.51.100.24", "Monitoring")

	s.asked(change{at: at(time.December, 3, 15, 22), who: support, op: api.OpBackupRestore, title: texts.Of("titles.restore_files", "site", blogSite, "backup", restoredFrom.ID[:8], "time", restoredFrom.Time), took: 41 * time.Second,
		log: []string{"Looking for the backup", "Making a backup of the site as it is now", "Stopping the site for a moment", "Putting the files in place", "Starting the site", "The site was restored"}},
		api.BackupRestore{Site: domain(blogSite), Place: restoredFrom.Place, Snapshot: restoredFrom.ID, Files: true})
	s.changed(at(time.December, 7, 8, 9), admin, texts.Of("titles.site_change", "site", autumnSite), autumnSite, func(spec *api.SiteSpec) { spec.Enabled = false }, "Stopping PHP")
	s.deleted(at(time.December, 11, 16, 30), admin, goneSite)
	s.asked(change{at: at(time.December, 15, 7, 35), who: admin, op: api.OpUpdatesInstall, title: texts.Of("titles.updates_install", "sources", []string{"MariaDB"}), took: 38 * time.Second,
		log: []string{"Updating package lists", "Update: mariadb-server from 1:11.8.4+maria~deb13 to 1:11.8.5+maria~deb13", "All of them are installed. Services that still use a replaced file are restarted within the next minutes"}},
		api.UpdatesInstall{Sources: []string{api.SourceMariaDB}})

	s.opened(at(time.December, 17, 13, 40), support, "8025", "198.51.100.0/24", "Test mail of the app, only for the office")
	s.created(at(time.December, 17, 13, 52), support, api.SiteSpec{Domain: domain(appSite), Kind: api.KindProxy, Proxy: new(must(ident.ParseProxyTarget("http://127.0.0.1:3000"))), TLS: letsEncrypt})
	check := change{at: at(time.December, 17, 13, 58), who: support, op: api.OpTLSIssue, title: texts.Of("titles.tls_check", "site", appSite), took: 3 * time.Second, log: []string{"Checking where the names lead"}, fails: noRecord}
	s.asked(check, api.SiteRef{Domain: domain(appSite)})
	check.at, check.took, check.fails = at(time.December, 18, 8, 6), 9*time.Second, ""
	check.log = append(check.log, "Ordering a certificate from Let's Encrypt for "+appSite, covers(api.SiteSpec{Domain: domain(appSite)}))
	s.asked(check, api.SiteRef{Domain: domain(appSite)})
	for _, minute := range []int{12, 13, 15} {
		s.noted(at(time.December, 19, 23, minute), stranger, "login", stranger, "invalid credentials")
	}
	s.signedIn(at(time.December, 21, 9, 14), support)
	s.asked(change{at: at(time.December, 21, 9, 17), who: support, op: api.OpServiceRestart, title: texts.Of("titles.restart_php", "site", shopSite), took: 2 * time.Second,
		log: []string{"Testing the configuration of PHP", "Restarting " + phpUnit(shopSite), phpUnit(shopSite) + " runs"}}, api.ServiceRef{Name: api.ServicePHP, Site: new(domain(shopSite))})
	return s.signedIn(at(time.December, 21, 9, 38), admin)
}

func phpUnit(name string) string {
	return "sp-fpm-" + ident.DeriveSiteUser(domain(name)).String() + ".service"
}

// deleted deletes a site, of which only the backups are left then.
func (s *story) deleted(when time.Time, who, name string) {
	site := s.site(name)
	c := change{at: when, who: who, op: api.OpSiteDelete, title: texts.Of("titles.site_delete", "site", name), took: 12 * time.Second, log: []string{"Making a last backup of the site"}}
	s.done(c, func(user int64) (int64, error) {
		site, err := s.db.DeleteSite(s.ctx, site.ID, site.Version(), s.titled(c.title), user, when)
		return site.Job.ID, err
	})
}

// invited adds an account.
func (s *story) invited(when time.Time, login string) {
	s.clock = when
	s.noted(when.Add(-5*time.Minute), "root", "account.link", login, "ok")
	s.try(func() error {
		token, err := s.accounts.CreateAccountToken(s.ctx, login)
		if err != nil {
			return err
		}
		pending, err := s.accounts.PendingSetup(s.ctx, token)
		if err != nil {
			return err
		}
		s.devices[login] = pending.TOTP
		if _, _, err := s.accounts.RedeemSetupToken(s.ctx, token, login, s.password, pending.TOTP.Code(when)); err != nil {
			return err
		}
		user, err := s.db.UserByLogin(s.ctx, login)
		s.users[login] = user.ID
		return err
	})
	s.noted(when, login, "account.create", login, "ok")
}

// signedIn returns the cookie of a new session.
func (s *story) signedIn(when time.Time, login string) (cookie *http.Cookie) {
	s.clock = when
	s.try(func() (err error) {
		cookie, _, err = s.accounts.Login(s.ctx, login, s.password, s.devices[login].Code(when), netip.MustParseAddr(addresses[login]), "")
		return err
	})
	s.noted(when, login, "login", login, "ok")
	return cookie
}

// tell writes the past into a new database. It returns the session of the visitor.
func tell(ctx context.Context, db *store.Store) (*http.Cookie, error) {
	s := &story{ctx: ctx, db: db, users: map[string]int64{}, devices: map[string]auth.TOTP{}, password: rand.Text()}
	s.accounts = auth.New(db, func() time.Time { return s.clock }, rand.Reader)
	return s.past(), s.err
}
