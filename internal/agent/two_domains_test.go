package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// The name of the user of a site has 24 bits of a hash of its domain, so whoever chooses
// domains finds two with one name within moments. The second one must not become a site
// next to the first, nor take over what the first has left: everything of the first site
// stays, and a deletion of the second, which is no site, changes nothing of the first.
func TestTwoDomainsWithOneUser(t *testing.T) {
	seen := map[ident.SiteUser]ident.Domain{}
	var first, second ident.Domain
	for i := 0; second == (ident.Domain{}); i++ {
		d := domain(t, fmt.Sprintf("two-domains-with-one-user.n%d.example.com", i))
		if other, ok := seen[ident.DeriveSiteUser(d)]; ok {
			first, second = other, d
		}
		seen[ident.DeriveSiteUser(d)] = d
	}
	s := newSSHServer(t)
	s.write("/etc/cron.d/.placeholder", "")
	a, b := phpSite(t, first.String()), phpSite(t, second.String())
	s.apply(a)
	key, err := ident.ParseSSHKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl someone@example")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.applySSHKeys(t.Context(), api.SSHKeysApply{Site: a.Domain, User: a.User, Keys: []api.SSHKey{{Name: "of the first", Key: key}}, Remove: []string{}}, quiet); err != nil {
		t.Fatal(err)
	}
	cronExpr, _ := ident.ParseCronExpr("* * * * *")
	if _, err := s.Agent.applyCron(t.Context(), api.CronApply{Site: a.Domain, User: a.User, Jobs: []api.CronJob{{ID: 1, Schedule: cronExpr, Command: "echo of the first", Enabled: true}}, Remove: []int64{}}, quiet); err != nil {
		t.Fatal(err)
	}
	keys := s.read("/etc/ssh/authorized_keys.d/" + a.User.String())
	if !strings.Contains(keys, "of the first") {
		t.Fatalf("the key of the first site is not there: %q", keys)
	}

	// The second domain, which is no site, is refused everywhere.
	err = s.applyCertified(t.Context(), b, quiet)
	wantError(t, err, rpc.CodeConflict, "already belongs to the site")
	if _, err := s.Agent.applyCron(t.Context(), api.CronApply{Site: b.Domain, User: b.User, Jobs: []api.CronJob{{ID: 2, Schedule: cronExpr, Command: "echo of the second", Enabled: true}}, Remove: []int64{}}, quiet); err == nil {
		t.Error("cron.apply for the second domain, which is no site, was done")
	}
	if _, err := s.applySSHKeys(t.Context(), api.SSHKeysApply{Site: b.Domain, User: b.User, Keys: []api.SSHKey{{Name: "of the second", Key: key}}, Remove: []string{}}, quiet); err == nil {
		t.Error("sshkeys.apply for the second domain, which is no site, was done")
	}

	// To delete what is no site is done at once, and takes nothing of the site that has the same user.
	before := s.snapshot()
	if err := s.delete(b); err != nil {
		t.Logf("site.delete for the second domain: %v", err)
	}
	if after := s.snapshot(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("the deletion of the second domain, which is no site, has changed files of the server")
	}
	if !strings.Contains(s.read("/etc/passwd"), a.User.String()+":") {
		t.Error("the deletion of the second domain has taken the user of the first")
	}
	if now := s.read("/etc/ssh/authorized_keys.d/" + a.User.String()); now != keys {
		t.Errorf("the keys of the first site have changed: %q", now)
	}
	if ok, _ := s.exists(specPath(a.Domain)); !ok {
		t.Error("the first site is gone")
	}
}
