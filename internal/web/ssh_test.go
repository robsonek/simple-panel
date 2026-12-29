package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/status"
)

const confirmCommand = "sudo simple-panel ssh confirm"

func TestOpenSSHIsReportedOnEveryPage(t *testing.T) {
	p := signedIn(t)
	open := api.SSHStatus{Passwords: true, Root: true}
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpServerStatus {
			return api.ServerStatus{SSH: open}, nil
		}
		return nil, nil
	})
	for _, path := range []string{"/sites", "/sites/new", "/jobs", "/account", "/no-such-page"} {
		if res := p.get(path); !strings.Contains(res.body, confirmCommand) {
			t.Errorf("%s has no warning", path)
		}
	}
	for want, ssh := range map[string]api.SSHStatus{
		"accepts passwords and logins of root": {Passwords: true, Root: true},
		"accepts passwords To":                 {Passwords: true},
		"accepts logins of root To":            {Root: true},
	} {
		open = ssh
		if res := p.get("/jobs"); !strings.Contains(res.text(), want) {
			t.Errorf("%+v: no %q in %s", ssh, want, res.text())
		}
	}
	// The next page after the confirmation no longer has it.
	open = api.SSHStatus{}
	if res := p.get("/jobs"); strings.Contains(res.body, confirmCommand) {
		t.Error("the warning stays")
	}
	if res := p.get("/jobs"); strings.Contains(res.text(), "SSH state unknown") {
		t.Error("the state is known")
	}
	// Whoever has not signed in is not told.
	open = api.SSHStatus{Passwords: true}
	p.cookie = nil
	if res := p.get("/login"); strings.Contains(res.body, confirmCommand) {
		t.Error("the login page tells how SSH is configured")
	}
}

func TestExceptionsOfSSHAreReported(t *testing.T) {
	p := signedIn(t)
	var ssh api.SSHStatus
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpServerStatus {
			return api.ServerStatus{SSH: ssh}, nil
		}
		return nil, nil
	})
	const exceptions, unclear = "SSH on this server makes exceptions", "cannot tell whether SSH lets some people in"
	if text := p.get("/jobs").text(); strings.Contains(text, exceptions) || strings.Contains(text, unclear) {
		t.Errorf("without a reason: %s", text)
	}
	ssh.Exceptions = []string{`FILE allows "PasswordAuthentication yes" below "Match Address 192.0.2.0/24"`}
	wantText(t, "exceptions", p.get("/jobs"), exceptions, ssh.Exceptions[0])
	ssh = api.SSHStatus{Unclear: true}
	wantText(t, "unclear", p.get("/jobs"), unclear)
	ssh = api.SSHStatus{Stale: true}
	wantText(t, "stale", p.get("/jobs"), "it has not read them since", "sudo systemctl reload ssh", "keep that session open", "in a second terminal")
	// The firewall may not let anybody in at the new port, so nobody is told to have it read the files.
	ssh = api.SSHStatus{Stale: true, OtherPort: true}
	page := p.get("/jobs")
	wantText(t, "another port", page, "it has not read them since", "Do not have it read them yet", "sudo simple-panel setup")
	if strings.Contains(page.text(), "systemctl reload") {
		t.Errorf("the page leads to a reload: %s", page.text())
	}
	ssh = api.SSHStatus{OtherPort: true}
	if text := p.get("/jobs").text(); strings.Contains(text, "simple-panel setup") {
		t.Errorf("nothing was changed: %s", text)
	}
}

// It is on every page for as long as it is so, also if the agent can tell nothing else about SSH.
func TestSitesThatNobodyGetsInto(t *testing.T) {
	p := signedIn(t)
	var ssh api.SSHStatus
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpServerStatus {
			return api.ServerStatus{SSH: ssh}, nil
		}
		return nil, nil
	})
	const says = "Nobody can log in to"
	if text := p.get("/jobs").text(); strings.Contains(text, says) {
		t.Errorf("without a reason: %s", text)
	}
	var sites []ident.Domain
	for i := range 30 {
		sites = append(sites, domain(fmt.Sprintf("s%02d.example", i)))
	}
	for _, broken := range []bool{false, true} {
		ssh = api.SSHStatus{Broken: broken, ShutOut: sites[:1]}
		wantText(t, "one site", p.get("/jobs"), "Nobody can log in to s00.example over SSH", "The tab SSH of s00.example says why, and what to do.")
		ssh.ShutOut = sites[:2]
		wantText(t, "two", p.get("/jobs"), "Nobody can log in to 2 sites over SSH", "It is about s00.example and s01.example.")
		ssh.ShutOut = sites
		if w := aboutShutOut(sites)[0]; len(w.Names) != 30 || w.Names[4] != "s04.example" || w.Names[5] != "s05.example" || w.Names[29] != "s29.example" {
			t.Errorf("a mail would not know all of them: %q", w.Names)
		}
		wantText(t, "many", p.get("/jobs"), "Nobody can log in to 30 sites over SSH", "It is about s00.example, s01.example, s02.example, s03.example, s04.example and 25 others.")
	}
}

