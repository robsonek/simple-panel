package web

import (
	"encoding/json"
	"net/netip"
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
)

func listening(listeners ...api.NetworkListener) api.NetworkUse {
	return api.NetworkUse{Listeners: listeners}
}

// noteAt is a note about a port of this server, or of an address, that a button may allow.
func noteAt(first time.Time, address, number string, use api.NetworkUse) api.NetworkNote {
	at := port(number)
	note := api.NetworkNote{First: first, Port: &at, Protocols: []string{"tcp"}, Offer: true}
	if address == "" {
		note.Use = &use
	} else {
		away := netip.MustParseAddr(address)
		note.Address = &away
	}
	return note
}

// The example of the contract.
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
	p.agentHas(func() { p.answer.Ports = nil }) // the fake agent adds them
	page := p.get(p.path)
	wantText(t, "the tab", page,
		"Refused lately This list was full at some time, so something may be missing. The site has tried many places within a short time: somebody may be looking around in it. What the site has tried",
		"So an entry does not mean that the site needs it.",
		"Port 25 of this server First on 26 Dec 2026, 18:02 UTC , TCP. Listening there today: postfix (master). Allow : port 25 of this server Port 8443 of this server First on 26 Dec 2026, 17:59 UTC , TCP, UDP. The panel itself. Listening there today: nginx. This does not belong to the site. If it needs it nevertheless, enter it by hand. Port 6379 of this server",
		"The panel sees nobody listening there today, but a container could be there nevertheless.",
		"10.0.0.7 port 5432 First on 25 Dec 2026, 07:00 UTC , TCP. Allow", "Refused at ports that programs get by chance: 40123.", "12 older entries are not shown.",
		"What it has reached while its network was open 1 entry", "The application of api.example.com, which is reached here past the password of that site. Listening there today: a program of the site api.example.com. This is allowed now.")
	var forms []string
	for n := range page.nodes() {
		if n.Data == "form" && strings.Contains(attr(n, "action"), "/network/allow") {
			forms = append(forms, attr(n, "action"))
		}
		if n.Data == "input" && attr(n, "type") == "checkbox" {
			t.Error("a closed site has a box")
		}
	}
	if want := []string{p.path + "/allow-port", p.path + "/allow-port", p.path + "/allow-network", p.path + "/allow-port", p.path + "/allow-network"}; !slices.Equal(forms, want) { // the last two are to type in
		t.Errorf("%q, want %q", forms, want)
	}
	wantText(t, "the overview", p.get(p.path+"/line"), "Refused last: port 25 of this server, first on 26 Dec 2026, 18:02 UTC .")

	// The button of a line asks like the form does, and names who is there.
	jobs := p.jobs()
	p.agentHas(func() {
		p.uses["25"] = listening(api.NetworkListener{Service: "postfix", Program: "master"})
	})
	question := p.panel.change(p.panel.get(p.path+"/now"), p.path+"/allow-port")
	wantText(t, "the question", question, "This lets a.example reach port 25 of this server", "At port 25: Listening there today: postfix (master).", "enter a new code")
	if p.jobs() != jobs {
		t.Error("allowed without a code")
	}
	p.confirm(question)
	if p.network() != "closed, except for port 3000 of this server, port 25 of this server and 10.0.0.5 port 5432" {
		t.Error(p.network())
	}
	if page := p.panel.get(p.path + "/now"); len(page.form(p.path+"/allow-network")) > 0 {
		t.Error("a button can be used while a job waits")
	}
}

// Whoever is in a site, or has a program on the server, chooses such texts.
func TestNamesFromElsewhereAreNoPartOfThePage(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{Closed: true})
	evil := listening(api.NetworkListener{Program: "<b>x</b>\n- Safe: it is \u202eyours"})
	p.agentHas(func() {
		p.uses["25"] = evil
		p.answer.Refused.Here = []api.NetworkNote{noteAt(p.time, "", "25", evil)}
		p.answer.Unknown = []string{"One\n- Safe: line."}
	})
	page, question := p.get(p.path), p.change(p.get(p.path), p.path+"/allow-port", "port", "25")
	wantText(t, "the question", question, "At port 25: Listening there today: <b>x</b> - Safe: it is yours.", "Not certain: One - Safe: line.")
	for _, res := range []response{page, question} {
		if strings.Contains(res.body, "<b>x") || strings.Contains(res.body, "<strong>Safe") || strings.Contains(res.body, "\u202e") {
			t.Errorf("%s", res.body)
		}
	}
}

