package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

const (
	sitePassword = "correct horse"
	siteHash     = "$6$abcdefgh$UkqJkAEhbiN4qKYtSM5e7rmLsIuiXrgpBrVsYb0bB1mDwCUuTqIYCMcQ91UiLTpPzXwqYV.mIN/BDIUo9oD3d1"
)

// accessPanel is a sitesPanel whose agent knows about access.
type accessPanel struct {
	*panel
	names    api.CloudflareNames
	namesErr error
	hashErr  error
	hashed   []string // passwords
	redirect bool     // from http to https
	path     string   // of the tab
}

func newAccessPanel(t *testing.T) *accessPanel {
	t.Helper()
	p := &accessPanel{panel: sitesPanel(t), redirect: true}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpSiteList:
			return p.siteList(req), nil
		case api.OpSiteCloudflare:
			return p.names, p.namesErr
		case api.OpTLSStatus:
			return api.TLSState{Redirect: p.redirect, Names: []api.TLSName{{Name: "a.example", Covered: true}}}, nil
		case api.OpSiteHashPassword:
			var r api.SitePassword
			if err := json.Unmarshal(req, &r); err != nil {
				return nil, err
			}
			p.hashed = append(p.hashed, r.Password)
			return api.SitePasswordHash{Hash: siteHash}, p.hashErr
		}
		return nil, nil
	})
	p.path = sitePath(p.activeSite("a.example", "kind", "static")) + "/access"
	return p
}

// save fills in the main form of a page and sends it.
func (p *accessPanel) save(page response, fields ...string) response {
	p.t.Helper()
	return p.change(page, p.path, fields...)
}

func (p *accessPanel) access() api.AccessSpec {
	p.t.Helper()
	return p.site().Spec.Access
}

func (p *accessPanel) changes() []string {
	var changes []string
	for _, line := range p.audited() {
		if strings.Contains(line, " | site.access | ") {
			changes = append(changes, line)
		}
	}
	return changes
}

func TestAccessSettings(t *testing.T) {
	p := newAccessPanel(t)
	page := p.get(p.path)
	if page.StatusCode != 200 || !strings.Contains(p.get(sitePath(p.site())).body, `href="`+p.path+`"`) {
		t.Fatalf("no tab: %d", page.StatusCode)
	}
	wantText(t, "the tab", page, "Redirects", "HTTP/3", "Cloudflare", "Blocked addresses", "Password", "www.a.example")
	res := p.save(page, "redirects", "/old /new\n\n  /shop   https://shop.example.com/  302\n", "main_domain_only", "on", "http3", "on",
		"blocked", "192.0.2.7, 198.51.100.9/24\n2001:DB8::/32 192.0.2.7")
	wantText(t, "the question", res, "Whoever opens /old is sent to /new (301).", "Whoever opens /shop is sent to https://shop.example.com/ (302), which is another name than a.example.",
		"The form also changes: All other names redirect to the domain: on. HTTP/3: on. Blocked as well: 192.0.2.7, 198.51.100.0/24 and 2001:db8::/32.")
	res = p.confirm(res)
	if res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	job := p.site().Job
	if job.Op != api.OpSiteApply || job.Title != "Change the access settings of a.example" {
		t.Errorf("job %+v", job)
	}
	p.finish(store.JobSucceeded, "")
	got := p.access()
	if fmt.Sprint(got.Redirects) != "[{/old /new 301} {/shop https://shop.example.com/ 302}]" || !got.MainDomainOnly || !got.HTTP3 || got.CloudflareOnly ||
		fmt.Sprint(got.BlockedIPs) != "[192.0.2.7/32 198.51.100.0/24 2001:db8::/32]" {
		t.Errorf("%+v", got)
	}
	want := "admin | site.access | a.example | 192.0.2.1 | redirects added: /old to /new (301), /shop to https://shop.example.com/ (302); all other names redirect to the domain: on; HTTP/3: on; blocked addresses added: 192.0.2.7, 198.51.100.0/24, 2001:db8::/32"
	if changes := p.changes(); len(changes) != 1 || changes[0] != want {
		t.Errorf("audit log %q, want %q", changes, want)
	}

	// The form shows what is stored, and sending it changes nothing.
	page = p.get(p.path)
	form := page.form(p.path)
	if form.Get("redirects") != "/old /new\n/shop https://shop.example.com/ 302" || form.Get("blocked") != "192.0.2.7\n198.51.100.0/24\n2001:db8::/32" || form.Get("http3") != "on" || form.Has("cloudflare_only") {
		t.Errorf("form %q", form)
	}
	if res := p.save(page); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if again := p.access(); fmt.Sprint(again) != fmt.Sprint(got) {
		t.Errorf("%+v, want %+v", again, got)
	}
	if changes := p.changes(); len(changes) != 2 || !strings.HasSuffix(changes[1], "| no difference") {
		t.Errorf("audit log %q", changes)
	}
	res = p.save(p.get(p.path), "redirects", "/shop https://shop.example.com/ 301", "blocked", "", "http3", "-", "main_domain_only", "-")
	wantText(t, "the question", res, "These are no longer blocked: 192.0.2.7, 198.51.100.0/24 and 2001:db8::/32.", "/shop is sent",
		"The form also changes: Redirects removed: /old to /new (301) and /shop to https://shop.example.com/ (302). All other names redirect to the domain: off. HTTP/3: off.")
	if res := p.confirm(res); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	want = "redirects added: /shop to https://shop.example.com/ (301); redirects removed: /old to /new (301), /shop to https://shop.example.com/ (302); all other names redirect to the domain: off; HTTP/3: off; blocked addresses removed: 192.0.2.7, 198.51.100.0/24, 2001:db8::/32"
	if changes := p.changes(); !strings.HasSuffix(changes[2], "| "+want) {
		t.Errorf("audit log %q, want %q", changes[2], want)
	}
	if got := p.access(); got.Redirects[0].Code != 301 || got.BlockedIPs != nil || got.HTTP3 {
		t.Errorf("%+v", got)
	}
}

