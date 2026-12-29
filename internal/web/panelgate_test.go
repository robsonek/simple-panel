package web

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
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

func TestTheServerPageSaysWhereThePanelIs(t *testing.T) {
	p := newServerPanel(t)
	const name = "Address of the panel"
	panel := domain("panel.example")
	for _, c := range []struct {
		domain    bool
		atAddress bool
		want      string
	}{
		{true, false, "https://panel.example"},
		{true, true, "https://panel.example Also at the address of the server, as long as it has no certificate"},
		{false, true, "At the address of the server. It has no domain."},
	} {
		p.settings.Access, p.status.Panel = &api.PanelAccess{AtAddress: c.atAddress}, ident.Domain{}
		if c.domain {
			p.status.Panel = panel
		}
		if got := p.get("/server").rowOf(name); !strings.HasPrefix(got, c.want) || !c.atAddress && got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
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
	if page.form("/server/gate").Get("user") != "panel" || strings.Contains(page.body, `action="/server/gate/remove"`) {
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
		"everybody":       {"0.0.0.0/0", "Everybody with an IPv4 address would be left out. Remove the password instead."},
		"two halves":      {"::/1, 8000::/1", "Everybody with an IPv6 address would be left out."},
		"far too many":    {manyAddresses(501), "At most 500 addresses and networks can be left out."},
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