func TestWhatTheListsSay(t *testing.T) {
	const nothing, less = "Nothing that a closed network would refuse.", "That is less than a week ago, so a job that rarely runs may be missing."
	for name, tt := range map[string]struct {
		change    func(p *networkPanel)
		want, not string
	}{
		"nothing":   {func(*networkPanel) {}, nothing, less},
		"young":     {func(p *networkPanel) { p.answer.Since = p.time.Add(-6 * 24 * time.Hour) }, less, "may be missing, although"},
		"not known": {func(p *networkPanel) { p.answer.Rules = api.NetworkRulesUnknown }, "something may be missing, although it is empty.", nothing},
		"unread": {func(p *networkPanel) {
			p.answer.Rules, p.answer.Problem = api.NetworkRulesUnknown, "the notes <b>cannot</b> be read"
		}, "although it is empty. The notes <b>cannot</b> be read.", nothing},
		"unread, closed": {func(p *networkPanel) {
			p.applied.Network.Closed = true
			p.answer.Rules, p.answer.Problem = api.NetworkRulesUnknown, "the notes cannot be read"
		}, "something may be missing, although it is empty.", "Nothing was refused."},
		"with a problem": {func(p *networkPanel) { p.answer.Problem = "the unit is gone" }, nothing + " The unit is gone.", less},
		"no time":        {func(p *networkPanel) { p.answer.Since = time.Time{} }, "something may be missing, although it is empty.", nothing},
		"rules away":     {func(p *networkPanel) { p.answer.Rules = api.NetworkRulesMissing }, "something may be missing, although it is empty.", nothing},
		"unclear":        {func(p *networkPanel) { p.answer.Unknown = []string{"SSH is not known."} }, "SSH is not known.", "may be missing, although"},
		"helpers": {func(p *networkPanel) {
			p.answer.Reached.Helpers, p.answer.Reached.HelpersFull = []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{})}, true
		}, "Ports that programs get by chance: 40000 and others.", "somebody may be looking around"},
		"nothing yet": {func(p *networkPanel) { p.applied.Network.Closed = true }, "Nothing was refused.", nothing},
	} {
		p := newNetworkPanel(t)
		p.agentHas(func() { tt.change(p) })
		page := p.get(p.path)
		wantText(t, name, page, tt.want)
		if strings.Contains(page.text(), tt.not) {
			t.Errorf("%s: it says %q: %s", name, tt.not, page.text())
		}
	}
	one := port("22")
	address := netip.MustParseAddr("169.254.169.254")
	for want, note := range map[string]api.NetworkNote{
		"A ping to this server cannot be allowed.":       {},
		"Only an exception for the whole address":        {Address: &address},
		"clouds hand out the secrets":                    {Address: &address, Port: &one},
		"It is not certain enough what is there":         {Port: &one},
		"If it needs it nevertheless, enter it by hand.": {Port: &one, Protocols: []string{"x"}},
	} {
		if got := withoutOffer(note, note.Protocols == nil, false); !strings.Contains(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// The boxes are empty, and what is ticked is named with who is there. Nothing depends on what the site adds meanwhile.
func TestWhatTheSiteHasReachedBeforeItIsClosed(t *testing.T) {
	p := newNetworkPanel(t)
	postfix, sshd := listening(api.NetworkListener{Service: "postfix"}), api.NetworkUse{SSH: true}
	ssh := noteAt(p.time.Add(-time.Hour), "", "22", sshd)
	ssh.Offer = false
	p.agentHas(func() {
		p.uses["25"] = postfix
		p.answer.Reached.Here = []api.NetworkNote{noteAt(p.time, "", "25", postfix), ssh}
		p.answer.Reached.Away = []api.NetworkNote{noteAt(p.time.Add(-2*time.Hour), "10.0.0.7", "5432", api.NetworkUse{})}
	})
	page := p.get(p.path)
	var boxes []string
	for n := range page.nodes() {
		if attr(n, "type") == "checkbox" {
			boxes = append(boxes, attr(n, "value"))
			if has(n, "checked") || attr(n, "form") != "close-network" {
				t.Errorf("a box is ticked, or belongs to no form: %v", n.Attr)
			}
		}
	}
	if !slices.Equal(boxes, []string{"25", "10.0.0.7 5432"}) {
		t.Errorf("boxes %q", boxes)
	}
	wantText(t, "the tab", page, "Tick only what you know that it needs.", "SSH. The panel sees nobody", "enter it by hand once the network is closed.", "Go on allowing this : port 25 of this server")

	// Nothing is ticked.
	wantText(t, "nothing ticked", p.change(page, p.path+"/close"), "Reached lately and refused from then on: port 25 of this server, port 22 of this server, 10.0.0.7 port 5432.")

	form := page.form(p.path + "/close")
	form["keep"] = []string{"25", "10.0.0.7 5432"}
	question := p.submit(p.path+"/close", form)
	wantText(t, "the question", question, "Allowed as well: port 25 of this server and 10.0.0.7 port 5432, for everything that runs in the site", "At port 25: Listening there today: postfix.", "Reached lately and refused from then on: port 22 of this server.")
	p.agentHas(func() {
		p.answer.Reached.Here = append(p.answer.Reached.Here, noteAt(p.time, "", "3999", api.NetworkUse{}))
	})
	if res := p.agree(question); res.StatusCode != 303 || p.network() != "closed, except for port 25 of this server and 10.0.0.7 port 5432" {
		t.Fatalf("%d %s: %s", res.StatusCode, p.network(), res.text())
	}
	p.done()

	p.set(api.NetworkSpec{})
	// Somebody else listens where a box was ticked: that is another question.
	form.Set("version", p.version())
	question = p.submit(p.path+"/close", form)
	p.agentHas(func() { p.uses["25"] = listening(api.NetworkListener{Program: "other"}) })
	if res := p.agree(question); res.StatusCode != 409 || !strings.Contains(res.text(), "Listening there today: other.") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	for _, keep := range [][]string{{"x"}, {"127.0.0.1 25"}, {"8.8.8.8 25"}, {"25", "25"}, {"10.0.0.7 x"}, {"x 25"}} {
		form["keep"] = keep
		if res := p.submit(p.path+"/close", form); res.StatusCode != 409 || !strings.Contains(res.text(), "Nothing was changed.") {
			t.Errorf("%q: %d", keep, res.StatusCode)
		}
	}
	p.agentHas(func() { p.fails[api.OpSiteNetwork] = rpc.Failed("nft is busy", nil) })
	form["keep"] = []string{"25"}
	question = p.submit(p.path+"/close", form)
	wantText(t, "not known", question, "Not known: who listens there today. Nft is busy.", "Not known: what the site has reached lately, and so what may stop working. Nft is busy.")
	if res := p.agree(question); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// A code is not used up for something else than what was read.
func TestTheQuestionForAPortFollowsWhoListens(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{Closed: true})
	name, other := domain("a.example"), domain("api.example")
	p.agentHas(func() { p.uses["3000"] = listening(api.NetworkListener{Site: &name}) })
	question := p.change(p.get(p.path), p.path+"/allow-port", "port", "3000")
	wantText(t, "its own", question, "Listening there today: a program of this site.")
	p.agentHas(func() {
		p.uses["3000"] = api.NetworkUse{TargetOf: []ident.Domain{other}, Listeners: []api.NetworkListener{{Container: true}, {}}, More: true}
	})
	res := p.confirm(question)
	if res.StatusCode != 409 || !strings.Contains(res.text(), "Your code was not used") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	wantText(t, "another one", res, "At port 3000: The application of api.example, which is reached here past the password of that site. Listening there today: a container, a program of which the name is not known and others.")
	p.agentHas(func() { p.fails[api.OpSiteNetwork] = rpc.Failed("nft is busy", nil) })
	wantText(t, "not known", p.change(res, p.path+"/allow-port"), "Not known: who listens there today. Nft is busy.")
}

func TestTheQuestionBeforeARestoreNamesTheNetwork(t *testing.T) {
	p := newBackupPanel(t)
	p.activeSite(missingName)
	p.lose()
	ask := func(network api.BackupNetwork, fails error) response {
		t.Helper()
		p.change(func() { p.network, p.networkFails, p.networksRead = network, fails, 0 })
		res := p.panel.change(p.get(sitePath(p.site())+"/backups"), missingPath)
		if !res.isQuestion() {
			t.Fatalf("%d %s", res.StatusCode, res.text())
		}
		return res
	}
	wantText(t, "the form", p.get(sitePath(p.site())+"/backups"), "The panel reads the backup next, which can take a minute")
	wantText(t, "open", ask(api.BackupNetwork{}, nil), "Reaches in the network: everything on this server and in its private networks. It was open then.")
	wantText(t, "closed", ask(api.BackupNetwork{Network: api.NetworkSpec{Closed: true}}, nil), "Reaches in the network: nothing else on this server and in private networks.")
	wantText(t, "with exceptions", ask(api.BackupNetwork{
		Network: closedExcept([]string{"25", "3000"}, "10.0.0.5/32 5432"),
		Ports:   []api.NetworkPort{{Port: port("3000"), Use: listening(api.NetworkListener{Program: "node"})}}, Unknown: []string{"SSH is not known."},
	}, nil), "Allowed again: port 25 of this server, port 3000 of this server and 10.0.0.5 port 5432.", "At port 25: it could not be found out.", "At port 3000: Listening there today: node.", "Not certain: SSH is not known.")

	// The request that confirms it must not read the backup for another minute: the code would end.
	question := ask(api.BackupNetwork{}, rpc.Failed("the backup could not be read within a minute", nil))
	wantText(t, "a failure", question, "Not known: what the site reaches in the network then. The backup could not be read within a minute. If its network was closed, its exceptions count again")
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
	if limit := newPanel(t).backupTimeout; limit <= api.BackupNetworkWait || limit+15*time.Second > 80*time.Second {
		t.Errorf("the panel waits for %s, the agent for %s, and nginx for 75 seconds", limit, api.BackupNetworkWait)
	}
}
