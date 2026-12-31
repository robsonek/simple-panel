package web

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/rpc/rpctest"
	"github.com/robsonek/simple-panel/internal/store"
)

const (
	gatePassword = "in front of it"
	gateHash     = "$6$salt$hash"
)

// hashesPasswords has the agent of a serverPanel hash passwords as well.
func (p *serverPanel) hashesPasswords(fails bool) {
	next := p.agent
	p.setAgent(rpctest.Handler(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op != api.OpSiteHashPassword {
			return next(op, req, progress)
		}
		var typed api.SitePassword
		if err := json.Unmarshal(req, &typed); err != nil || typed.Password != gatePassword {
			p.t.Errorf("hash %s: %v", req, err)
		}
		if fails {
			return nil, rpc.Failed("no", nil)
		}
		return api.SitePasswordHash{Hash: gateHash}, nil
	}))
}

func TestThePasswordInFrontOfThePanel(t *testing.T) {
	p := newServerPanel(t)
	row := func() string { return p.get("/server").rowOf("Password in front of the panel") }
	if got := row(); got != "Not known" {
		t.Errorf("not known: %q", got)
	}
	p.settings.Access = &api.PanelAccess{}
	page := p.get("/server")
	if got := page.rowOf("Password in front of the panel"); !strings.HasPrefix(got, "Off Change") {
		t.Errorf("without one: %q", got)
	}
	if page.form("/server/gate").Get("user") != "" || strings.Contains(page.body, "placeholder=") || strings.Contains(page.body, `action="/server/gate/remove"`) {
		t.Error("the form of a panel without a password")
	}
	p.hashesPasswords(false)
	set := func(fields ...string) response { return p.post("/server/gate", fields...) }
	jobs := p.jobs()
	for name, c := range map[string]struct {
		fields []string
		want   string
	}{
		"no password":   {[]string{"user", "team", "code", "x"}, "Enter a password."},
		"a short one":   {[]string{"user", "team", "password", "short but ok"[:11]}, "12 to 128 characters"},
		"another sign":  {[]string{"user", "team", "password", "zażółć gęślą jaźń"}, "the letters a to z"},
		"no name":       {[]string{"user", " ", "password", gatePassword}, "Enter a user name."},
		"a wrong name":  {[]string{"user", "a:b", "password", gatePassword}, "The user name must have"},
		"no code":       {[]string{"user", "team", "password", gatePassword}, "Enter the password again."},
		"a wrong code":  {[]string{"user", "team", "password", gatePassword, codeField, "000000"}, "Enter the password again."},
		"the same name": {[]string{"user", "team"}, "Enter a password."},
	} {
		res := set(c.fields...)
		if res.StatusCode != 422 || !strings.Contains(res.text(), c.want) || strings.Contains(res.body, gatePassword) || !strings.Contains(res.body, `<details class="fold-row" open>`) {
			t.Errorf("%s: %d, %q is missing, or the password is there", name, res.StatusCode, c.want)
		}
	}
	if p.jobs() != jobs {
		t.Fatal("a mistake starts a job")
	}
	p.hashesPasswords(true)
	if res := set("user", "team", "password", gatePassword, codeField, p.code()); res.StatusCode != 502 || p.jobs() != jobs {
		t.Errorf("without a hash: %d", res.StatusCode)
	}
	p.hashesPasswords(false)
	if res := set("user", "team", "password", gatePassword, codeField, p.code()); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if job, payload := p.lastJob(); job.Op != api.OpPanelGate || payload != `{"Auth":{"User":"team","Hash":"`+gateHash+`"}}` || job.Title != "Set the password in front of the panel, with the user name team" {
		t.Errorf("%+v %s", job, payload)
	}
	if all := strings.Join(p.audited(), "\n") + p.log.String(); strings.Contains(all, gatePassword) || strings.Contains(all, gateHash) || !strings.Contains(all, "panel.gate") {
		t.Errorf("the logs: %s", all)
	}
	p.finish(store.JobSucceeded, "")

	p.settings.Access = &api.PanelAccess{Gate: true, Users: []string{"team", "anna"}, Unclear: true}
	if got := row(); !strings.HasPrefix(got, "On, user name: team and anna It is not certain") || p.get("/server").form("/server/gate").Get("user") != "team" {
		t.Errorf("with one: %q", got)
	}
	if res := set("user", ""); res.StatusCode != 422 || !strings.Contains(res.text(), "Enter a user name.") || res.form("/server/gate").Get("user") != "" {
		t.Errorf("without a name, although there is one: %d %q", res.StatusCode, res.form("/server/gate"))
	}
	question := p.post("/server/gate/remove")
	wantText(t, "question", question, "removes the password in front of the panel", "Everybody who can reach the panel then sees its sign-in")
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if job, payload := p.lastJob(); job.Op != api.OpPanelGate || payload != `{"Off":true}` || job.Title != "Remove the password in front of the panel" {
		t.Errorf("%+v %s", job, payload)
	}
}

