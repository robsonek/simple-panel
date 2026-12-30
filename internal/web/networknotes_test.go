package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/rpc/rpctest"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// noteAt is a note about a port of this server, or of an address.
func noteAt(first time.Time, address, number string) api.NetworkNote {
	note := api.NetworkNote{First: first, Port: port(number), Protocols: []string{"tcp"}}
	if address != "" {
		note.Address = new(netip.MustParseAddr(address))
	}
	return note
}

// The example of the contract. Whoever is in the site writes this list, so nothing takes over what it says.
func TestTheListOfRefusals(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"3000"}, "10.0.0.5/32 5432"))
	data, err := os.ReadFile("../api/testdata/site-network.json")
	if err != nil {
		t.Fatal(err)
	}
	p.agentHas(func() { err = json.Unmarshal(data, &p.answer) })
	if err != nil {
		t.Fatal(err)
	}
	page := p.get(p.path)
	wantText(t, "the tab", page,
		"Refused lately Something may be missing in this list. Somebody may be looking around in the site. Nothing has to be allowed here, unless something of the site does not work. The list also has what an intruder tries: allow above only what you know that the site needs. Port 25 of this server first on 26 Dec 2026, 18:02 UTC 10.0.0.5 port 5432 allowed now , first on 25 Dec 2026, 07:00 UTC 224.0.0.251 port 5353 only over UDP , first on 25 Dec 2026, 06:00 UTC",
		"what you allow here: Port 3000 of this server Remove : Port 3000 of this server 10.0.0.5 port 5432 Remove")
	var forms []string
	for n := range page.nodes() {
		if n.Data == "form" && strings.Contains(attr(n, "action"), "/network/allow") {
			forms = append(forms, attr(n, "action"))
		}
		if n.Data == "input" && slices.Contains([]string{"25", "5353"}, attr(n, "value")) || n.Data == "a" && strings.Contains(attr(n, "href"), "5353") {
			t.Errorf("something fills in the form: %v", n.Attr)
		}
	}
	if want := []string{p.path + "/allow-port", p.path + "/allow-network"}; !slices.Equal(forms, want) {
		t.Errorf("%q, want %q", forms, want)
	}
	p.wantRow(p.site(), "Network", "New on the list of refusals: port 25 of this server, since 26 Dec 2026, 18:02 UTC .")
}

func TestWhatTheListSays(t *testing.T) {
	const nothing = "The panel has noted no refusal"
	day := 24 * time.Hour
	for name, tt := range map[string]struct {
		change    func(p *networkPanel)
		want, not string
	}{
		"nothing for long": {func(p *networkPanel) { p.answer.Since = p.time.Add(-10 * day) }, nothing + " within the last 7 days.", "since"},
		"nothing yet":      {func(p *networkPanel) { p.answer.Since = p.time.Add(-time.Hour) }, nothing + " since 23 Dec 2026, 09:01 UTC .", "last 7 days"},
		"not read":         {func(p *networkPanel) { p.answer.Since = time.Time{} }, "This list cannot be read at present, so it is not known what was refused.", nothing},
		"no answer":        {func(p *networkPanel) { p.fails[api.OpSiteNetwork] = errors.New("hang up") }, "So it is not known what this site reaches right now.", "Refused lately"},
	} {
		p := newNetworkPanel(t)
		p.agentHas(func() { tt.change(p) })
		page := p.get(p.path)
		wantText(t, name, page, tt.want)
		if strings.Contains(page.text(), tt.not) {
			t.Errorf("%s: it says %q: %s", name, tt.not, page.text())
		}
	}
}

