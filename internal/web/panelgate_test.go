package web

import (
	"encoding/json"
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
	for _, path := range []string{"/server/gate", "/server/gate/remove"} {
		if res := p.post(path, "user", "team", "password", gatePassword, codeField, p.code()); res.StatusCode != 409 {
			t.Errorf("%s while it is being changed: %d", path, res.StatusCode)
		}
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
	if job, payload := p.lastJob(); job.Op != api.OpPanelGate || payload != `{"Auth":null}` || job.Title != "Remove the password in front of the panel" {
		t.Errorf("%+v %s", job, payload)
	}
}