func TestAddressesThatAreNotAskedForThePassword(t *testing.T) {
	p := newServerPanel(t)
	p.settings.Access = &api.PanelAccess{}
	p.hashesPasswords(false)
	const says = "From these addresses, nobody is asked for the password in front of the panel any more: "
	set := func(fields ...string) response {
		return p.post("/server/gate", append([]string{"user", "team"}, fields...)...)
	}
	payload := func() string { t.Helper(); _, payload := p.lastJob(); return payload }
	jobs := p.jobs()
	wantText(t, "the form", p.get("/server"), "These addresses are not asked for it", "You are using "+clientIP+" now.")
	for name, c := range map[string][2]string{
		"no address":      {"192.0.2.7 x", "Invalid address"},
		"everybody":       {"0.0.0.0/0", "Nobody with an IPv4 address would be asked for the password. Remove the password instead."},
		"all of IPv6":     {"192.0.2.7 ::/0", "Nobody with an IPv6 address would be asked for the password."},
		"the server":      {"127.0.0.1", "Nobody opens the panel from there."},
		"it within more":  {"192.0.2.7 0.0.0.0/1", "0.0.0.0/1 has addresses of this server itself in it"},
		"the server, v6":  {"::/16", "Nobody opens the panel from there."},
		"Cloudflare":      {"104.16.0.1", "104.16.0.1/32 has addresses of Cloudflare in it, so nobody who comes through its proxy would be asked."},
		"more than that":  {"192.0.2.7 2606::/16", "2606::/16 has addresses of Cloudflare in it"},
		"two halves":      {"::/1, 8000::/1", "Nobody with an IPv6 address would be asked for the password."},
		"far too many":    {manyAddresses(501), "At most 500 addresses and networks can do without the password."},
		"a line of nginx": {"192.0.2.7;}", "Invalid address"},
	} {
		res := set("password", gatePassword, "except", c[0], codeField, p.code())
		if res.StatusCode != 422 || !strings.Contains(res.text(), c[1]) || strings.Contains(res.body, gatePassword) || res.form("/server/gate").Get("except") != c[0] {
			t.Errorf("%s: %d, want %q: %.300q", name, res.StatusCode, c[1], res.form("/server/gate"))
		}
	}
	if p.jobs() != jobs {
		t.Fatal("a mistake starts a job")
	}

	// Nobody is asked so far, so a list opens nothing.
	if res := set("password", gatePassword, "except", "192.0.2.7\r\n2001:db8:1:2::9/64 192.0.2.7", codeField, p.code()); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if got, want := payload(), `{"Auth":{"User":"team","Hash":"`+gateHash+`"},"Except":["192.0.2.7/32","2001:db8:1:2::/64"]}`; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if last := p.audited(); !strings.Contains(strings.Join(last, "\n"), "panel.gate.except | 192.0.2.7 2001:db8:1:2::/64") {
		t.Errorf("audit log: %q", last)
	}
	p.finish(store.JobSucceeded, "")

	// From now on, another address is less than there was. The form says which, and only then takes the code.
	p.settings.Access = &api.PanelAccess{Gate: true, Users: []string{"team"}, Except: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
	page := p.get("/server")
	if got := page.rowOf("Password in front of the panel"); !strings.HasPrefix(got, "On, user name: team 1 address or range is not asked for it.") || page.form("/server/gate").Get("except") != "192.0.2.0/24" {
		t.Errorf("%q, %q", got, page.form("/server/gate"))
	}
	jobs = p.jobs()
	list := []string{"except", "192.0.2.0/24 192.0.2.7 198.51.100.4"}
	res := set(append(list, codeField, p.code())...)
	if res.StatusCode != 409 || !strings.Contains(res.text(), says+"198.51.100.4.") || p.jobs() != jobs {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	read := res.form("/server/gate").Get(readField)
	if res := set(readField, read, "except", "192.0.2.0/24 203.0.113.0/24", codeField, p.code()); res.StatusCode != 409 || !strings.Contains(res.text(), says+"203.0.113.0/24.") {
		t.Errorf("what was read is for other addresses: %d %s", res.StatusCode, res.text())
	}
	if res := set(append(list, readField, read)...); res.StatusCode != 422 || p.jobs() != jobs {
		t.Errorf("without a code: %d", res.StatusCode)
	}
	if res := set(append(list, readField, read, codeField, p.code())...); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if job, payload := p.lastJob(); payload != `{"Auth":{"User":"team","Hash":""},"Except":["192.0.2.0/24","192.0.2.7/32","198.51.100.4/32"]}` ||
		job.Title != "Change who is asked for the password in front of the panel, with the user name team" {
		t.Errorf("%s %s", job.Title, payload)
	}
	p.finish(store.JobSucceeded, "")

	// What is refused anyway opens nothing, so the page does not ask about it.
	if res := set("except", "0.0.0.0/0", codeField, p.code()); res.StatusCode != 422 || strings.Contains(res.text(), says) {
		t.Errorf("everybody: %d %s", res.StatusCode, res.text())
	}
	// Fewer addresses open nothing.
	if res := set("except", "", codeField, p.code()); res.StatusCode != 303 || payload() != `{"Auth":{"User":"team","Hash":""}}` {
		t.Errorf("an empty list: %d %s", res.StatusCode, payload())
	}
	p.finish(store.JobSucceeded, "")
	// If nobody knows how it is, nobody can say what a list opens.
	p.settings.Access, jobs = nil, p.jobs()
	if res := set("password", gatePassword, "except", "192.0.2.7", codeField, p.code()); res.StatusCode != 503 || !strings.Contains(res.text(), "nothing was written") || p.jobs() != jobs {
		t.Errorf("not known: %d %s", res.StatusCode, res.text())
	}
}

// The form cannot give back a password. So an empty field no longer means that the present one stays, or whoever changes it and
// mistypes his code would believe that he has a new one.
func TestANewPasswordIsNotLostOnTheWay(t *testing.T) {
	p := newServerPanel(t)
	p.settings.Access = &api.PanelAccess{Gate: true, Users: []string{"team"}}
	jobs := p.jobs()
	for name, first := range map[string][]string{
		"no code":       {},
		"a wrong code":  {codeField, "000000"},
		"a wrong name":  {"user", "a:b", codeField, "x"},
		"a new address": {"except", "192.0.2.7", codeField, "x"},
		"not hashed":    nil,
	} {
		p.hashesPasswords(name == "not hashed")
		fields := append([]string{"password", gatePassword}, first...)
		if first == nil {
			fields = append(fields, codeField, p.code())
		}
		if !slices.Contains(fields, "user") {
			fields = append(fields, "user", "team")
		}
		back := p.post("/server/gate", fields...)
		if back.StatusCode < 400 || !strings.Contains(back.text(), "Enter the password again.") || strings.Contains(back.body, gatePassword) {
			t.Errorf("%s: %d %s", name, back.StatusCode, back.text())
		}
		if strings.Contains(back.text(), "Leave it empty to keep the present one") {
			t.Errorf("%s: the form says that an empty field keeps the present password, which it does not now", name)
		}
		p.hashesPasswords(false)
		form := back.form("/server/gate")
		form.Set("user", "team")
		for range 2 { // as it came back, with nothing but a code
			form.Set(codeField, p.code())
			if back = p.submit("/server/gate", form); back.StatusCode != 422 || !strings.Contains(back.text(), "Enter the password again.") || p.jobs() != jobs {
				t.Fatalf("%s, and only a code: %d %s", name, back.StatusCode, back.text())
			}
			form = back.form("/server/gate")
		}
		form.Set("password", gatePassword)
		form.Set(codeField, p.code())
		res := p.submit("/server/gate", form)
		if _, payload := p.lastJob(); res.StatusCode != 303 || !strings.Contains(payload, gateHash) {
			t.Fatalf("%s, and the password again: %d %s", name, res.StatusCode, res.text())
		}
		p.finish(store.JobSucceeded, "")
		jobs = p.jobs()
	}
}

func TestTheListOfTheGateIsNotLostOnTheWay(t *testing.T) {
	p := newServerPanel(t)
	p.settings.Access = &api.PanelAccess{}
	p.hashesPasswords(true)
	if res := p.post("/server/gate", "user", "team", "password", gatePassword, "except", "192.0.2.7", codeField, p.code()); res.StatusCode != 502 || res.form("/server/gate").Get("except") != "192.0.2.7" {
		t.Errorf("not hashed: %d %q", res.StatusCode, res.form("/server/gate"))
	}
	// The script asks the browser for a passkey only once the question was on the page.
	p.settings.Access = &api.PanelAccess{Gate: true, Users: []string{"team"}}
	if res := p.post("/server/gate", "user", "team", "except", "192.0.2.7", confirmPasskeyField, beginPasskey); res.body != `{"ask":true}` {
		t.Errorf("a passkey for a new address: %d %.200s", res.StatusCode, res.body)
	}
	// The audit log has the list only if it is another one, and as something that was asked for.
	log := func() string { return strings.Join(p.audited(), "\n") }
	p.hashesPasswords(false)
	p.settings.Access.Except = []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32")}
	if res := p.post("/server/gate", "user", "team", "except", "192.0.2.7", codeField, p.code()); res.StatusCode != 303 || strings.Contains(log(), "panel.gate.except") {
		t.Errorf("the same list: %d %s", res.StatusCode, log())
	}
	p.finish(store.JobSucceeded, "")
	if res := p.post("/server/gate", "user", "team", "except", "", codeField, p.code()); res.StatusCode != 303 || !strings.Contains(log(), "panel.gate.except | none | "+clientIP+" | requested") {
		t.Errorf("no list any more: %d %s", res.StatusCode, log())
	}
}

func TestTheFormOfTheGateSuggestsWhereSomebodyIs(t *testing.T) {
	p := newServerPanel(t)
	p.settings.Access = &api.PanelAccess{}
	const unseen = "The panel does not see your address behind the proxy of Cloudflare or through a tunnel, so this does not work there."
	for address, want := range map[string]string{
		"2001:db8:1:2:3:4:5:6": "You are using 2001:db8:1:2::/64 now.", "192.0.2.7": "You are using 192.0.2.7 now.",
		"127.0.0.1": unseen, "::1": unseen, "104.16.0.1": unseen, "2606:4700::1": unseen,
	} {
		r := httptest.NewRequestWithContext(t.Context(), "GET", "/server", nil)
		r.RemoteAddr = netip.AddrPortFrom(netip.MustParseAddr(address), 1234).String()
		if text := p.send(r).text(); !strings.Contains(text, want) || strings.Contains(text, "You are using") != strings.Contains(want, "You are using") {
			t.Errorf("%s: no %q", address, want)
		}
	}
}

func manyAddresses(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "10.0.%d.%d ", i/256, i%256)
	}
	return strings.TrimSpace(b.String())
}