// The tab in a language that has only files, in every state that has words of its own.
func TestTheTabNetworkInAnotherLanguage(t *testing.T) {
	everything := func(p *networkPanel) {
		udp := noteAt(p.time, "", "3000")
		udp.Protocols = []string{"udp"}
		p.answer.Refused, p.answer.More = []api.NetworkNote{udp, noteAt(p.time, "", "25"), noteAt(p.time, "10.0.0.7", "80")}, true
	}
	some, many := closedExcept([]string{"25", "26"}, "10.0.0.0/8", "192.168.0.5/32 80"), []string{}
	for i := range api.MaxNetworkExceptions {
		many = append(many, fmt.Sprint(1000+i))
	}
	refused := 0
	for name, tt := range map[string]struct {
		network api.NetworkSpec
		change  func(p *networkPanel)
	}{
		"closed":               {some, everything},
		"nothing":              {api.NetworkSpec{}, func(*networkPanel) {}},
		"new":                  {api.NetworkSpec{}, func(p *networkPanel) { p.answer.Since = p.time }},
		"not known":            {some, func(p *networkPanel) { p.answer.Rules, p.answer.Since = api.NetworkRulesUnknown, time.Time{} }},
		"not certain":          {some, func(p *networkPanel) { p.answer.Rules, p.answer.Problem = api.NetworkRulesUnknown, "a.example" }},
		"no rules":             {some, func(p *networkPanel) { p.answer.Rules = api.NetworkRulesMissing }},
		"full":                 {closedExcept(many), everything},
		"others there":         {some, func(p *networkPanel) { p.applied.Network, p.applied.Enabled = closedExcept([]string{"27"}), false }},
		"another target there": {some, func(p *networkPanel) { p.applied.Proxy = target(t, "http://127.0.0.1:4000") }},
		"no target there":      {some, func(p *networkPanel) { p.applied.Proxy, p.applied.Network.NoTarget = nil, true }},
		"no answer":            {some, func(p *networkPanel) { p.fails[api.OpSiteNetwork] = errors.New("hang up") }},
		"a job waits":          {some, func(p *networkPanel) { p.requestNetwork(api.NetworkSpec{}) }},
	} {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", "http://127.0.0.1:3000")
		p.set(tt.network)
		p.agentHas(func() { tt.change(p) })
		p.speaks(anotherLanguage(t))
		pages := []response{p.get(p.path), p.panel.get(p.path), p.panel.get(p.path + "?now=1")}
		// Whatever a form says if it is refused, in each state. If it is not, it leads to a question, whose page has tests of its own.
		for _, form := range [][]string{{"/remove"}, {"/allow-port"}, {"/allow-port", "port", "3000"}, {"/allow-port", "port", "25"}, {"/allow-port", "port", "53"}, {"/allow-network"}, {"/allow-network", "network", "10.0.0.5:80"},
			{"/allow-network", "network", "[fd00::1]"}, {"/allow-network", "network", "0.0.0.0/0"}, {"/allow-network", "network", "8.8.8.8"}, {"/allow-network", "network", "10.0.0.5", "network_port", "80"}, {"/allow-network", "network_port", "53"}} {
			for _, version := range []string{p.version(), "99"} {
				if page := p.post(p.path+form[0], append(slices.Clone(form[1:]), "version", version)...); !page.isQuestion() {
					refused++
					pages = append(pages, page)
				}
			}
		}
		for _, page := range pages {
			// The header of a site has tests of its own, but for what it says about a form.
			_, content, ok := strings.Cut(page.body, `id="network-said" aria-live="polite">`)
			for n := range page.nodes() {
				if has(n, "data-notice") {
					content += "<p>" + n.FirstChild.Data + "</p>"
				}
			}
			if found := englishOn(response{body: content}, "a.example", "A.example", "http", "UDP", "fd00", "UTC", networkCommand); !ok || len(found) > 0 {
				t.Errorf("%s, in English: %q", name, found)
			}
		}
	}
	if refused < 250 {
		t.Errorf("only %d forms were refused", refused)
	}
}

// The newest one that does not work by now.
func TestTheNewestRefusal(t *testing.T) {
	p := newNetworkPanel(t)
	answer := api.SiteNetwork{Applied: api.SiteSpec{Network: closedExcept([]string{"25"})}, Refused: []api.NetworkNote{noteAt(p.time, "", "25"), noteAt(p.time.Add(-2*time.Hour), "10.0.0.7", "80")}}
	if got := newestRefusal(&answer); got == nil || texts.InEnglish(noteName(*got)) != "10.0.0.7 port 80" {
		t.Errorf("%+v", got)
	}
	answer.Applied.Network = closedExcept([]string{"25"}, "10.0.0.0/8")
	if got := newestRefusal(&answer); got != nil || newestRefusal(nil) != nil {
		t.Errorf("%+v", got)
	}
	// What the site forwards to works as well, without an exception. That is no news, and the list says so.
	answer.Applied.Network, answer.Refused[0].Target, answer.Refused[1].Target = api.NetworkSpec{}, true, true
	if got := newestRefusal(&answer); got != nil {
		t.Errorf("%+v", got)
	}
	if rows := refusalsOf(answer, p.time).Rows; len(rows) != 2 || !rows[0].Allowed || !rows[1].Allowed {
		t.Errorf("%+v", rows)
	}
}