// What is not known is said on every page, next to what is known.
func TestNobodyKnowsWhetherSitesCanBeReached(t *testing.T) {
	p := newServerPanel(t)
	const unknown = "The panel cannot tell whether the sites can be reached over SSH. The reason is in the log of the agent."
	for name, c := range map[string]struct {
		ssh  api.SSHStatus
		also []string
	}{
		"alone":                {api.SSHStatus{Port: 22}, nil},
		"with what is known":   {api.SSHStatus{Port: 22, Stale: true}, []string{"it has not read them since"}},
		"not clear either":     {api.SSHStatus{Port: 22, Unclear: true}, []string{"cannot tell whether SSH lets some people in"}},
		"without its settings": {api.SSHStatus{Broken: true}, []string{"SSH state unknown: the SSH server cannot read its configuration"}},
	} {
		p.status.SSH = c.ssh
		for _, path := range []string{"/", "/jobs", "/sites"} {
			if text := p.get(path).text(); strings.Contains(text, unknown) {
				t.Errorf("%s, %s: it is known: %s", name, path, text)
			}
		}
		p.status.SSH.ShutOutUnknown = true
		// The dashboard has the warnings about SSH among its own, and what is not known in one line.
		wantText(t, name+", /", p.get("/"), "whether the sites can be reached over SSH", "The reason is in the log of the agent.")
		for _, path := range []string{"/jobs", "/sites"} {
			page := p.get(path)
			wantText(t, name+", "+path, page, append(c.also, unknown)...)
			if strings.Count(page.text(), unknown) != 1 || strings.Contains(page.text(), "is in order") {
				t.Errorf("%s, %s: %s", name, path, page.text())
			}
		}
		if !c.ssh.Broken { // which the pages begin in another way
			p.wantSameReport(p.get("/"))
		}
		if r := p.serverReport(); !slices.ContainsFunc(r.Unknown, func(m status.Missing) bool { return slices.Equal(m.Keys, []string{"ssh-sites"}) }) || r.ExitCode() == 0 {
			t.Errorf("%s: the command says %+v", name, r.Unknown)
		}
	}
}

// The agent works and says that sshd cannot read its files.
func TestABrokenSSHServerIsNotAnAgentThatIsSilent(t *testing.T) {
	p := signedIn(t)
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpServerStatus {
			return api.ServerStatus{SSH: api.SSHStatus{Broken: true}}, nil
		}
		return nil, nil
	})
	for range 2 {
		page := p.get("/jobs")
		wantText(t, "broken", page, "the SSH server cannot read its configuration", "sshd -t")
		if strings.Contains(page.text(), "the server agent does not answer") {
			t.Error("the agent is blamed")
		}
	}
	// Any other error says nothing about sshd, for example while the agent stops.
	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) {
		return nil, rpc.Failed("the agent is stopping", nil)
	})
	if text := p.get("/jobs").text(); !strings.Contains(text, "the server agent does not answer") || strings.Contains(text, "cannot read its configuration") {
		t.Errorf("another error: %s", text)
	}
}

func TestAgentThatHangsDelaysOnlyOnePage(t *testing.T) {
	p := signedIn(t)
	p.agentTimeout = time.Second // the question has to arrive before that, also on a busy computer
	var asked atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	p.setAgent(func(op string, _ json.RawMessage, _ rpc.Progress) (any, error) {
		if op == api.OpServerStatus {
			asked.Add(1)
			<-release
		}
		return nil, errors.New("died")
	})
	for range 3 {
		if res := p.get("/jobs"); res.StatusCode != http.StatusOK || strings.Contains(res.body, confirmCommand) || !strings.Contains(res.text(), "SSH state unknown") {
			t.Errorf("status %d: %s", res.StatusCode, res.text())
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("asked %d times", n)
	}
	p.sshAskAfter = time.Now()
	p.get("/jobs")
	if n := asked.Load(); n != 2 {
		t.Errorf("asked %d times after the pause", n)
	}
}
