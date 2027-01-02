package web

import (
	"cmp"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
)

func networks(names ...string) (all []netip.Prefix) {
	for _, name := range names {
		if !strings.Contains(name, "/") {
			addr := netip.MustParseAddr(name)
			all = append(all, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		all = append(all, netip.MustParsePrefix(name))
	}
	return all
}

// directPanel has the database shop of a.example, open to these addresses, or closed without any.
func directPanel(t *testing.T, from ...string) (p *dbPanel, path string) {
	t.Helper()
	p = newDBPanel(t)
	_, path, _ = p.open("a.example", "kind", "static")
	p.has("a.example", "shop")
	if len(from) > 0 {
		p.change(func(db *api.Database) { db.Remote = &api.RemoteAccess{From: networks(from...), Passwords: 2} })
	}
	return p, path
}

// wants sends the form about direct access with other addresses.
func (p *dbPanel) wants(path, addresses string, fields ...string) response {
	p.t.Helper()
	action := path + "/direct"
	p.change(func(db *api.Database) {
		if isOpen(*db) {
			action += "/change"
		}
	})
	form := p.get(path).form(action)
	form.Set("addresses", addresses)
	for pair := range slices.Chunk(fields, 2) {
		form.Set(pair[0], pair[1])
	}
	return p.submit(action, form)
}

// lastRequest returns what the newest job asks for.
func (p *dbPanel) lastRequest() string {
	p.t.Helper()
	jobs, err := p.Store.RecentJobs(p.t.Context(), 1)
	if err != nil || len(jobs) == 0 {
		p.t.Fatal(jobs, err)
	}
	return jobs[0].Op + " " + string(jobs[0].Payload)
}

func TestTurnOnDirectAccess(t *testing.T) {
	p, path := directPanel(t)
	p.agentHas(func() { p.restart = true })
	page := p.get(path)
	wantText(t, "off", page, "Direct access Without SSH, for a program at the addresses that you enter: your computer or another server. shop Off Turn on Addresses", "You are using "+clientIP+" now.", "Read and change everything in the database Only read Continue")
	if form := page.form(path + "/direct"); form.Get("addresses") != clientIP || form.Get("rights") != "write" {
		t.Errorf("the form begins with %v", form)
	}
	if strings.Contains(page.text(), "Turn off") || strings.Contains(page.body, "shop-remote") {
		t.Errorf("off: %s", page.text())
	}
	if res := p.submit(path+"/direct/password", page.form(path+"/direct")); res.StatusCode != 409 || len(p.asked()) > 0 {
		t.Errorf("a password before the access was ever on: %d %s", res.StatusCode, res.text())
	}
	jobs := p.jobs()
	question := p.wants(path, "203.0.113.9\n2001:db8:1:2::/64")
	wantText(t, "the question", question, "Turn on direct access After this, programs at these addresses can sign in to the database shop of a.example, and read and change everything in it: 203.0.113.9 and 2001:db8:1:2::/64.",
		"MariaDB is restarted for this. For some seconds, no site on this server reaches its database. The next page shows a password for this access, once. The one of the application stays as it is. To confirm this, enter a new code.")
	if len(p.asked()) > 0 || p.jobs() != jobs {
		t.Fatalf("done without a code: %q", p.asked())
	}
	res := p.confirm(question)
	wantText(t, "the password", res, "Direct access to shop Copy the password now.", "Password "+dbPassword+" Copy User shop-remote Copy Server example.com Copy Port 3306 Copy Database shop Copy", "Turn on SSL in the program, or MariaDB refuses the connection. Being turned on Show progress",
		"shop Being turned on Only 203.0.113.9 and 2001:db8:1:2::/64")
	if want := []string{`db.remote_password {"Site":"a.example","Name":"shop","ID":"id-shop","Passwords":0}`}; !slices.Equal(p.asked(), want) {
		t.Errorf("asked %q", p.asked())
	}
	if got, want := p.lastRequest(), `db.remote {"Site":"a.example","Name":"shop","ID":"id-shop","From":["203.0.113.9/32","2001:db8:1:2::/64"],"Restart":true}`; got != want || p.jobs() != jobs+1 {
		t.Errorf("%d jobs, the last one is %s", p.jobs()-jobs, got)
	}
	p.wantAudit("admin | db.remote | Turn on direct access to the database shop of a.example | " + clientIP + " | queued as job 2")
	if made := "admin | db.remote_password | a.example shop | " + clientIP + " | ok"; !slices.Contains(p.audited(), made) {
		t.Errorf("the audit log lacks the password: %q", p.audited())
	}
	p.noSecret()

	// While that waits, nobody changes it again, and the page only offers to turn it off.
	page = p.get(path)
	if strings.Contains(page.body, dbPassword) || strings.Count(page.body, "/databases/direct") != 1 || page.form(path+"/direct/off").Get("name") != "shop" {
		t.Error("the page has the password, or another form for what waits")
	}
	for _, action := range []string{"", "/change", "/password"} {
		form := url.Values{"version": {p.version()}, "name": {"shop"}, "id": {"id-shop"}, "passwords": {"0"}, "addresses": {"203.0.113.9"}}
		if res := p.submit(path+"/direct"+action, form); res.StatusCode != 409 || !strings.Contains(res.text(), "Direct access to shop is being changed already") {
			t.Errorf("%q while a job waits: %d %s", action, res.StatusCode, res.text())
		}
	}
	p.finish(store.JobFailed, "")
	wantText(t, "failed", p.get(path), "shop Off The last change failed or was interrupted. Turn on")
	p.confirm(p.wants(path, "203.0.113.9"))
	p.finish(store.JobSucceeded, "")
	if text := p.get(path).text(); strings.Contains(text, "The last change") {
		t.Errorf("the failure of before is still there: %s", text)
	}
}

// The password counts as soon as the agent has made it, and nobody could read it later.
func TestThePasswordIsShownAlsoWithoutAJob(t *testing.T) {
	p, path := directPanel(t)
	question := p.wants(path, "203.0.113.9")
	p.full()
	jobs := p.jobs()
	res := p.confirm(question)
	if res.StatusCode != 500 || p.jobs() != jobs || strings.Contains(res.text(), "Being turned on") {
		t.Errorf("%d, %d jobs: %s", res.StatusCode, p.jobs()-jobs, res.text())
	}
	wantText(t, "the password", res, "The password below counts, but direct access was not turned on. Choose Turn on again: the password stays the same.", "Direct access to shop Copy the password now.", "Password "+dbPassword)
}

// Whoever closes something must not wait for a job that opens it. The jobs of a site run in their order, so the last one counts.
func TestTurnOffDirectAccessWhileAJobWaits(t *testing.T) {
	for _, before := range [][]string{nil, {"203.0.113.9"}} {
		p, path := directPanel(t, before...)
		if res := p.confirm(p.wants(path, "192.0.2.7")); res.StatusCode >= 400 {
			t.Fatal(res.StatusCode, res.text())
		}
		page := p.get(path)
		form := page.form(path + "/direct/off")
		if len(before) == 0 {
			form.Set("passwords", "0")
		}
		if res := p.submit(path+"/direct/off", form); res.StatusCode != 303 || p.lastRequest() != `db.remote {"Site":"a.example","Name":"shop","ID":"id-shop","Off":true}` {
			t.Errorf("%q: %d %s, %s", before, res.StatusCode, res.text(), p.lastRequest())
		}
		page = p.get(path)
		if wantText(t, "being turned off", page, "shop Being turned off Show progress"); strings.Contains(page.body, "/direct/off") {
			t.Errorf("%q: it can be turned off twice", before)
		}
		jobs := p.jobs()
		if res := p.submit(path+"/direct/off", form); res.StatusCode != 409 || p.jobs() != jobs {
			t.Errorf("%q: twice: %d", before, res.StatusCode)
		}
	}
}

// The look of the agent finishes what a job has begun, so its failure is only said until then.
func TestAFailureThatTheLookHasFinished(t *testing.T) {
	const failed = "The last change failed or was interrupted."
	p, path := directPanel(t, "203.0.113.9")
	p.confirm(p.wants(path, "192.0.2.7", "rights", "read"))
	p.finish(store.JobFailed, "")
	for step, change := range []func(*api.RemoteAccess){
		func(*api.RemoteAccess) {},
		func(r *api.RemoteAccess) { r.From = networks("192.0.2.7") },
		func(r *api.RemoteAccess) { r.ReadOnly, r.Trouble = true, api.RemoteNoRule },
		func(r *api.RemoteAccess) { r.Trouble = "" },
	} {
		p.change(func(db *api.Database) { change(db.Remote) })
		if says := strings.Contains(p.get(path).text(), failed); says != (step < 3) {
			t.Errorf("step %d: it says that the change has failed: %t", step, says)
		}
	}
	p.submit(path+"/direct/off", p.get(path).form(path+"/direct/change"))
	p.finish(store.JobInterrupted, "")
	wantText(t, "still on", p.get(path), failed)
	p.change(func(db *api.Database) { db.Remote.From, db.Remote.Trouble = nil, api.RemoteUnknown })
	const notOff = "Somebody may still get in. The panel tries again every minute."
	wantText(t, "not off yet", p.get(path), "shop Not known "+notOff+" "+failed+" Turn on")
	wantText(t, "the overview", p.get(strings.TrimSuffix(path, "/databases")+"?now=1"), notOff)
	p.change(func(db *api.Database) { db.Remote.Trouble = "" })
	if text := p.get(path).text(); strings.Contains(text, failed) || strings.Contains(text, notOff) {
		t.Errorf("off: %s", text)
	}
}

func TestDirectAccessThatIsOn(t *testing.T) {
	p, path := directPanel(t, "203.0.113.9", "2001:db8:1:2::/64")
	p.certificate = "PEM"
	page := p.get(path)
	wantText(t, "on", page, "shop On Only 203.0.113.9 and 2001:db8:1:2::/64 Change Server example.com Copy Port 3306 Copy Database shop Copy User shop-remote Copy CA certificate Download : CA certificate The password was shown once. Turn on SSL in the program, or MariaDB refuses the connection.", "Continue New password Turn off")
	if form := page.form(path + "/direct/change"); form.Get("addresses") != "203.0.113.9\n2001:db8:1:2::/64" {
		t.Errorf("the form begins with %v", form)
	}
	form := page.form(path + "/direct/change")

	question := p.submit(path+"/direct/password", form)
	wantText(t, "a new password", question, "This gives direct access to the database shop of a.example a new password, which the next page shows once. Programs with the present password are cut off until they get the new one. To confirm this")
	jobs := p.jobs()
	res := p.confirm(question)
	wantText(t, "a new password", res, "Password "+dbPassword, "User shop-remote")
	if want := []string{`db.remote_password {"Site":"a.example","Name":"shop","ID":"id-shop","Passwords":2}`}; !slices.Equal(p.asked(), want) || p.jobs() != jobs || strings.Contains(res.text(), "Being turned on") {
		t.Errorf("asked %q, %s", p.asked(), res.text())
	}
	p.noSecret()

	p.agentHas(func() { p.restart = true }) // which turning it off never says or does
	if res := p.submit(path+"/direct/off", form); res.StatusCode != 303 || p.lastRequest() != `db.remote {"Site":"a.example","Name":"shop","ID":"id-shop","Off":true}` {
		t.Errorf("off: %d, %s", res.StatusCode, p.lastRequest())
	}
	wantText(t, "being turned off", p.get(path), "shop Being turned off Show progress")

	// Somebody has turned it off or asked for a password since.
	p.finish(store.JobSucceeded, "")
	p.change(func(db *api.Database) { db.Remote.From = nil })
	for _, action := range []string{"/change", "/off"} {
		if res := p.submit(path+"/direct"+action, form); res.StatusCode != 409 || !strings.Contains(res.text(), "Direct access to shop has changed since you have opened this page") {
			t.Errorf("%s, although it is off: %d %s", action, res.StatusCode, res.text())
		}
	}
	// Off, a new password keeps out whoever knows the one from before, already when it is turned on again.
	page = p.get(path)
	if !strings.Contains(page.text(), "Continue New password") || strings.Contains(page.text(), "Turn off") {
		t.Errorf("off, with a password: %s", page.text())
	}
	jobs = p.jobs()
	question = p.submit(path+"/direct/password", page.form(path+"/direct"))
	wantText(t, "a new password while it is off", question, "This gives direct access to the database shop of a.example a new password, which the next page shows once. To confirm this")
	if res := p.confirm(question); !strings.Contains(res.text(), "Password "+dbPassword) || strings.Contains(res.text(), "Being turned on") || p.jobs() != jobs || len(p.asked()) != 2 {
		t.Errorf("a new password while it is off: %d %s, asked %q", res.StatusCode, res.text(), p.asked())
	}
	// On again, with the password from before.
	question = p.wants(path, "192.0.2.7")
	wantText(t, "on again", question, "Turn on direct access After this,", "The password stays the same as before. If somebody else may know it, go back and choose New password first. To confirm this")
	if res := p.confirm(question); res.StatusCode != 303 || len(p.asked()) != 2 || !strings.Contains(p.lastRequest(), `"From":["192.0.2.7/32"]`) {
		t.Errorf("on again: %d, %q, %s", res.StatusCode, p.asked(), p.lastRequest())
	}
	p.finish(store.JobSucceeded, "")
	p.change(func(db *api.Database) { db.Remote.From, db.Remote.Passwords = networks("203.0.113.9"), 3 })
	if res := p.submit(path+"/direct/password", form); res.StatusCode != 409 || len(p.asked()) != 2 {
		t.Errorf("after another password: %d %s", res.StatusCode, res.text())
	}
}

// Whatever lets somebody in who does not get in now, or lets him do more, needs a code. The question says everything that is new.
func TestTheQuestionBeforeDirectAccess(t *testing.T) {
	const restart, off, code = "MariaDB is restarted for this.", "off the list for the database shop, but does not change the password. If somebody is to be out for good, choose New password afterwards.", "enter a new code"
	const lets = "programs at these addresses can sign in to the database shop"
	admins := func(p *dbPanel) { p.others = []string{"admin@%", "root@10.0.0.%"} }
	for name, tt := range map[string]struct {
		before   []string
		readOnly bool // before
		change   func(p *dbPanel)
		wants    string
		rights   string
		says     []string // none if it is done without a question
	}{
		"another address":        {before: []string{"203.0.113.9"}, wants: "203.0.113.9 203.0.113.10", says: []string{lets, "203.0.113.9 and 203.0.113.10. New access: 203.0.113.10.", code}},
		"a wider one":            {before: []string{"203.0.113.9"}, wants: "203.0.113.0/24", says: []string{lets, code}},
		"a wider one, the same":  {before: []string{"203.0.113.0"}, wants: "203.0.113.0/24", says: []string{lets, code}},
		"the same":               {before: []string{"203.0.113.9"}, wants: "203.0.113.9"},
		"one less":               {before: []string{"203.0.113.9", "203.0.113.10"}, wants: "203.0.113.9", says: []string{"This takes 203.0.113.10 " + off}},
		"a narrower one":         {before: []string{"203.0.113.0/24"}, wants: "203.0.113.9", says: []string{"This takes 203.0.113.0/24 " + off}},
		"another one instead":    {before: []string{"203.0.113.9"}, wants: "192.0.2.7", says: []string{lets, "New access: 192.0.2.7.", "This takes 203.0.113.9 " + off, code}},
		"only read":              {before: []string{"203.0.113.9"}, wants: "203.0.113.9", rights: "read"},
		"no longer only read":    {before: []string{"203.0.113.9"}, readOnly: true, wants: "203.0.113.9", rights: "write", says: []string{"read and change everything in it", code}},
		"only read from more":    {before: []string{"203.0.113.9"}, readOnly: true, wants: "203.0.113.0/24", says: []string{"and read everything in it", code}},
		"it has to listen again": {before: []string{"203.0.113.9"}, change: func(p *dbPanel) { p.restart = true }, wants: "203.0.113.9", says: []string{lets, restart, code}},
		"accounts of others":     {change: func(p *dbPanel) { p.restart = true; admins(p) }, wants: "203.0.113.9", says: []string{restart, "MariaDB then also lets these accounts in, which somebody has made on the server: admin@% and root@10.0.0.%.", code}},
		"they get in already":    {change: admins, wants: "203.0.113.9", says: []string{lets, "The next page shows a password", code}},
	} {
		p, path := directPanel(t, tt.before...)
		if len(tt.before) > 0 {
			p.change(func(db *api.Database) { db.Remote.ReadOnly = tt.readOnly })
		}
		if tt.change != nil {
			p.agentHas(func() { tt.change(p) })
		}
		var fields []string
		if tt.rights != "" {
			fields = []string{"rights", tt.rights}
		}
		res := p.wants(path, tt.wants, fields...)
		if res.isQuestion() != (len(tt.says) > 0) || len(tt.says) == 0 && res.StatusCode != 303 {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
			continue
		}
		wantText(t, name, res, tt.says...)
		for _, never := range []string{restart, off, code, "admin@%"} {
			if len(tt.before) == 0 && strings.Contains(res.text(), "New access: ") {
				t.Errorf("%s: all of them are new: %s", name, res.text())
			}
			if strings.Contains(res.text(), never) != strings.Contains(strings.Join(tt.says, " "), never) {
				t.Errorf("%s: %q in %s", name, never, res.text())
			}
		}
		if len(tt.says) == 0 || name == "it has to listen again" { // which asks nothing if it does by then
			continue
		}
		// What has changed since then is asked again.
		p.agentHas(func() { p.restart = !p.restart })
		jobs := p.jobs()
		again := p.submit(path+"/direct/change", res.inputs())
		if len(tt.before) == 0 {
			again = p.submit(path+"/direct", res.inputs())
		}
		if p.jobs() != jobs || len(p.asked()) > 0 {
			t.Errorf("%s: done, although it does something else now: %d %s", name, again.StatusCode, again.text())
		}
	}
}

// Between the look at the question and the job, MariaDB can have been started again, and then the job would restart it.
func TestDirectAccessIsOnlyWhatWasConfirmed(t *testing.T) {
	p, path := directPanel(t)
	question, asked := p.wants(path, "203.0.113.9"), 0
	p.agentHas(func() {
		p.outside = func() { asked++; p.restart = asked > 1 }
	})
	jobs := p.jobs()
	if res := p.confirm(question); res.StatusCode != 409 || asked != 2 || p.jobs() != jobs || len(p.asked()) > 0 {
		t.Errorf("asked %d times: %d %s", asked, res.StatusCode, res.text())
	}
}

func TestDirectAccessThatIsRefused(t *testing.T) {
	many := make([]string, api.MaxRemoteAddresses+1)
	for i := range many {
		many[i] = fmt.Sprintf("203.0.113.%d", 2*i)
	}
	for _, before := range [][]string{nil, {"203.0.113.9"}} {
		p, path := directPanel(t, before...)
		jobs := p.jobs()
		for typed, says := range map[string]string{
			"":                      "Enter at least one address.",
			"203.0.113.300":         "203.0.113.300",
			"0.0.0.0/0":             "This covers every address: 0.0.0.0/0.",
			"::/1 8000::/1":         "This covers every address: ::/1 and 8000::/1.",
			"203.0.113.9 ::/0":      "This covers every address: ::/0.",
			strings.Join(many, " "): fmt.Sprintf("At most %d addresses and ranges.", api.MaxRemoteAddresses),
		} {
			res := p.wants(path, typed, "rights", "read")
			if res.StatusCode != 422 || !strings.Contains(res.errorAt("addresses-shop"), says) {
				t.Errorf("%q: %d %q", typed, res.StatusCode, res.errorAt("addresses-shop"))
			}
			if !strings.Contains(res.body, `<details class="fold-row" open>`) || !strings.Contains(res.body, `value="read" checked`) {
				t.Errorf("%q: the form does not come back", typed)
			}
		}
		p.agentHas(func() { p.lets = true })
		if res := p.wants(path, "192.0.2.7"); res.StatusCode != 409 {
			t.Errorf("a firewall that lets everybody in: %d %s", res.StatusCode, res.text())
		}
		p.agentHas(func() { p.firewallOff, p.lets = true, false })
		if res := p.wants(path, "192.0.2.7"); res.StatusCode != 409 || !strings.Contains(res.text(), "The firewall is off or lets everybody in, so everybody could reach MariaDB. Nothing was changed.") || !strings.Contains(res.body, ">192.0.2.7</textarea>") {
			t.Errorf("without the firewall: %d %s", res.StatusCode, res.text())
		}
		if p.jobs() != jobs || len(p.asked()) > 0 {
			t.Errorf("done nevertheless: %q", p.asked())
		}
	}

	// This version of the agent may refuse it. Then there is no job, and no password.
	p, path := directPanel(t)
	p.agentHas(func() {
		p.answer = answered(rpc.Conflict("this version of the panel cannot open a database to other addresses yet"))
	})
	jobs := p.jobs()
	if res := p.confirm(p.wants(path, "203.0.113.9")); res.StatusCode != 409 || p.jobs() != jobs || !strings.Contains(res.text(), "cannot open a database to other addresses yet") || strings.Contains(res.text(), "Copy the password now") {
		t.Errorf("the agent refuses: %d %s", res.StatusCode, res.text())
	}
}

// Nobody gets in although it is on: the row says why, and so does the overview.
func TestDirectAccessWithTrouble(t *testing.T) {
	for trouble, says := range map[string]string{
		"": "", api.RemoteNoFirewall: "The firewall is off or lets everybody in. Direct access is closed until that is solved. Go to Firewall",
		api.RemoteNoRule: "The firewall does not let these addresses in yet. The panel tries it again every minute. Go to Firewall",
		api.RemoteNoIPv6: "The firewall of this server has no rules for IPv6, so nobody gets in from an IPv6 address. Enter an IPv4 address instead.",
		api.RemoteLocked: "The panel keeps everybody out at the moment. It looks again every minute.", api.RemoteLocked + " because": "The panel keeps everybody out until this is solved: Line 3 of sshd_config is wrong.",
		api.RemoteNotListening: "MariaDB has not been restarted for direct access, so nobody gets in.", api.RemoteUnknown: "It is not certain whom the firewall lets in. Go to Firewall",
		"something new": "It is not certain whom the firewall lets in. Go to Firewall",
	} {
		p, path := directPanel(t, "203.0.113.9")
		kind, because := strings.CutSuffix(trouble, " because")
		p.change(func(db *api.Database) {
			if db.Remote.Trouble = kind; because {
				db.Remote.Reason = "line 3 of\nsshd_config is wrong"
			}
		})
		page, overview := p.get(path), p.get(strings.TrimSuffix(path, "/databases")+"?now=1")
		state := map[string]string{"": "On", api.RemoteNoFirewall: "Closed", api.RemoteNoRule: "Closed", api.RemoteNotListening: "Closed", api.RemoteLocked: "Closed", api.RemoteNoIPv6: "On"}[kind]
		only := " Only 203.0.113.9 "
		if state == "" { // others may get in as well
			only = " "
		}
		wantText(t, trouble, page, cmp.Or(state, "Not known")+only+says)
		wantText(t, trouble, overview, says)
		if orange := strings.Contains(page.body, "status-orange"); orange != (says != "") {
			t.Errorf("%q: orange is %v", trouble, orange)
		}
		if says == "" && strings.Contains(overview.text(), "irect access") {
			t.Errorf("without trouble the overview says %s", overview.text())
		}
	}
	p, path := directPanel(t, "2001:db8::/64")
	p.change(func(db *api.Database) { db.Remote.Trouble = api.RemoteNoIPv6 })
	wantText(t, "only IPv6", p.get(path), "Closed Only 2001:db8::/64 The firewall of this server has no rules for IPv6")
	// Only one that somebody can sign in to has a row.
	p, path = directPanel(t)
	p.change(func(db *api.Database) { db.Missing = true })
	if text := p.get(path).text(); strings.Contains(text, "Direct access") {
		t.Errorf("a database that is missing: %s", text)
	}
}

// PostgreSQL has its own port and certificate, and only this site notices a restart of it.
func TestDirectAccessToPostgres(t *testing.T) {
	const certificate = "-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\n"
	p := newDBPanel(t)
	_, path, _ := p.open("a.example", "kind", "static")
	p.withPostgres("shop")
	p.has("a.example", "blog")
	p.agentHas(func() { p.restart = true })
	wantText(t, "off", p.get(path), "Direct access Without SSH, for a program at the addresses that you enter: your computer or another server. shop Off Turn on Addresses")
	question := p.wants(path, "203.0.113.9")
	wantText(t, "the question", question, "sign in to the database shop of a.example, and read and change everything in it: 203.0.113.9.",
		"PostgreSQL of this site is restarted for this. For a moment, the site does not reach its databases there. No other site notices anything. The next page shows a password")
	if want := `{"Site":"a.example","Kind":"postgresql"}`; p.outsideOf != want || strings.Contains(question.text(), "MariaDB") {
		t.Errorf("asked about %s: %s", p.outsideOf, question.text())
	}
	wantText(t, "the password", p.confirm(question), "Password "+dbPassword+" Copy User shop-remote Copy Server example.com Copy Port 20007 Copy Database shop Copy", "Turn on SSL in the program, or PostgreSQL refuses the connection.")
	if got, want := p.lastRequest(), `db.remote {"Site":"a.example","Name":"shop","ID":"id-shop","Kind":"postgresql","From":["203.0.113.9/32"],"Restart":true}`; got != want {
		t.Errorf("the job: %s", got)
	}
	p.finish(store.JobSucceeded, "")

	// Each kind has its own certificate.
	p.change(func(db *api.Database) { db.Remote = &api.RemoteAccess{From: networks("203.0.113.9"), Passwords: 1} })
	if p.postgresCertificate = certificate; strings.Contains(p.get(path).body, "certificate/mariadb") {
		t.Error("a certificate for MariaDB, although none of its databases is open")
	}
	page := p.get(path)
	wantText(t, "on", page, "shop On Only 203.0.113.9 Change Server example.com Copy Port 20007 Copy Database shop Copy User shop-remote Copy CA certificate Download")
	for kind, want := range map[string]int{"postgresql": 200, "mariadb": 409, "x": 404} {
		file := p.get(path + "/direct/certificate/" + kind)
		if file.StatusCode != want || want == 200 && file.body != certificate {
			t.Errorf("the certificate of %s: %s, %s", kind, file.Status, file.text())
		}
	}
	p.change(func(db *api.Database) { db.Remote.Trouble = api.RemoteNotListening })
	wantText(t, "it does not listen", p.get(path), "Closed Only 203.0.113.9 PostgreSQL has not been restarted for direct access, so nobody gets in.")
	p.agentHas(func() { p.firewallOff = true })
	wantText(t, "no firewall", p.wants(path, "203.0.113.10"), "everybody could reach PostgreSQL. Nothing was changed.")
	p.speaks(anotherLanguage(t))
	p.agentHas(func() { p.firewallOff = false })
	for _, page := range []response{p.get(path), p.wants(path, "203.0.113.10")} {
		if found := englishOn(page, "shop_u", "shop", "blog_u", "blog", "a.example", "admin", "localhost", "SSH", "SFTP", "SSL", "KB", "MB", "remote"); len(found) > 0 {
			t.Errorf("in English: %q", found)
		}
	}
}

func TestDirectAccessInAnotherLanguage(t *testing.T) {
	for _, before := range [][]string{nil, {"203.0.113.9"}} {
		for name, change := range map[string]func(p *dbPanel){
			"usual": func(*dbPanel) {}, "trouble": func(p *dbPanel) { p.restart, p.others = true, []string{"admin@%"} },
			"no firewall": func(p *dbPanel) { p.firewallOff = true },
		} {
			p, path := directPanel(t, before...)
			p.agentHas(func() { change(p) })
			p.speaks(anotherLanguage(t))
			var pages []response
			for _, trouble := range []string{"", api.RemoteNoFirewall, api.RemoteNotListening, api.RemoteNoIPv6, api.RemoteLocked, api.RemoteUnknown} {
				if len(before) > 0 {
					p.change(func(db *api.Database) { db.Remote.Trouble, db.Remote.ReadOnly = trouble, trouble == "" })
				}
				pages = append(pages, p.get(path))
			}
			for _, typed := range []string{"", "0.0.0.0/0", "x", "192.0.2.7"} {
				pages = append(pages, p.wants(path, typed, "rights", "write"))
			}
			if last := pages[len(pages)-1]; last.isQuestion() {
				pages = append(pages, p.confirm(last), p.get(path),
					p.post(path+"/direct/off", "version", p.version(), "name", "shop", "id", "id-shop", "passwords", fmt.Sprint(len(before)*2)))
				p.finish(store.JobFailed, "")
				pages = append(pages, p.get(path))
				if len(before) > 0 {
					p.change(func(db *api.Database) { db.Remote.From, db.Remote.Trouble = nil, api.RemoteUnknown })
					pages = append(pages, p.get(path))
				}
			}
			for _, page := range pages {
				if found := englishOn(page, "shop_u", "shop", "blog", "a.example", "admin", "localhost", "MariaDB", "SSH", "SFTP", "SSL", "KB", dbPassword, "remote"); len(found) > 0 {
					t.Errorf("%s, %v: %d, in English: %q", name, before, page.StatusCode, found)
				}
			}
		}
	}
}

// Reports and mails get it from the dashboard: one warning about whom nobody reaches, and an urgent one about what may still be open.
func TestDirectAccessInTheReport(t *testing.T) {
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.status.Databases = []api.DatabaseTrouble{{Site: site.Spec.Domain, Name: "blog"}, {Site: domain("gone.example"), Name: "news", Open: true}, {Site: site.Spec.Domain, Name: "shop", Open: true}, {Site: site.Spec.Domain, Name: "wiki"}}
	wantBoth := func(report status.Report) {
		t.Helper()
		var found []string
		for _, problem := range report.Problems {
			if problem.Key == "database-access" {
				found = append(found, problem.Level+" "+strings.Join(problem.Names, "+")+": "+problem.Title)
				if about := strings.Join(problem.Names, " and "); !strings.Contains(problem.Text, " to "+about+".") || strings.Contains(problem.Text, "New password") != (problem.Level == "danger") {
					t.Errorf("%s: %s", problem.Title, problem.Text)
				}
			}
		}
		if want := []string{"danger news+shop: Direct access is off, but somebody may still get in", "warning blog+wiki: Direct access is on, but nobody gets in"}; !slices.Equal(found, want) {
			t.Errorf("%q, want %q", found, want)
		}
	}
	wantBoth(p.serverReport())
	if home := p.get("/"); strings.Count(home.body, `href="`+sitePath(site)+`/databases"`) != 2 {
		t.Errorf("not both lead to the tab: %q", regexp.MustCompile(`href="/sites[^"]*"`).FindAllString(home.body, -1))
	}
	// It was so before MariaDB fell silent: that is said, and that nobody knows it now.
	p.status.DatabasesUnknown = true
	report := p.serverReport()
	wantBoth(report)
	if !report.CanHave("database-access", "") {
		t.Errorf("not known, and the report does not say so: %+v", report.Unknown)
	}
	wantText(t, "both", p.get("/"), "Direct access is off, but somebody may still get in", "may still get in to news and shop.",
		"Direct access is on, but nobody gets in", "cannot connect to blog and wiki.", "could not be checked: the direct access to databases")
	p.status.Databases = nil
	if report := p.serverReport(); !report.CanHave("database-access", "") {
		t.Errorf("not known, and the report takes it for solved: %+v", report.Unknown)
	}
	wantText(t, "not known", p.get("/"), "could not be checked: the direct access to databases")
}

// A program that is to check the server wants a file.
func TestTheCertificateForDirectAccess(t *testing.T) {
	const certificate = "-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\n"
	p, path := directPanel(t, "203.0.113.9")
	p.certificateLater = true
	const later = "CA certificate Available after the next restart of MariaDB"
	wantText(t, "MariaDB goes on with one of its own", p.get(path), later)
	if res := p.get(path + "/direct/certificate/mariadb"); res.StatusCode != 409 || !strings.Contains(res.text(), later) {
		t.Errorf("without one: %s", res.Status)
	}
	p.certificate, p.certificateLater = certificate, false
	res := p.get(path)
	wantText(t, "with one", res, "CA certificate Download")
	link := regexp.MustCompile(`href="([^"]*certificate/mariadb)" download>`).FindStringSubmatch(res.body)
	if link == nil {
		t.Fatal(res.body)
	}
	file := p.get(link[1])
	if file.StatusCode != 200 || file.body != certificate || file.Header.Get("Content-Disposition") != `attachment; filename="simple-panel-ca.pem"` || file.Header.Get("Content-Type") != "application/x-pem-file" {
		t.Errorf("%s, %v, %q", file.Status, file.Header, file.body)
	}
	p.certificate = ""
	if text := p.get(path).text(); strings.Contains(text, "CA certificate") {
		t.Error("MariaDB shows another one, such as that of the owner")
	}
	p, path = directPanel(t)
	if text := p.get(path).text(); strings.Contains(text, "CA certificate") {
		t.Error("nobody comes in, so there is nothing to check")
	}
}