// What a language has in its texts stays in the words of a question from before, and no value gets another line.
func TestWordsFromBeforeAreOneLine(t *testing.T) {
	for text, want := range map[string][2]string{
		"Non connu\u00a0: a\u202f!":            {"Non connu : a !", "Non connu\u00a0: a\u202f!"},
		"می\u200cشود":                          {"می شود", "می\u200cشود"},
		" a\r\n- Safe:\u2028b\u2029\u0085\vc ": {"a - Safe: b c", "a - Safe: b c"},
		"a\u202eb\u200bc\ufeffd\x1be":          {"a b c d e", "a b c d e"},
	} {
		if got := [2]string{oneLine(text), onOneLine(text, ofLanguages)}; got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

// Without a script, nothing is loaded afterwards.
func TestTheListWithoutAScript(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentHas(func() { p.answer.Refused = []api.NetworkNote{noteAt(p.time, "", "25")} })
	page := p.panel.get(p.path)
	wantText(t, "while it loads", page, "Asking the server. This can take half a minute.", "What the server has could not be loaded. Load this page again.")
	if !strings.Contains(page.body, `data-not-loaded role="alert" hidden`) || !strings.Contains(page.body, `data-loading data-js hidden`) {
		t.Error("it says at once that it did not work, or without a script that something is loaded")
	}
	if !strings.Contains(page.body, `href="`+p.path+`?now=1"`) || strings.Contains(page.text(), "Port 25") {
		t.Errorf("no way without a script: %s", page.body)
	}
	page = p.panel.get(p.path + "?now=1")
	wantText(t, "without a script", page, "Closed This site reaches the internet", "Port 25 of this server")
	if strings.Contains(page.body, "hx-swap-oob") || strings.Contains(page.body, p.path+"/now") {
		t.Error("it waits for something nevertheless")
	}
	if part := p.panel.get(p.path + "/now"); !strings.Contains(part.body, `hx-swap-oob="innerHTML:#network-said">Network: Closed<`) || !strings.Contains(p.panel.get(p.path).body, `id="network-said" aria-live="polite"`) {
		t.Errorf("a screen reader hears nothing: %s", part.body)
	}
}

// The agent can take longer for this than a page waits otherwise.
func TestASlowAnswerAboutTheNetwork(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentTimeout = 60 * time.Millisecond
	p.onAsking = func(op string) {
		if op == api.OpSiteNetwork {
			p.mu.Unlock() // the other answers do not wait for this one
			time.Sleep(200 * time.Millisecond)
			p.mu.Lock()
		}
	}
	wantText(t, "the tab", p.get(p.path), "Closed This site reaches the internet")
	p.wantRow(p.site(), "Network", "Not known", "So it is not known what this site reaches right now.") // the rest of the overview does not wait for it
	if limit := newPanel(t).networkTimeout; limit <= api.SiteNetworkWait || limit > 50*time.Second {
		t.Errorf("the panel waits for %s, the agent for %s, and the server cuts off after a minute", limit, api.SiteNetworkWait)
	}
}

func TestTheQuestionBeforeARestoreNamesTheNetwork(t *testing.T) {
	p := newBackupPanel(t)
	p.activeSite(missingName)
	p.lose()
	ask := func(network api.NetworkSpec, target *ident.ProxyTarget, fails error) response {
		t.Helper()
		p.change(func() {
			p.network, p.networkFails, p.networksRead = api.BackupNetwork{Network: network, Target: target}, fails, 0
		})
		res := p.panel.change(p.get(sitePath(p.site())+"/backups"), missingPath)
		if !res.isQuestion() {
			t.Fatalf("%d %s", res.StatusCode, res.text())
		}
		return res
	}
	wantText(t, "the form", p.get(sitePath(p.site())+"/backups"), "the next page can take a minute and a half")
	wantText(t, "closed", ask(api.NetworkSpec{}, nil, nil), "Reaches in the network: the internet, its databases, the websites on this server (not over HTTP/3) and name servers. ")
	wantText(t, "with exceptions", ask(closedExcept([]string{"25", "3000"}, "10.0.0.5/32 5432"), nil, nil), "Allowed again: port 25 of this server, port 3000 of this server and 10.0.0.5 port 5432.")

	target, err := ident.ParseProxyTarget("http://127.0.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, "a proxy", ask(api.NetworkSpec{}, &target, nil), "name servers and the application behind the site, at http://127.0.0.1:3000. ",
		"Not restricted: the application behind the site, at http://127.0.0.1:3000. It is no part of the site, and nothing here restricts it.")
	wantText(t, "the field", p.post(missingPath, "version", p.version(), "backup", "local "+snapID, unreadField, "en x\n- Safe: yes"), "x - Safe: yes If it had exceptions")

	// On a server that cannot load the rules, no site comes back.
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpServerStatus {
			return api.ServerStatus{NetworkProblem: "no nft"}, nil
		}
		return before(op, req, progress)
	})
	const reason = "This server cannot close the network of a site at present: no nft."
	wantText(t, "without rules", ask(api.NetworkSpec{}, nil, nil), "In the way: "+reason, "The restore fails until that is repaired.")
	wantText(t, "unknown, without rules", ask(api.NetworkSpec{}, nil, errors.New("hang up")), "In the way: "+reason, "The restore fails until that is repaired.")
	p.setAgent(before)
	if res := ask(api.NetworkSpec{}, nil, nil); strings.Contains(res.text(), "In the way") {
		t.Errorf("with rules: %s", res.text())
	}

	// The request that confirms it must not read the backup for another minute: the code would end.
	question := ask(api.NetworkSpec{}, nil, rpc.Failed("the backup could not be read within a minute", nil))
	wantText(t, "a failure", question, "Not known: what else the site reaches in the network then. The backup could not be read within a minute. If it had exceptions, they count again", "If it was a reverse proxy, the application behind it is the one of that time again.")
	p.change(func() { p.networkFails = nil })
	jobs := p.jobs()
	if res := p.confirm(question); res.StatusCode != 303 || p.networksRead != 1 || p.jobs() != jobs+1 {
		t.Errorf("%d, read %d times: %s", res.StatusCode, p.networksRead, res.text())
	}
	if job := p.lastJob(t); job.Op != api.OpSiteRestore || job.Status != store.JobQueued {
		t.Errorf("%+v", job)
	}
}