func TestTheUsualNetworkOfAVisitor(t *testing.T) {
	for address, want := range map[string]string{"192.0.2.7": "192.0.2.7", "::ffff:192.0.2.7": "192.0.2.7", "2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64"} {
		if got := usualNetwork(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: %s, want %s", address, got, want)
		}
	}
}

// The list can get shorter between the look for the question and the change itself. An address that somebody has just taken off it
// must not come back without a word, whatever was confirmed.
func TestTheListOfTheGateGetsShorterMeanwhile(t *testing.T) {
	const says = "From these addresses, nobody is asked for the password in front of the panel any more: 192.0.2.7."
	for name, password := range map[string]string{"the password stays": "", "with a new password": gatePassword} {
		p := newServerPanel(t)
		p.hashesPasswords(false)
		long := &api.PanelAccess{Gate: true, Users: []string{"team"}, Except: []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32")}}
		short := &api.PanelAccess{Gate: true, Users: []string{"team"}}
		next, asked := p.agent, 0
		p.setAgent(rpctest.Handler(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
			if op == api.OpServerSettings {
				asked++
				if p.settings.Access = short; asked == 1 {
					p.settings.Access = long
				}
			}
			return next(op, req, progress)
		}))
		jobs := p.jobs()
		fields := []string{"user", "team", "except", "192.0.2.7", "password", password}
		res := p.post("/server/gate", append(fields, codeField, p.code())...)
		if res.StatusCode != 409 || !strings.Contains(res.text(), says) || p.jobs() != jobs || strings.Contains(res.body, gatePassword) {
			t.Fatalf("%s: %d %s", name, res.StatusCode, res.text())
		}
		if again := strings.Contains(res.text(), "Enter the password again."); again != (password != "") {
			t.Errorf("%s: asks for the password again: %t", name, again)
		}
		res = p.post("/server/gate", append(fields, readField, res.form("/server/gate").Get(readField), codeField, p.code())...)
		if res.StatusCode != 303 || p.jobs() != jobs+1 {
			t.Errorf("%s, once it was read: %d %s", name, res.StatusCode, res.text())
		}
	}
}