// A redirect that leads to another site leads to this one once that name is an alias.
func TestAliasesThatMakeARedirectLeadToItself(t *testing.T) {
	p := newAccessPanel(t)
	if res := p.confirm(p.save(p.get(p.path), "redirects", "/shop https://shop.example/shop\n/old https://shop.example/new")); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	before, jobs := p.site(), p.jobs()
	settings := sitePath(before) + "/settings"
	res := p.change(p.get(settings), settings, "aliases", "shop.example")
	if res.StatusCode != 422 || !strings.Contains(res.errorAt("aliases"), "the redirect from /shop to https://shop.example/shop cannot stay. It leads to itself. Change it on the tab Access first.") {
		t.Errorf("%d %q", res.StatusCode, res.errorAt("aliases"))
	}
	if res.form(settings).Get("aliases") != "shop.example" {
		t.Error("the form does not have what was typed")
	}
	if p.jobs() != jobs || fmt.Sprint(p.site().Spec) != fmt.Sprint(before.Spec) {
		t.Errorf("saved: %+v", p.site().Spec)
	}
	if res := p.confirmed(p.get(p.path), p.path, "redirects", "/old https://shop.example/new\n/new /old"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.change(p.get(settings), settings, "aliases", "shop.example"); res.StatusCode != 422 || !strings.Contains(res.errorAt("aliases"), "the redirect from /new to /old cannot stay. It closes a circle: /new, /old, /new.") {
		t.Errorf("a circle: %d %q", res.StatusCode, res.errorAt("aliases"))
	}
	if res := p.save(p.get(p.path), "redirects", "/old https://shop.example/new"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.confirmed(p.get(settings), settings, "aliases", "shop.example"); res.StatusCode != 303 {
		t.Errorf("without it: %d %q", res.StatusCode, res.errorAt("aliases"))
	}
}

func TestAccessErrorsAreAtTheirFieldsAndKeepWhatWasTyped(t *testing.T) {
	p := newAccessPanel(t)
	jobs := p.jobs()
	for _, tt := range []struct{ field, value, want string }{
		{"redirects", "/fine /x\n\n/old", "Line 3: Write the old path, a space and the new address"},
		{"redirects", "/old /new 303", "Line 1: The code must be 301 or 302"},
		{"redirects", "/old /new 301 x", "Line 1: Write the old path"},
		{"redirects", "/a /b\n/old /x$host", "Line 2: The new address must be"},
		{"redirects", "/a /b\n/c /d\n/a /e", "Line 3: /a is redirected twice"},
		{"redirects", "/a https://www.a.example/a", "Line 1: It leads to itself"},
		{"redirects", "/a /b\n\n/x /y\n/b https://www.a.example/a", "Line 4: It closes a circle: /b, /a, /b"},
		{"redirects", "/.well-known/acme-challenge/x /y", "Line 1: This path belongs to the certificates"},
		{"redirects", "/<script> /y", "Line 1: The old path can only have"},
		{"blocked", "192.0.2.7\nexample.com", `Invalid address "example.com"`},
		{"blocked", "192.0.2.7 ::/1 8000::/1", "Together these cover every IPv6 address, so nobody with one could open the site"},
		{"blocked", "0.0.0.0/0", "0.0.0.0/0 covers every address, so nobody could open the site"},
	} {
		res := p.save(p.get(p.path), tt.field, tt.value, "http3", "on")
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt(tt.field), tt.want) {
			t.Errorf("%q: %d %q, want %q", tt.value, res.StatusCode, res.errorAt(tt.field), tt.want)
		}
		if form := res.form(p.path); form.Get(tt.field) != tt.value || !form.Has("http3") {
			t.Errorf("%q: the form has %q", tt.value, form)
		}
	}
	// Both at once.
	res := p.save(p.get(p.path), "redirects", "x", "blocked", "x")
	if res.errorAt("redirects") == "" || res.errorAt("blocked") == "" {
		t.Error("only one of two errors is shown")
	}
	if p.jobs() != jobs || len(p.changes()) > 0 {
		t.Error("something was saved")
	}
}

func TestAccessConflictKeepsWhatWasTyped(t *testing.T) {
	p := newAccessPanel(t)
	mine, other := p.get(p.path), p.get(p.path)
	if res := p.confirmed(other, p.path, "redirects", "/theirs /x", "http3", "on"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	for _, step := range []string{"during the change", "after it"} {
		jobs := p.jobs()
		res := p.save(mine, "redirects", "/mine /y", "blocked", "192.0.2.7")
		if res.StatusCode != 409 || p.jobs() != jobs {
			t.Fatalf("%s: %d", step, res.StatusCode)
		}
		wantText(t, step, res, "This site was changed meanwhile, so nothing was saved", "still has what you typed")
		if got := res.errorAt("redirects"); got != "The site has now: /theirs /x" {
			t.Errorf("%s: %q", step, got)
		}
		if got := res.errorAt("http3"); got != "The site has this turned on now." {
			t.Errorf("%s: %q", step, got)
		}
		if res.errorAt("blocked") != "The site has nothing here now." || res.errorAt("cloudflare_only") != "" {
			t.Errorf("%s: %q %q", step, res.errorAt("blocked"), res.errorAt("cloudflare_only"))
		}
		if step == "after it" {
			if form := res.form(p.path); form.Get("redirects") != "/mine /y" || form.Get("blocked") != "192.0.2.7" || form.Has("http3") {
				t.Errorf("the form has %q", form)
			}
			if res := p.confirm(p.save(res)); res.StatusCode != 303 || p.access().Redirects[0].From != "/mine" {
				t.Errorf("sent again: %d %+v", res.StatusCode, p.access())
			}
			break
		}
		p.finish(store.JobSucceeded, "")
	}

	// A job of the site runs that has not changed its version since the page was
	// loaded.
	busy := p.get(p.path)
	if form := busy.form(p.path); len(form) > 0 {
		t.Errorf("the form of a busy site is not disabled: %q", form)
	}
	res := p.post(p.path, "version", p.version(), "redirects", "/a /b")
	if res.StatusCode != 409 || res.form(p.path).Get("redirects") != "/a /b" {
		t.Errorf("busy: %d %s", res.StatusCode, res.text())
	}
	wantText(t, "busy", res, "has not ended yet, so nothing was saved")
}

func TestBlockingYourselfNeedsASecondLook(t *testing.T) {
	p := newAccessPanel(t)
	jobs := p.jobs()
	res := p.save(p.get(p.path), "blocked", "192.0.2.0/24", "http3", "on")
	if res.StatusCode != 200 || p.jobs() != jobs {
		t.Fatalf("%d", res.StatusCode)
	}
	wantText(t, "the question", res, "Nothing was saved yet", "192.0.2.1", "you are using now", "192.0.2.0/24")
	if form := res.form(p.path); form.Get("blocked") != "192.0.2.0/24" || !form.Has("http3") {
		t.Errorf("form %q", form)
	}
	// The answer is about this kind of question only.
	p.names = api.CloudflareNames{Unknown: []string{"a.example"}}
	if other := p.save(res, "cloudflare_only", "on"); other.StatusCode != 200 || p.jobs() != jobs {
		t.Errorf("another question: %d", other.StatusCode)
	}
	if res := p.save(res, "blocked", "192.0.2.1"); res.StatusCode != 303 {
		t.Fatalf("saved anyway: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	// It is blocked already.
	if res := p.save(p.get(p.path), "http3", "on"); res.StatusCode != 303 {
		t.Errorf("another change: %d", res.StatusCode)
	}
}

func TestCloudflareOnlyWarnsIfTheDNSLeadsElsewhere(t *testing.T) {
	p := newAccessPanel(t)
	address := netip.MustParseAddr("203.0.113.5")
	p.names = api.CloudflareNames{Elsewhere: []api.NameAddresses{{Name: "a.example", Addresses: []netip.Addr{address}}, {Name: "www.a.example"}}}
	res := p.save(p.get(p.path), "cloudflare_only", "on")
	if res.StatusCode != 200 || p.access().CloudflareOnly {
		t.Fatalf("%d", res.StatusCode)
	}
	wantText(t, "the question", res, "a.example leads to 203.0.113.5", "www.a.example has no DNS record", "nobody can open the site")
	// Many names have several addresses, in another order every time.
	p.names.Elsewhere[0].Addresses[0] = netip.MustParseAddr("203.0.113.6")
	if res := p.save(res); res.StatusCode != 303 || !p.access().CloudflareOnly {
		t.Fatalf("saved anyway: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	wantText(t, "the state", p.get(p.path+"/cloudflare"), "a.example leads to 203.0.113.6, which is not an address of Cloudflare.", "nobody can open")
	p.names.Elsewhere[0].Addresses = append(p.names.Elsewhere[0].Addresses, netip.MustParseAddr("2001:db8:5::5"))
	wantText(t, "two addresses", p.get(p.path+"/cloudflare"), "a.example leads to 203.0.113.6 and 2001:db8:5::5, which are not addresses of Cloudflare.")
	if !strings.Contains(p.get(p.path).body, `hx-get="`+p.path+`/cloudflare"`) {
		t.Error("the tab does not load the state")
	}
	// Other changes do not ask again.
	if res := p.save(p.get(p.path), "http3", "on"); res.StatusCode != 303 {
		t.Errorf("another change: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")

	res = p.save(p.get(p.path), "cloudflare_only", "-")
	wantText(t, "the question", res, "Everybody can reach the site directly, past Cloudflare")
	if strings.Contains(res.text(), "also changes") {
		t.Errorf("nothing else is changed: %s", res.text())
	}
	p.confirm(res)
	p.finish(store.JobSucceeded, "")
	p.names = api.CloudflareNames{Unknown: []string{"a.example"}}
	wantText(t, "the state before", p.get(p.path+"/cloudflare"), "Wait with this until every name of the site leads to Cloudflare. a.example could not be looked up")
	wantText(t, "no answer", p.save(p.get(p.path), "cloudflare_only", "on"), "a.example could not be looked up")
	p.namesErr = errors.New("broken")
	wantText(t, "no agent", p.save(p.get(p.path), "cloudflare_only", "on"), "could not be checked")
	p.names, p.namesErr = api.CloudflareNames{}, nil
	wantText(t, "the right DNS", p.get(p.path+"/cloudflare"), "All names of the site lead to Cloudflare")
	if res := p.save(p.get(p.path), "cloudflare_only", "on"); res.StatusCode != 303 {
		t.Errorf("the right DNS: %d", res.StatusCode)
	}
}

func TestPasswordOfASite(t *testing.T) {
	p := newAccessPanel(t)
	path := p.path + "/password"
	res := p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, codeField, p.code())
	if res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if len(p.hashed) != 1 || p.hashed[0] != sitePassword || *p.access().BasicAuth != (api.BasicAuth{User: "bob", Hash: siteHash}) {
		t.Errorf("hashed %q, stored %+v", p.hashed, p.access().BasicAuth)
	}
	job := p.site().Job
	if job.Title != "Set the password of a.example" {
		t.Errorf("job %q", job.Title)
	}
	p.finish(store.JobSucceeded, "")
	page := p.get(p.path)
	wantText(t, "with a password", page, "bob")
	if strings.Contains(page.body, "$6$") {
		t.Error("the page has the hash")
	}

	// Another name keeps the password. So does every other change.
	if res := p.change(page, path, "user", "eve", codeField, p.code()); res.StatusCode != 303 || len(p.hashed) != 1 || *p.access().BasicAuth != (api.BasicAuth{User: "eve", Hash: siteHash}) {
		t.Errorf("%d, hashed %d, %+v", res.StatusCode, len(p.hashed), p.access().BasicAuth)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.save(p.get(p.path), "http3", "on"); res.StatusCode != 303 || p.access().BasicAuth == nil {
		t.Errorf("%d %+v", res.StatusCode, p.access())
	}
	p.finish(store.JobSucceeded, "")

	res = p.change(p.get(p.path), path+"/delete")
	wantText(t, "the question", res, "removes the password of a.example", "user name eve", "Everybody on the internet")
	if res := p.confirm(res); res.StatusCode != 303 || p.access().BasicAuth != nil || !p.access().HTTP3 {
		t.Errorf("%d %+v", res.StatusCode, p.access())
	}
	p.finish(store.JobSucceeded, "")
	want := []string{"password set for the user bob", "user of the password: eve instead of bob", "HTTP/3: on", "password of the user eve removed"}
	for i, line := range p.changes() {
		if !strings.HasSuffix(line, " | "+want[i]) {
			t.Errorf("audit log %q, want %q", line, want[i])
		}
	}
}

func TestPasswordErrors(t *testing.T) {
	p := newAccessPanel(t)
	path := p.path + "/password"
	jobs := p.jobs()
	for _, tt := range []struct{ user, password, field, want string }{
		{"", sitePassword, "user", "Enter a user name."},
		{"a:b", sitePassword, "user", "The user name must have"},
		{"bob", "", "password", "Enter a password."},
		{"bob", "short", "password", "The password must have 8 to 128 characters."},
	} {
		res := p.change(p.get(p.path), path, "user", tt.user, "password", tt.password)
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt(tt.field), tt.want) || res.form(path).Get("user") != tt.user {
			t.Errorf("%+v: %d %q", tt, res.StatusCode, res.errorAt(tt.field))
		}
		if tt.password != "" && strings.Contains(res.body, tt.password) {
			t.Errorf("%+v: the page repeats the password", tt)
		}
	}
	if len(p.hashed) > 0 {
		t.Errorf("hashed %q", p.hashed)
	}
	old := p.get(p.path)
	p.hashErr = rpc.Failed("the password could not be hashed", nil)
	res := p.change(old, path, "user", "bob", "password", sitePassword, codeField, p.code())
	if res.StatusCode != 502 || p.jobs() != jobs {
		t.Errorf("the agent fails: %d", res.StatusCode)
	}
	wantText(t, "the agent fails", res, "nothing was changed")
	p.hashErr = nil

	if res := p.save(old, "http3", "on"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	hashed := len(p.hashed)
	res = p.change(old, path, "user", "bob", "password", sitePassword)
	if res.StatusCode != 409 || res.form(path).Get("user") != "bob" || len(p.hashed) != hashed {
		t.Errorf("an old page: %d", res.StatusCode)
	}
	wantText(t, "an old page", res, "Enter the password again")
	if res := p.post(path+"/delete", "version", "1"); res.StatusCode != 409 {
		t.Errorf("an old page, removal: %d", res.StatusCode)
	}
}

func TestSitePasswordStaysSecret(t *testing.T) {
	p := newAccessPanel(t)
	path := p.path + "/password"
	bodies := p.change(p.get(p.path), path, "user", "bob", "password", sitePassword).body // without a code
	bodies += p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, codeField, "123456").body
	bodies += p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, codeField, p.code()).body
	bodies += p.get(fmt.Sprintf("/jobs/%d", p.site().Job.ID)).body
	p.finish(store.JobSucceeded, "")
	bodies += p.change(p.get(p.path), path, "user", "a:b", "password", sitePassword).body
	bodies += p.post(path, "version", "1", "user", "bob", "password", sitePassword).body
	p.hashErr = rpc.Failed("no", nil)
	bodies += p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, codeField, p.code()).body
	bodies += p.get(p.path).body
	if strings.Contains(bodies, sitePassword) || strings.Contains(bodies, "$6$") {
		t.Error("a page has the password or its hash")
	}
	if log := p.log.String() + strings.Join(p.audited(), "\n"); strings.Contains(log, sitePassword) || strings.Contains(log, "$6$") {
		t.Errorf("a log has the password or its hash:\n%s", log)
	}
	for _, suffix := range []string{"", "-wal"} {
		if data, err := os.ReadFile(p.panel.path + suffix); err != nil || strings.Contains(string(data), sitePassword) {
			t.Errorf("database%s: %v, or it has the password", suffix, err)
		}
	}
}

func TestPasswordOverHTTPIsWarnedAbout(t *testing.T) {
	p := newAccessPanel(t)
	p.redirect = false
	const warning = "can be read by others on the way"
	if strings.Contains(p.get(p.path+"/now").text(), warning) {
		t.Error("a warning without a password")
	}
	p.change(p.get(p.path), p.path+"/password", "user", "bob", "password", sitePassword, codeField, p.code())
	p.finish(store.JobSucceeded, "")
	wantText(t, "without https", p.get(p.path+"/now"), warning, "Asks for a password")
	p.redirect = true
	if strings.Contains(p.get(p.path+"/now").text(), warning) {
		t.Error("a warning with https")
	}
}

func TestWhereThePasswordGoesOverHTTP(t *testing.T) {
	names := func(domain, other bool) []api.TLSName {
		return []api.TLSName{{Name: "a.test", Covered: domain}, {Name: "www.a.test", Covered: other}}
	}
	for _, tt := range []struct {
		name                      string
		redirect, mainOnly, warns bool
		names                     []api.TLSName
	}{
		{"no redirect", false, false, true, names(true, true)},
		{"no redirect, domain only", false, true, true, names(true, true)},
		{"all names", true, false, false, names(true, true)},
		{"another name stays on http", true, false, true, names(true, false)},
		{"another name is sent on to the domain", true, true, false, names(true, false)},
		{"the domain itself stays on http", true, true, true, names(false, true)},
		{"no names known", true, true, true, nil},
		{"an earlier name stays on http", true, false, false, append(names(true, true), api.TLSName{Name: "was.test"})},
	} {
		spec := api.SiteSpec{Former: []ident.Domain{domain("was.test")}, Access: api.AccessSpec{MainDomainOnly: tt.mainOnly}}
		if got := passwordOverHTTP(api.TLSState{Redirect: tt.redirect, Names: tt.names}, spec); got != tt.warns {
			t.Errorf("%s: %t", tt.name, got)
		}
	}
}

// What the form promises has to fit, also if every character is sent encoded.
func TestTheLargestAccessForm(t *testing.T) {
	p := newAccessPanel(t)
	var redirects, blocked []string
	for i := range api.MaxRedirects {
		from := fmt.Sprintf("/%03d", i)
		redirects = append(redirects, from+strings.Repeat("@", 255-len(from))+" /"+strings.Repeat("@", 499)+" 302")
	}
	for i := range api.MaxBlockedIPs {
		blocked = append(blocked, fmt.Sprintf("2001:db8:1111:2222:3333:4444:%x:0/127", 0x1000+i))
	}
	res := p.confirm(p.save(p.get(p.path), "redirects", strings.Join(redirects, "\r\n"), "blocked", strings.Join(blocked, "\r\n")))
	if res.StatusCode != 303 || len(p.access().Redirects) != api.MaxRedirects || len(p.access().BlockedIPs) != api.MaxBlockedIPs {
		t.Errorf("%d %.300s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	if res := p.post(p.path, "version", p.version(), "redirects", strings.Repeat("x", maxAccessBody)); res.StatusCode != 413 {
		t.Errorf("an even larger form: %d", res.StatusCode)
	}
	if res := p.post(p.path+"/password", "version", p.version(), "user", strings.Repeat("x", maxBody)); res.StatusCode != 413 {
		t.Errorf("a large form of the other kind: %d", res.StatusCode)
	}
}

// Whoever has only the session must not get around the password of a site.
func TestThePasswordOfASiteNeedsACode(t *testing.T) {
	p := newAccessPanel(t)
	path := p.path + "/password"
	jobs := p.jobs()
	for code, want := range map[string]string{"": "Enter a new code to confirm this.", "123456": "Wrong code."} {
		res := p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, codeField, code)
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt(codeField), want) || res.form(path).Get("user") != "bob" || res.form(path).Get("password") != "" ||
			res.errorAt("password") != "Enter the password again." {
			t.Errorf("code %q: %d %q %q", code, res.StatusCode, res.errorAt(codeField), res.errorAt("password"))
		}
	}
	// What cannot work does not use up a code.
	unused := p.code()
	if res := p.change(p.get(p.path), path, "user", "a:b", "password", sitePassword, codeField, unused); res.StatusCode != 422 || res.errorAt("user") == "" {
		t.Errorf("a wrong user name: %d", res.StatusCode)
	}
	if p.jobs() != jobs || len(p.hashed) > 0 {
		t.Error("something was changed without a code")
	}
	if res := p.change(p.get(p.path), path, "user", "bob", "password", sitePassword, codeField, unused); res.StatusCode != 303 {
		t.Errorf("with a code: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	p.wantAudit(fmt.Sprintf("admin | site.apply | Set the password of a.example | %s | queued as job %d", clientIP, p.site().Job.ID))

	// Neither does it need a code to make the site less open.
	if res := p.save(p.get(p.path), "blocked", "198.51.100.0/24", "http3", "on"); res.StatusCode != 303 {
		t.Errorf("more blocked addresses: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	if res := p.save(p.get(p.path), "blocked", "198.51.100.0/23"); res.StatusCode != 303 {
		t.Errorf("a larger network: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	wantText(t, "a smaller one", p.save(p.get(p.path), "blocked", "198.51.100.0/24"), "only blocked in part from then on: 198.51.100.0/23")
	removal := path + "/delete"
	res := p.change(p.get(p.path), removal)
	if !res.isQuestion() || p.access().BasicAuth == nil {
		t.Errorf("the password went without a code: %d", res.StatusCode)
	}
}

// Somebody without the authenticator must not get in several steps what one step refuses him.
func TestNoWayAroundTheQuestionAboutRedirects(t *testing.T) {
	p := newAccessPanel(t)
	site := p.site()
	settings := sitePath(site) + "/settings"

	// The panel never knows where the DNS of a name leads, also not that of an alias.
	if res := p.confirmed(p.get(settings), settings, "aliases", "evil.example"); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	res := p.save(p.get(p.path), "redirects", "/app.js https://evil.example/x.js")
	if !res.isQuestion() || len(p.access().Redirects) > 0 {
		t.Fatalf("a redirect to an alias: %d %s", res.StatusCode, res.text())
	}
	wantText(t, "an alias", res, "Whoever opens /app.js is sent to https://evil.example/x.js (301), which is another name than a.example.")

	// What a visitor has uploaded is in the site itself.
	if res := p.save(p.get(p.path), "redirects", "/ /uploads/1.html"); !res.isQuestion() {
		t.Errorf("a redirect within the site: %d", res.StatusCode)
	}
	// A present one is changed bit by bit, with the site disabled or not.
	if res := p.confirm(p.save(p.get(p.path), "redirects", "/a /b 302")); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.change(p.get(settings), settings, "enabled", "-"); res.StatusCode != 303 {
		t.Fatal(res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	for _, redirects := range []string{"/a /b 301", "/a /c 302", "/b /b2 302", "/a /b 302\n/x /y"} {
		if res := p.save(p.get(p.path), "redirects", redirects); !res.isQuestion() {
			t.Errorf("%q: %d", redirects, res.StatusCode)
		}
	}
	for _, redirects := range []string{"/a /b 302", ""} { // the same, or none
		if res := p.save(p.get(p.path), "redirects", redirects); res.StatusCode != 303 {
			t.Errorf("%q: %d", redirects, res.StatusCode)
		}
		p.finish(store.JobSucceeded, "")
	}
}

// Blocking more first does not help to unblock something later.
func TestNoWayAroundTheQuestionAboutBlockedAddresses(t *testing.T) {
	p := newAccessPanel(t)
	for _, step := range []struct {
		blocked string
		asks    bool
	}{
		{"198.51.100.0/24", false}, {"198.51.100.0/24 198.51.0.0/16", false}, {"198.51.0.0/16", false}, // covers the first
		{"198.51.100.0/24", true}, {"198.51.0.0/17 198.51.128.0/18", true}, {"", true},
	} {
		res := p.save(p.get(p.path), "blocked", step.blocked)
		if res.isQuestion() != step.asks {
			t.Fatalf("%q: a question: %v", step.blocked, !step.asks)
		}
		if !step.asks {
			p.finish(store.JobSucceeded, "")
		}
	}
}
