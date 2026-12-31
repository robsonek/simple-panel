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

// Passwords are a recommendation that somebody can hide, and nothing that a page, the command or a mail warns of. Root may go on
// logging in with a key.
func TestPasswordsOverSSHAreARecommendation(t *testing.T) {
	const title, command = "SSH accepts passwords", "sudo simple-panel ssh confirm"
	p := newServerPanel(t)
	wantNoWarning := func(when string, recommended int) {
		t.Helper()
		for _, path := range []string{"/", "/sites", "/jobs", "/account", "/no-such-page"} {
			page := p.get(path)
			said := strings.Contains(page.text(), title) && path != "/" // where the only recommendation has its title in the line that counts them
			if said || strings.Contains(page.body, command) || strings.Contains(page.text(), "SSH state unknown") || path == "/" && len(shownOn(page)) > 0 {
				t.Errorf("%s, %s warns: %s", when, path, page.text())
			}
		}
		r := p.serverReport()
		if r.ExitCode() != 0 || len(r.Problems) > 0 || len(r.Unknown) > 0 || len(r.Server.Recommendations) != recommended {
			t.Errorf("%s: %+v, %+v, %+v", when, r.Problems, r.Unknown, r.Server.Recommendations)
		} else if recommended == 1 && (r.Server.Recommendations[0].Key != sshAdvice || r.Server.Recommendations[0].Command != command) {
			t.Errorf("%s: %+v", when, r.Server.Recommendations)
		}
	}
	p.wantAdvice("only keys", nil, nil)
	wantNoWarning("only keys", 0)

	p.status.SSH.Passwords = true
	page := p.wantAdvice("passwords", []string{sshAdvice}, nil)
	wantText(t, "passwords", page, title, command)
	wantNoWarning("passwords", 1)
	wantText(t, "the dashboard", p.get("/"), "1 recommendation", "Nothing needs you right now")

	p.submit("/server/advice/hide", page.form("/server/advice/hide"))
	p.wantAudit("admin | advice.hide | passwords over SSH | " + clientIP + " | ok")
	p.wantAdvice("hidden", nil, []string{sshAdvice})
	wantNoWarning("hidden", 0)

	// As long as nobody knows, it stays hidden, and the pages say that they do not know.
	p.status.SSH = api.SSHStatus{Broken: true}
	wantText(t, "broken", p.wantAdvice("broken", nil, nil), "SSH state unknown")
	p.status.SSH = api.SSHStatus{Port: 22, Passwords: true}
	p.wantAdvice("known again", nil, []string{sshAdvice})

	// Once it is right, it is there again if SSH accepts passwords another time.
	p.status.SSH.Passwords = false
	p.wantAdvice("confirmed", nil, nil)
	p.status.SSH.Passwords = true
	p.wantAdvice("passwords again", []string{sshAdvice}, nil)

	p.cookie = nil
	if text := p.get("/login").text(); strings.Contains(text, "SSH") {
		t.Errorf("the login page tells how SSH is configured: %s", text)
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
	wantText(t, "stale", p.get("/jobs"), "it has not read them since", "Do not have it read them yet", "they may let in more people", "sudo simple-panel setup")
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
		if res := p.get("/jobs"); res.StatusCode != http.StatusOK || !strings.Contains(res.text(), "SSH state unknown") {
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