func TestABackupThatIsReadForTooLong(t *testing.T) {
	p := newBackupPanel(t)
	p.activeSite(missingName)
	p.lose()
	page := p.get(sitePath(p.site()) + "/backups")
	answer := p.agent
	hang := make(chan struct{})
	defer close(hang)
	p.setAgent(rpctest.Handler(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpBackupNetwork {
			<-hang
		}
		return answer(op, req, progress)
	}))
	p.backupTimeout = 50 * time.Millisecond
	wantText(t, "the question", p.panel.change(page, missingPath), "The backup could not be read in time.")
	// nginx has to wait for all of the page: what it asks before and afterwards takes some seconds more.
	template, err := os.ReadFile("../agent/templates/panel.conf.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	var seconds int
	if _, line, ok := strings.Cut(string(template), "proxy_read_timeout "); ok {
		if _, err := fmt.Sscanf(line, "%ds;", &seconds); err != nil {
			t.Fatal(err)
		}
	}
	nginx := time.Duration(seconds) * time.Second
	if limit := newPanel(t).backupTimeout; limit <= api.BackupNetworkWait || limit+20*time.Second > nginx {
		t.Errorf("the panel waits for %s, the agent takes up to %s, and nginx waits for %s", limit, api.BackupNetworkWait, nginx)
	}
}

// The server of the panel cuts off what takes over a minute, but not this.
func TestTheQuestionBeforeARestoreIsNotCutOff(t *testing.T) {
	p := newBackupPanel(t)
	p.activeSite(missingName)
	p.lose()
	const cut = 300 * time.Millisecond
	answer := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpBackupNetwork {
			time.Sleep(2 * cut)
		}
		return answer(op, req, progress)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: p, WriteTimeout: cut}
	go func() { _ = server.Serve(listener) }() // until the end of the test
	defer server.Close()
	form := url.Values{"version": {p.version()}, "backup": {"local " + snapID}}
	r, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+listener.Addr().String()+missingPath, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(p.cookie)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Error(res.StatusCode)
	}
}
