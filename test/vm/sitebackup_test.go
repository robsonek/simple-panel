//go:build vm

package vm

import (
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	said "github.com/robsonek/simple-panel/internal/status"
)

// TestPackageMailsAboutTheBackupOfASite: a site drops its own database, so its backup fails while that of another one
// succeeds. The dashboard, the command and a mail say so, and neither of them calls the place broken. Then nobody reaches
// the remote place, which is something else, and in the end the site is well again.
func TestPackageMailsAboutTheBackupOfASite(t *testing.T) {
	b := setUpWith(t, newDeb, newVersion)
	needSandbox(t)
	startS3(t)
	shop, blog := phpSpec(t, "shop.test", setupPHP), phpSpec(t, "blog.test", setupPHP)
	for _, spec := range []api.SiteSpec{shop, blog} {
		b.jobSucceeds(t, "site", b.post(t, "/sites", url.Values{"domain": {spec.Domain.String()}, "kind": {"php"}, "php": {setupPHP}, "public_dir": {"public"}}))
		tls := programsPageOf(t, b, spec)
		question := tls.send(t, tls.site+"/tls", tls.site+"/tls/mode", "mode", api.TLSSelfSigned) // there is no Let's Encrypt here
		b.jobSucceeds(t, "a certificate of its own", b.confirm(t, tls.site+"/tls/mode", question, "Browsers then warn about the certificate"))
	}
	name := parse(t, ident.ParseDBName, "shop")
	needMariaDB(t)
	secret, err := call[api.DBSecret](t, api.OpDBCreate, api.DBCreate{Site: shop.Domain, Name: name, User: name})
	if err != nil {
		t.Fatal(err)
	}
	// Contents of customer files must not become part of a notification.
	shopFiles := writePrivateFiles(t, shop)
	blogFiles := writePrivateFiles(t, blog)
	mustRun(t, s3Setup()...)
	mustRun(t, "backup", "run")
	sshAccepts(t, "no")
	wantStatus(t, "all is well", 4*time.Minute, func() statusAsked { return asksAsRoot(t) })
	if page := b.get(t, "/backups"); strings.Count(page.body, "In order</span>") != 2 || strings.Count(page.body, "last backup") != 2 || strings.Contains(page.body, "alert-danger") {
		t.Errorf("the page Backups after a whole run: %s", page.body)
	}
	s := mailServer(t, 587)
	onlyOurLooks(t)
	if out, err := setsUpMails(t, mailSecret); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	mails := []string{"Test of the notifications"}
	looks(t, 7)
	wantMails(t, "all is well", s, mails...)

	statement := func(text string) {
		t.Helper()
		if out := client(t, shop, "socket", "shop", secret.Password, text); out != "" {
			t.Fatal(out)
		}
	}
	statement("DROP DATABASE shop;")
	before := len(siteBackups(t, blog).Snapshots)
	if out, err := simplePanel("backup", "run"); err == nil || !strings.Contains(out, "MariaDB does not have the database shop any more") {
		t.Fatalf("the backup of a site without its database: %v\n%s", err, out)
	}
	if after := len(siteBackups(t, blog).Snapshots); after != before+2 {
		t.Errorf("the other site has %d backups, and had %d", after, before)
	}
	// problem returns the only one that there is about backups.
	problem := func(what string, names ...string) said.Problem {
		t.Helper()
		a := asksAsRoot(t)
		if a.code != 1 || !slices.Equal(a.keys(), []string{"backup-failed"}) || !slices.Equal(a.Problems[0].Names, names) {
			t.Fatalf("%s: exit code %d: %s", what, a.code, a.out)
		}
		if page := b.get(t, "/"); !strings.Contains(page.body, a.Problems[0].Title) {
			t.Errorf("%s: the dashboard does not say %q", what, a.Problems[0].Title)
		}
		return a.Problems[0]
	}
	const failed = "The last backup of shop.test did not succeed"
	p := problem("one site", "shop.test")
	if p.Level != said.Warning || p.Title != failed || !strings.Contains(p.Text, "does not have the database shop any more") {
		t.Errorf("one site: %+v", p)
	}
	if a := asksAsRoot(t, "shop.test"); a.code != 1 || !slices.Contains(a.keys(), "backup-failed") || a.Problems[0].Level != said.Warning {
		t.Errorf("the site alone: %s", a.out)
	}
	if a := asksAsRoot(t, "blog.test"); a.code != 0 {
		t.Errorf("the other site alone: %s", a.out)
	}
	if page := b.get(t, "/backups"); !strings.Contains(page.body, "Sites with a problem") || !strings.Contains(page.body, "does not have the database shop any more") {
		t.Error("the page Backups does not name the site")
	}
	looks(t, 6)
	wantMails(t, "before half an hour", s, mails...)
	looks(t, 1)
	mails = append(mails, "Warning: "+failed)
	wantMails(t, "half an hour", s, mails...)
	looks(t, 10)
	wantMails(t, "nothing is new", s, mails...)

	// The storage is away, for every site.
	output(t, "/usr/bin/systemctl", "stop", "sp-test-s3.service")
	if out, err := simplePanel("backup", "run"); err == nil {
		t.Fatalf("a backup without the storage: %s", out)
	}
	a := asksAsRoot(t)
	if len(a.Problems) != 2 || a.Problems[0].Level != said.Danger || a.Problems[0].Names[0] != "remote" || a.Problems[1].Title != failed {
		t.Errorf("without the storage: %s", a.out)
	}
	looks(t, 2)
	mails = append(mails, "Urgent: Remote: the last backup did not succeed")
	wantMails(t, "without the storage", s, mails...)
	startS3Again(t)
	if out, err := simplePanel("backup", "run"); err == nil {
		t.Fatalf("the site has its database: %s", out)
	}
	problem("the storage is back", "shop.test")
	looks(t, 4)
	mails = append(mails, "Solved: Remote: the last backup did not succeed")
	wantMails(t, "the storage is back", s, mails...)
	if text := textOf(t, s, len(mails)-1); !strings.Contains(text, "Still there") || !strings.Contains(text, failed) {
		t.Errorf("the site is still without a backup:\n%s", text)
	}

	// Somebody starts one for the site alone, which has its database again.
	statement("CREATE DATABASE shop;")
	mustRun(t, "backup", "run", "--site", "shop.test")
	wantStatus(t, "the site is saved", time.Minute, func() statusAsked { return asksAsRoot(t) })
	looks(t, 4)
	mails = append(mails, "Solved: "+failed)
	wantMails(t, "the site is saved", s, mails...)
	looks(t, 10)
	wantMails(t, "in the end", s, mails...)

	secrets := map[string]string{
		"SMTP password": mailSecret, "database password": secret.Password,
		"S3 access key": s3AccessKey, "S3 secret": s3SecretKey,
		"backup key": strings.TrimSpace(string(readOptional(localKey))),
	}
	for site, files := range map[string]privateFiles{"shop": shopFiles, "blog": blogFiles} {
		secrets[site+" environment"] = strings.TrimPrefix(files.env, "SHOP_KEY=")
		secrets[site+" session"] = files.session
		secrets[site+" upload"] = files.upload
	}
	for i, m := range s.Mails() {
		if m.From != mailUser || m.To != mailOwner {
			t.Errorf("unexpected envelope for notification %d", i)
		}
		text := textOf(t, s, i)
		subject := m.Subject()
		for label, value := range secrets {
			if value == "" || strings.Contains(m.Data, value) || strings.Contains(text, value) || strings.Contains(subject, value) {
				t.Errorf("failed non-disclosure check for %s in notification %d", label, i)
			}
		}
		if strings.Contains(subject, failed) && strings.Contains(text, blog.Domain.String()) {
			t.Error("the warning about the shop also names the healthy blog")
		}
	}
}

// startS3Again starts the storage that startS3 has started, after somebody has stopped it.
func startS3Again(t *testing.T) {
	t.Helper()
	_ = exec.Command("/usr/bin/systemctl", "reset-failed", "sp-test-s3.service").Run() // it may just be gone
	startS3(t)
}
