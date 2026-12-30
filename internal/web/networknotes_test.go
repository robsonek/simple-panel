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

func listening(listeners ...api.NetworkListener) api.NetworkUse {
	return api.NetworkUse{Listeners: listeners}
}

// ofMail reports whether a port can be that of the mail server of Debian, which is all that a button may allow.
func ofMail(port string) bool { return port == "25" || port == "465" || port == "587" }

// noteAt is a note about a port of this server, or of an address.
func noteAt(first time.Time, address, number string, use api.NetworkUse) api.NetworkNote {
	at := port(number)
	note := api.NetworkNote{First: first, Port: &at, Protocols: []string{"tcp"}, Offer: address == "" && ofMail(number)}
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
	p.agentHas(func() { p.answer.Ports, p.answer.Networks = nil, nil }) // the fake agent adds them
	page := p.get(p.path)
	wantText(t, "the tab", page,
		"Refused lately This list was full at some time, so something may be missing. 12 entries between the newest and the oldest are not shown. Somebody may be looking around in the site. Nothing has to be allowed here, unless something of the site does not work. The list also has what an intruder tries: allow above only what you know that the site needs. Port 25 of this server",
		"Port 25 of this server Mail server (postfix) , first on 26 Dec 2026, 18:02 UTC Allow : Port 25 of this server 10.0.0.9 port 3000 The application of api.example.com, as far as the panel can tell, past the password of that site , Not known who is there , first on 26 Dec 2026, 18:00 UTC Port 8443 of this server nginx , first on 26 Dec 2026, 17:59 UTC Port 6379 of this server redis-server , first on 26 Dec 2026, 17:59 UTC",
		"Port 40123 of this server A program of the site shop.example.com , first on 26 Dec 2026, 17:58 UTC Cannot be allowed: the system gives this port to any program. If the site needs the program behind it, let that program use a port below 32768.",
		"10.0.0.7 port 5432 Not known who is there , first on 25 Dec 2026, 07:00 UTC",
		"224.0.0.251 port 5353 only over UDP , first on 25 Dec 2026, 06:00 UTC 224.0.0.251 is an address of many receivers at once (multicast). No exception opens it.",
		"Used while the network was open: 1 entry", "The application of api.example.com, as far as the panel can tell, past the password of that site , A program of the site api.example.com , allowed now , first on",
		"what you allow here: Port 3000 of this server Nobody seen there today Remove", "10.0.0.5 port 5432 Not known who is there Remove")
	if strings.Contains(page.text(), "What is in the internet") {
		t.Error("something that was refused is said to be reached")
	}
	var forms []string
	for n := range page.nodes() {
		if n.Data == "form" && strings.Contains(attr(n, "action"), "/network/allow") {
			forms = append(forms, attr(n, "action"))
		}
		if n.Data == "input" && attr(n, "type") == "checkbox" {
			t.Error("a closed site has a box")
		}
	}
	// The last is the button for the mail server, and the others are to type in.
	if want := []string{p.path + "/allow-port", p.path + "/allow-network", p.path + "/allow-port"}; !slices.Equal(forms, want) {
		t.Errorf("%q, want %q", forms, want)
	}
	p.wantRow(p.site(), "Network", "New on the list of refusals: port 25 of this server, since 26 Dec 2026, 18:02 UTC .")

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
	for n := range p.panel.get(p.path + "/now").nodes() {
		if n.Data == "button" && !isDisabled(n) {
			t.Error("a button can be used while a job waits")
		}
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
	const nothing, some = "The panel has noted nothing else that the site has used", "cannot be read at present, so it is not known here what stops."
	const full = "This list was full at some time, so something may be missing. Somebody may be looking around in the site."
	const keeps = "The site keeps the internet, its databases and the websites on this server. "
	day := 24 * time.Hour
	closed := api.NetworkSpec{Closed: true}
	for name, tt := range map[string]struct {
		change    func(p *networkPanel)
		want, not string
	}{
		"nothing for long": {func(p *networkPanel) { p.answer.Since = p.time.Add(-60 * day) }, keeps + nothing + " within the last 30 days.", "since"},
		"nothing yet":      {func(p *networkPanel) { p.answer.Since = p.time.Add(-10 * day) }, nothing + " since 13 Dec 2026, 10:01 UTC .", "within the last"},
		"no refusal":       {func(p *networkPanel) { p.applied.Network.Closed = true; p.answer.Since = p.time.Add(-10 * day) }, "The panel has noted no refusal within the last 7 days.", "has to be allowed"},
		"no refusal yet":   {func(p *networkPanel) { p.applied.Network.Closed = true; p.answer.Since = p.time.Add(-time.Hour) }, "The panel has noted no refusal since 23 Dec 2026, 09:01 UTC .", "last 7 days"},
		"not known":        {func(p *networkPanel) { p.answer.Rules = api.NetworkRulesUnknown }, some, nothing},
		"no answer":        {func(p *networkPanel) { p.fails[api.OpSiteNetwork] = errors.New("hang up") }, some, nothing},
		"unread": {func(p *networkPanel) {
			p.answer.Rules, p.answer.Problem = api.NetworkRulesUnknown, "the notes <b>cannot</b> be read"
		}, "The notes <b>cannot</b> be read. " + keeps + "What else the site has used lately " + some, nothing},
		"unread, closed":   {func(p *networkPanel) { p.applied.Network.Closed = true; p.answer.Rules = api.NetworkRulesUnknown }, "This list cannot be read at present, so it is not known what was refused.", "noted no refusal"},
		"with a problem":   {func(p *networkPanel) { p.answer.Problem = "the unit is gone" }, "The unit is gone. " + keeps + nothing, some},
		"no time":          {func(p *networkPanel) { p.answer.Since = time.Time{} }, some, nothing},
		"rules away":       {func(p *networkPanel) { p.answer.Rules = api.NetworkRulesMissing }, some, nothing},
		"unclear":          {func(p *networkPanel) { p.answer.Unknown = []string{"SSH is not known."} }, "Open SSH is not known.", some},
		"a scan elsewhere": {func(p *networkPanel) { p.answer.Reached.AwayFull = true }, full, some},
		"left out":         {func(p *networkPanel) { p.answer.Reached.More = 3 }, "3 entries between the newest and the oldest are not shown. Somebody may be looking around in the site.", "This list was full"},
		"helpers": {func(p *networkPanel) {
			p.answer.Reached.Helpers, p.answer.Reached.HelpersFull = []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{}), noteAt(p.time, "", "40001", listening(api.NetworkListener{Site: &p.applied.Domain}))}, true
		}, "Also used at ports that programs get by chance: 40000 and 40001. There can be more of them. A site with a closed network reaches its own helpers there, and nobody else.", nothing},
		"only helpers of somebody else": {func(p *networkPanel) {
			p.answer.Reached.Helpers = []api.NetworkNote{noteAt(p.time, "", "40000", listening(api.NetworkListener{Container: true})), noteAt(p.time, "", "40001", api.NetworkUse{OtherSite: true})}
		}, "Port 40000 of this server A container Cannot be allowed: the system gives this port to any program.", "get by chance"},
		"refused helpers": {func(p *networkPanel) {
			p.applied.Network.Closed = true
			p.answer.Refused.Helpers = []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{})}
		}, "Refused lately Also refused at ports that programs get by chance: 40000. A site with a closed network reaches its own helpers there, and nobody else.", "noted no refusal"},
		"helpers of a list that cannot be read": {func(p *networkPanel) {
			p.answer.Rules, p.answer.Since = api.NetworkRulesUnknown, time.Time{}
			p.answer.Reached.Helpers = []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{})}
		}, "This list cannot all be read at present, so something may be missing. " + keeps, nothing},
		"entries that cannot all be read": {func(p *networkPanel) {
			p.answer.Since, p.answer.Reached.Here = time.Time{}, []api.NetworkNote{noteAt(p.time, "", "25", api.NetworkUse{})}
		}, "This list cannot all be read at present, so something may be missing. " + keeps + "Lately the site has also used this, which stops: Tick only what you know that the site needs: the list also has what an intruder tries. Port 25", nothing},
		"full, and empty since":       {func(p *networkPanel) { p.answer.Reached.HereFull = true }, "The list of what else the site has used is empty now.", nothing},
		"no helpers left, and others": {func(p *networkPanel) { p.answer.Reached.HelpersFull = true }, "The site can also have used ports that programs get by chance, of which the panel notes only a few.", some},
		"helpers that work": {func(p *networkPanel) {
			note := noteAt(p.time, "", "40000", api.NetworkUse{})
			note.Allowed = true
			p.answer.Reached.Helpers = []api.NetworkNote{note}
		}, nothing, "40000"},
		"for long": {func(p *networkPanel) {
			p.answer.Since = p.time.Add(-60 * day)
			p.answer.Reached.Here = []api.NetworkNote{noteAt(p.time, "", "25", api.NetworkUse{}), noteAt(p.time, "", "3000", api.NetworkUse{})}
		}, "Lately the site has also used this, which stops: Tick only what you know that the site needs: the list also has what an intruder tries. The rest you can allow later. Port", "since"},
		"nothing to allow later": {func(p *networkPanel) {
			p.answer.Reached.Helpers = []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{OtherSite: true})}
		}, "which stops: The list also has what an intruder tries. Port 40000 of this server", "you can allow"},
		"nothing to allow above": {func(p *networkPanel) {
			p.wants(closed)
			p.answer.Refused.Helpers = []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{OtherSite: true})}
		}, "does not work. The list also has what an intruder tries. Port 40000 of this server", "allow above"},
		"over UDP": {func(p *networkPanel) {
			note := noteAt(p.time, "", "443", listening(api.NetworkListener{Service: "nginx"}))
			note.Protocols = []string{"udp"}
			p.answer.Reached.Here = []api.NetworkNote{note}
		}, "Port 443 of this server nginx , only over UDP", "The rest you can allow later."},
		// The panel closes it as well, so no form does, and the list is folded.
		"closed": {func(p *networkPanel) {
			p.wants(closed)
			p.answer.Reached.HereFull, p.answer.Reached.Here = true, []api.NetworkNote{noteAt(p.time, "", "25", api.NetworkUse{})}
		}, "The panel has noted no refusal within the last 7 days. " + full + " Used while the network was open: 1 entry The list also has what an intruder tries: allow above only what you know that the site needs. Port 25", "The site keeps"},
		"closed, many helpers": {func(p *networkPanel) {
			p.wants(closed)
			for i := range 25 {
				p.answer.Reached.Helpers = append(p.answer.Reached.Helpers, noteAt(p.time, "", fmt.Sprint(40000+i), api.NetworkUse{}))
			}
		}, "Used while the network was open: 25 entries", "20 entries"},
		"closed, full, and empty since": {func(p *networkPanel) { p.wants(closed); p.answer.Reached.HereFull = true }, full + " The list of what the site has used while its network was open is empty now.", "0 entries"},
		"closed, nothing":               {func(p *networkPanel) { p.wants(closed) }, "The panel has noted no refusal", "while"},
		// The panel closes it, and the server has it open still.
		"to be closed": {func(p *networkPanel) {
			p.wants(closed)
			p.applied.Network.Closed = false
			p.answer.Reached.Here = []api.NetworkNote{noteAt(p.time, "", "3000", api.NetworkUse{})}
		}, "Used lately A closed network refuses this, unless a line says otherwise: The list also has what an intruder tries: allow above only what you know that the site needs. Port 3000 of this server Nobody seen there today , first on", "Refused lately"},
		"to be closed, and allowed": {func(p *networkPanel) {
			p.wants(closed)
			p.applied.Network.Closed = false
			note := noteAt(p.time, "", "3000", api.NetworkUse{})
			note.Allowed = true
			p.answer.Reached.Here = []api.NetworkNote{note}
		}, "Port 3000 of this server Nobody seen there today , a closed network allows this too , first on", "allowed now"},
		"to be closed, nothing": {func(p *networkPanel) { p.wants(closed); p.applied.Network.Closed = false }, "Used lately The panel has noted nothing that a closed network would refuse since", "Refused lately"},
		"to be closed, unread": {func(p *networkPanel) {
			p.wants(closed)
			p.applied.Network.Closed, p.answer.Rules = false, api.NetworkRulesUnknown
		}, "Used lately This list cannot be read at present, so it is not known what a closed network would refuse.", "has noted nothing"},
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
		"A ping to this server cannot be allowed.": {},
		"Only an exception for the whole address":  {Address: &address},
		"It hands out secrets.":                    {Address: &address, Port: &one, Never: "It hands\nout secrets"},
		"":                                         {Port: &one, Use: &api.NetworkUse{SSH: true}},
	} {
		if row := noteRowOf(note, api.SiteSpec{Domain: domain("a.example")}); (row.Never == nil) != (want == "") || want != "" && !strings.Contains(texts.InEnglish(row.Never), want) {
			t.Errorf("%q, want %q", row.Never, want)
		}
	}
	// What the agent would never offer has no button either way.
	if row := noteRowOf(api.NetworkNote{Address: &address, Port: &one, Offer: true}, api.SiteSpec{}); row.Offer {
		t.Error("a button for another address")
	}
}

// A port can lead to something else than what listens there. That is said once about all of them.
func TestPortsThatMayLeadElsewhere(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(closedExcept([]string{"8081"}))
	node := listening(api.NetworkListener{Program: "node"})
	node.Bridge = true
	nobody := api.NetworkUse{Bridge: true}
	p.agentHas(func() {
		p.uses["8080"], p.uses["8081"] = nobody, node
		p.answer.Refused.Here = []api.NetworkNote{noteAt(p.time, "", "8080", nobody), noteAt(p.time, "", "3000", node)}
	})
	page := p.get(p.path)
	const said = "This server has containers, or rules that forward connections, so something else can be behind each of these ports, also a part of another site."
	wantText(t, "the tab", page, "Port 8081 of this server Program node Remove : Port 8081 of this server "+said, "Port 8080 of this server Nobody seen there today , first on", "Port 3000 of this server Program node , first on", "first on 23 Dec 2026, 10:01 UTC "+said)
	if n := strings.Count(page.text(), said); n != 2 {
		t.Errorf("it is said %d times: %s", n, page.text())
	}
	if text := page.text(); strings.Contains(text, "Allow : ") {
		t.Errorf("there is a button: %s", text)
	}
	for n := range page.nodes() { // whoever is in the site writes the list, so nothing takes over what it says
		if n.Data == "a" && strings.Contains(attr(n, "href"), "8080") || n.Data == "input" && attr(n, "value") == "8080" {
			t.Errorf("something fills in the form: %v", n.Attr)
		}
	}
	question := p.change(page, p.path+"/allow-port", "port", "8080")
	wantText(t, "the question", question, "At port 8080: The panel sees nobody listening there today. Not certain: this server has containers, or rules that forward connections. So behind a port there can be something else than what listens there, also a part of another site.")
	if res := p.confirm(question); res.StatusCode != 303 || p.network() != "closed, except for port 8080 of this server and port 8081 of this server" && p.network() != "closed, except for port 8081 of this server and port 8080 of this server" {
		t.Errorf("%d %s: %s", res.StatusCode, p.network(), res.text())
	}
	p.done()
	// An open site: first it is closed.
	p.set(api.NetworkSpec{})
	p.agentHas(func() { p.answer.Reached = p.answer.Refused })
	page = p.get(p.path)
	wantText(t, "an open site", page, "The list also has what an intruder tries. What the site needs, you can allow later. Port", said)
	if all, _ := boxesOn(t, page); all != nil || strings.Contains(page.text(), "Tick only") {
		t.Errorf("boxes %q: %s", all, page.text())
	}
}

// What nobody could look at is not said to be empty.
func TestWhoIsThereToday(t *testing.T) {
	site, other := domain("a.example"), domain("b.example")
	for _, tt := range []struct {
		use         api.NetworkUse
		port, place string
	}{
		{api.NetworkUse{}, "The panel sees nobody listening there today.", "The panel does not know who is at this address."},
		{api.NetworkUse{ListenersUnknown: true}, "It is not known who listens there today.", ""},
		{api.NetworkUse{ListenersUnknown: true, SSH: true}, "SSH. It is not known who listens there today.", ""},
		{api.NetworkUse{ListenersUnknown: true, Listeners: []api.NetworkListener{{Service: "postfix"}}}, "Listening there today: postfix and perhaps others.", ""},
		{api.NetworkUse{More: true, Listeners: []api.NetworkListener{{Site: &site}, {Program: "node"}, {}}}, "Listening there today: a program of this site, node, a program of which the name is not known and perhaps others.", ""},
		{api.NetworkUse{OtherSite: true}, "A program of another site. The panel sees nobody", "Something of another site. The panel does not know who is at this address."},
		{api.NetworkUse{OtherSite: true, Listeners: []api.NetworkListener{{Site: &other}}}, "Listening there today: a program of the site b.example.", ""},
		{api.NetworkUse{TargetOf: []ident.Domain{site, other}, OtherSite: true, Bridge: true}, "The application of this site. The application of b.example as far as the panel can tell, which is reached here past the password of that site. ",
			"The application of this site. The application of b.example as far as the panel can tell, which is reached here past the password of that site. It is behind a bridge of this server, so it is most likely a container, which can also be a part of another site."},
		{api.NetworkUse{Bridge: true}, "The panel sees nobody listening there today.", "It is behind a bridge of this server, so it is most likely a container, which can also be a part of another site."},
	} {
		if got := inQuestion(portToday(tt.use, site)...); !strings.HasPrefix(got, tt.port) {
			t.Errorf("a port with %+v: %q, want %q", tt.use, got, tt.port)
		}
		if got := inQuestion(placeToday(tt.use, site, false)...); tt.place != "" && got != tt.place {
			t.Errorf("an address with %+v: %q, want %q", tt.use, got, tt.place)
		}
	}
}

func TestWhoIsInANetworkToday(t *testing.T) {
	site, other := domain("a.example"), domain("b.example")
	for want, use := range map[string]api.NetworkUse{
		"The panel does not know exactly who is at these addresses.":                                                                                                {},
		"Some of these addresses are behind a bridge of this server, so most likely there are containers, which can also":                                           {Bridge: true},
		"The application of b.example as far as the panel can tell, which is reached here past the password of that site. Applications of further sites. The panel": {TargetOf: []ident.Domain{other}, OtherSite: true, More: true},
	} {
		if got := inQuestion(placeToday(use, site, true)...); !strings.HasPrefix(got, want) {
			t.Errorf("%+v: %q, want %q", use, got, want)
		}
	}
	// Another site beside something of its own.
	for want, use := range map[string]api.NetworkUse{
		"SSH. A program of another site. ":                          {SSH: true, OtherSite: true},
		"The application of this site. A program of another site. ": {TargetOf: []ident.Domain{site}, OtherSite: true},
	} {
		if got := inQuestion(portToday(use, site)...); !strings.HasPrefix(got, want) {
			t.Errorf("%+v: %q, want %q", use, got, want)
		}
	}
	if got := inQuestion(placeToday(api.NetworkUse{TargetOf: []ident.Domain{site}, OtherSite: true}, site, false)...); !strings.HasPrefix(got, "The application of this site. Something of another site. ") {
		t.Error(got)
	}
}

func inEnglish(list []texts.Text) string {
	words := make([]string, len(list))
	for i, one := range list {
		words[i] = texts.InEnglish(one)
	}
	return strings.Join(words, "|")
}

func TestWhoIsThereInShort(t *testing.T) {
	site, other := domain("a.example"), domain("b.example")
	for _, tt := range []struct {
		use         api.NetworkUse
		mail        bool
		port, place string
	}{
		{api.NetworkUse{}, false, "Nobody seen there today", "Not known who is there"},
		{api.NetworkUse{ListenersUnknown: true}, false, "Not known who listens there", ""},
		{api.NetworkUse{ListenersUnknown: true, SSH: true}, false, "SSH|Not known who listens there", ""},
		{api.NetworkUse{ListenersUnknown: true, Listeners: []api.NetworkListener{{Service: "postfix", Program: "master"}}}, false, "postfix (master)|Perhaps others", ""},
		{listening(api.NetworkListener{Service: "postfix", Program: "master"}), true, "Mail server (postfix)", ""},
		{listening(api.NetworkListener{Program: "exim4"}), true, "Mail server (exim4)", ""},
		{api.NetworkUse{SSH: true, Listeners: []api.NetworkListener{{Service: "ssh", Program: "sshd"}}}, false, "SSH", ""},
		{api.NetworkUse{SSH: true, Listeners: []api.NetworkListener{{Program: "sshd"}}}, false, "SSH|Program sshd", ""}, // only its unit is certain
		{api.NetworkUse{SSH: true, Listeners: []api.NetworkListener{{Service: "ssh"}, {Program: "node"}}}, false, "SSH|Program node", ""},
		{listening(api.NetworkListener{Service: "nginx"}), false, "nginx", ""},
		{api.NetworkUse{More: true, Listeners: []api.NetworkListener{{Site: &site}, {Container: true}, {}}}, false, "A program of this site|A container|A program without a known name|Perhaps others", ""},
		{api.NetworkUse{OtherSite: true}, false, "A program of another site|Nobody seen there today", "Something of another site|Not known who is there"},
		{api.NetworkUse{OtherSite: true, Listeners: []api.NetworkListener{{Site: &other}}}, false, "A program of the site b.example", ""},
		{api.NetworkUse{TargetOf: []ident.Domain{site, other}, OtherSite: true, Bridge: true}, false, "The application of this site|The application of b.example, as far as the panel can tell, past the password of that site|Nobody seen there today",
			"The application of this site|The application of b.example, as far as the panel can tell, past the password of that site|Most likely a container, maybe of another site"},
	} {
		if got := inEnglish(portInShort(tt.use, site, tt.mail)); got != tt.port {
			t.Errorf("a port with %+v: %q, want %q", tt.use, got, tt.port)
		}
		if got := inEnglish(placeInShort(tt.use, site, false)); tt.place != "" && got != tt.place {
			t.Errorf("an address with %+v: %q, want %q", tt.use, got, tt.place)
		}
	}
	if got := inEnglish(placeInShort(api.NetworkUse{Bridge: true, More: true}, site, true)); got != "Applications of further sites|Most likely also containers, maybe of another site" {
		t.Error(got)
	}
}

// The tab in a language that has only files, in every state that has words of its own.
func TestTheTabNetworkInAnotherLanguage(t *testing.T) {
	other := domain("b.example")
	busy := api.NetworkUse{SSH: true, Bridge: true, OtherSite: true, More: true, TargetOf: []ident.Domain{other},
		Listeners: []api.NetworkListener{{Site: &other}, {Container: true}, {}, {Program: "postfix"}}}
	here := domain("a.example")
	mine := api.NetworkUse{TargetOf: []ident.Domain{here}, OtherSite: true, Bridge: true, Listeners: []api.NetworkListener{{Site: &here}}}
	everything := func(p *networkPanel) {
		ping, away, never := api.NetworkNote{First: p.time, Protocols: []string{"icmp"}}, netip.MustParseAddr("10.0.0.7"), noteAt(p.time, "10.0.0.8", "81", api.NetworkUse{})
		never.Never, never.Use = "postfix", &mine
		udp, allowed, helper := noteAt(p.time, "", "3000", mine), noteAt(p.time, "", "3001", api.NetworkUse{ListenersUnknown: true}), noteAt(p.time, "", "40000", api.NetworkUse{})
		udp.Protocols, allowed.Allowed = []string{"udp"}, true
		notes := api.NetworkNotes{Here: []api.NetworkNote{ping, udp, allowed, noteAt(p.time, "", "3000", busy), noteAt(p.time, "", "25", listening(api.NetworkListener{Program: "postfix"}))},
			Away: []api.NetworkNote{{First: p.time, Address: &away}, noteAt(p.time, "10.0.0.7", "80", mine), never}, HereFull: true, More: 2, HelpersFull: true}
		notes.Helpers = []api.NetworkNote{noteAt(p.time, "", "40001", busy)}
		for range 25 {
			notes.Helpers = append(notes.Helpers, helper)
		}
		p.answer.Refused, p.answer.Reached = notes, notes
		p.uses["25"], p.uses["26"], p.uses["10.0.0.0/8"] = busy, mine, busy
	}
	closed, many := closedExcept([]string{"25", "26"}, "10.0.0.0/8", "10.0.0.5/32 80"), []string{}
	for i := range api.MaxNetworkExceptions {
		many = append(many, fmt.Sprint(1000+i))
	}
	old, unread := time.Hour*24*90, func(p *networkPanel) { p.answer.Rules, p.answer.Since = api.NetworkRulesUnknown, time.Time{} }
	refused := 0
	for name, tt := range map[string]struct {
		network api.NetworkSpec
		change  func(p *networkPanel)
		send    []string // instead of loading the tab
	}{
		"open":                   {api.NetworkSpec{}, everything, nil},
		"open, nothing":          {api.NetworkSpec{}, func(*networkPanel) {}, nil},
		"open, nothing for long": {api.NetworkSpec{}, func(p *networkPanel) { p.answer.Since = p.time.Add(-old) }, nil},
		"open, empty":            {api.NetworkSpec{}, func(p *networkPanel) { p.answer.Reached.HereFull, p.answer.Reached.HelpersFull = true, true }, nil},
		"open, not known":        {api.NetworkSpec{}, unread, nil},
		"open, closed there":     {api.NetworkSpec{}, func(p *networkPanel) { everything(p); p.applied.Network = closed }, nil},
		"maybe closed":           {api.NetworkSpec{}, func(p *networkPanel) { unread(p); p.server.NetworkProblem = "a.example" }, nil},
		"closed":                 {closed, everything, nil},
		"closed, nothing":        {api.NetworkSpec{Closed: true}, func(*networkPanel) {}, nil},
		"closed, new":            {api.NetworkSpec{Closed: true}, func(p *networkPanel) { p.answer.Since = p.time }, nil},
		"closed, empty":          {closed, func(p *networkPanel) { p.answer.Refused.HereFull, p.answer.Reached.HereFull = true, true }, nil},
		"closed, not known":      {closed, unread, nil},
		"not certain":            {closed, func(p *networkPanel) { unread(p); p.answer.Problem = "a.example" }, nil},
		"no rules":               {closed, func(p *networkPanel) { p.answer.Rules = api.NetworkRulesMissing }, nil},
		"full":                   {closedExcept(many), func(*networkPanel) {}, nil},
		"open there":             {closed, func(p *networkPanel) { everything(p); p.applied.Network, p.applied.Enabled = api.NetworkSpec{}, false }, nil},
		"open there, nothing":    {closed, func(p *networkPanel) { p.applied.Network = api.NetworkSpec{} }, nil},
		"open there, for long":   {closed, func(p *networkPanel) { p.applied.Network, p.answer.Since = api.NetworkSpec{}, p.time.Add(-old) }, nil},
		"open there, empty":      {closed, func(p *networkPanel) { p.applied.Network, p.answer.Reached.HereFull = api.NetworkSpec{}, true }, nil},
		"open there, not known":  {closed, func(p *networkPanel) { unread(p); p.applied.Network = api.NetworkSpec{} }, nil},
		"others there":           {closed, func(p *networkPanel) { p.applied.Network = closedExcept([]string{"27"}) }, nil},
		"another target there":   {closed, func(p *networkPanel) { p.applied.Proxy = target(t, "http://127.0.0.1:4000") }, nil},
		"no target there":        {closed, func(p *networkPanel) { p.applied.Proxy = nil }, nil},
		"not told":               {closed, func(p *networkPanel) { p.answer.Rules = "" }, nil},
		"mistakes":               {closed, everything, []string{"/allow-network", "network", "", "network_port", "53"}},
		"with a port":            {closed, everything, []string{"/allow-network", "network", "10.0.0.5:80"}},
		"in brackets":            {closed, everything, []string{"/allow-network", "network", "[fd00::1]"}},
		"everybody":              {closed, everything, []string{"/allow-network", "network", "0.0.0.0/0"}},
		"allowed twice":          {closed, everything, []string{"/allow-network", "network", "10.0.0.5", "network_port", "80"}},
		"no port":                {closed, everything, []string{"/allow-port"}},
		"a port twice":           {closed, everything, []string{"/allow-port", "port", "25"}},
		"gone":                   {closed, everything, []string{"/remove"}},
		"closed already":         {closed, everything, []string{"/close", "keep", "25"}},
		"open already":           {api.NetworkSpec{}, everything, []string{"/open"}},
		"needs none":             {api.NetworkSpec{}, everything, []string{"/allow-port", "port", "3000"}},
		"needs no network":       {api.NetworkSpec{}, everything, []string{"/allow-network", "network", "10.0.0.5", "network_port", "80"}},
		"needs no address":       {api.NetworkSpec{}, everything, []string{"/allow-network", "network_port", "80"}},
		"no more":                {closedExcept(many), everything, []string{"/allow-port", "port", "3000"}},
		"not offered":            {api.NetworkSpec{}, everything, []string{"/close", "keep", "4000"}},
		"cannot close":           {api.NetworkSpec{}, func(p *networkPanel) { p.server.NetworkProblem = "a.example" }, nil},
		"no answer":              {api.NetworkSpec{}, func(p *networkPanel) { p.fails[api.OpSiteNetwork] = errors.New("hang up") }, nil},
		"closed, no answer":      {closed, func(p *networkPanel) { p.fails[api.OpSiteNetwork] = errors.New("hang up") }, nil},
		"an older agent":         {api.NetworkSpec{}, func(p *networkPanel) { p.fails[api.OpSiteNetwork] = &rpc.Error{Code: rpc.CodeUnknownOp} }, nil},
		"a job waits":            {closed, func(p *networkPanel) { p.requestNetwork(api.NetworkSpec{Closed: true}) }, nil},
		"an old form":            {api.NetworkSpec{}, everything, []string{"/close", "version", "99", "keep", "465"}},
	} {
		p := newNetworkPanel(t, "kind", "proxy", "proxy", "http://127.0.0.1:3000")
		p.set(tt.network)
		p.agentHas(func() { tt.change(p) })
		p.speaks(anotherLanguage(t))
		var pages []response
		if tt.send != nil {
			page := p.post(p.path+tt.send[0], append(slices.Clone(tt.send[1:]), "version", p.version())...) // the first version counts
			if pages = append(pages, page); page.StatusCode != 409 && page.StatusCode != 422 {
				t.Errorf("%s: %d", name, page.StatusCode)
			}
		} else {
			pages = append(pages, p.get(p.path), p.panel.get(p.path), p.panel.get(p.path+"?now=1"))
		}
		// Whatever a form says if it is refused, in each state. If it is not, it leads to a question, whose page has tests of its own.
		for _, form := range [][]string{{"/close"}, {"/close", "keep", "25"}, {"/close", "keep", "4000"}, {"/open"}, {"/remove"}, {"/allow-port"}, {"/allow-port", "port", "3000"},
			{"/allow-port", "port", "25"}, {"/allow-network"}, {"/allow-network", "network", "10.0.0.7", "network_port", "80"}, {"/allow-network", "network", "10.0.0.5", "network_port", "80"}} {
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
			if found := englishOn(response{body: content}, "a.example", "A.example", "b.example", "http", "postfix", "UDP", "fd00", "UTC", networkCommand); !ok || len(found) > 0 {
				t.Errorf("%s, in English: %q", name, found)
			}
		}
	}
	if refused < 500 {
		t.Errorf("only %d forms were refused", refused)
	}
}

// The newest of all kinds, and nothing that works by now.
func TestTheNewestRefusal(t *testing.T) {
	p := newNetworkPanel(t)
	allowed := noteAt(p.time, "", "25", api.NetworkUse{})
	allowed.Allowed = true
	answer := api.SiteNetwork{Network: api.NetworkSpec{Closed: true}, Refused: api.NetworkNotes{
		Here: []api.NetworkNote{allowed, noteAt(p.time.Add(-3*time.Hour), "", "26", api.NetworkUse{})},
		Away: []api.NetworkNote{noteAt(p.time.Add(-2*time.Hour), "10.0.0.7", "80", api.NetworkUse{})},
	}}
	if got := newestRefusal(&answer); got == nil || texts.InEnglish(got.Name) != "10.0.0.7 port 80" {
		t.Errorf("%+v", got)
	}
	answer.Refused.Helpers = []api.NetworkNote{noteAt(p.time.Add(-time.Hour), "", "40000", api.NetworkUse{})}
	if got := newestRefusal(&answer); got == nil || texts.InEnglish(got.Name) != "port 40000 of this server" {
		t.Errorf("%+v", got)
	}
	answer.Network.Closed = false
	if got := newestRefusal(&answer); got != nil {
		t.Errorf("an open site: %+v", got)
	}
}

// boxesOn returns the values of the boxes of a page, and those that are ticked. All belong to the form that closes the network.
func boxesOn(t *testing.T, page response) (all, ticked []string) {
	t.Helper()
	inForm := map[string]bool{}
	for form := range page.forms("/network/close") {
		for n := range form.Descendants() {
			inForm[attr(n, "id")] = true
		}
	}
	for n := range page.nodes() {
		if attr(n, "type") == "checkbox" {
			all = append(all, attr(n, "value"))
			if has(n, "checked") {
				ticked = append(ticked, attr(n, "value"))
			}
			if !inForm[attr(n, "id")] {
				t.Errorf("a box belongs to no form: %v", n.Attr)
			}
		}
	}
	return all, ticked
}

// The boxes are empty, and what is ticked is named with who is there. Nothing depends on what the site adds meanwhile.
func TestWhatTheSiteHasReachedBeforeItIsClosed(t *testing.T) {
	p := newNetworkPanel(t)
	postfix := listening(api.NetworkListener{Service: "postfix"})
	ssh := noteAt(p.time.Add(-time.Hour), "", "22", api.NetworkUse{SSH: true})
	own := noteAt(p.time, "", "3000", api.NetworkUse{})
	own.Allowed = true
	p.agentHas(func() {
		p.uses["25"] = postfix
		p.answer.Reached.Here = []api.NetworkNote{noteAt(p.time, "", "25", postfix), ssh, own}
		p.answer.Reached.Away = []api.NetworkNote{noteAt(p.time.Add(-30*time.Minute), "10.0.0.7", "5432", api.NetworkUse{})}
		p.answer.Reached.Helpers = []api.NetworkNote{noteAt(p.time, "", "40000", listening(api.NetworkListener{Container: true})), noteAt(p.time, "", "40001", api.NetworkUse{})}
	})
	page := p.get(p.path)
	if all, ticked := boxesOn(t, page); !slices.Equal(all, []string{"25"}) || ticked != nil {
		t.Errorf("boxes %q, ticked %q", all, ticked)
	}
	wantText(t, "the tab", page, "Since 13 Dec 2026, 10:01 UTC , the site has also used this, which stops:", "Port 25 of this server Mail server (postfix) Keep : Port 25 of this server 10.0.0.7 port 5432 Not known who is there", "Port 22 of this server SSH , Nobody seen there today", "Tick only what you know that the site needs: the list also has what an intruder tries. Where a line does not say otherwise, you can allow it later.")
	if strings.Contains(page.text(), "Port 3000") {
		t.Errorf("what goes on is among what stops: %s", page.text())
	}
	if text := page.text(); strings.Index(text, "10.0.0.7 port 5432") > strings.Index(text, "Port 22 of this server") {
		t.Error("the newest is not first across both kinds")
	}

	// Nothing is ticked. First what can be allowed, the oldest before the others.
	wantText(t, "nothing ticked", p.change(page, p.path+"/close"), "Reached lately and refused from then on: port 25 of this server, port 22 of this server, 10.0.0.7 port 5432 and port 40000 of this server. The site also reached ports that programs get by chance: 40001. Most likely these were its own helpers, which go on working. The panel has notes since 13 Dec 2026, 10:01 UTC, so what runs more rarely is not among them. Ends:")

	form := page.form(p.path + "/close")
	form["keep"] = []string{"25"}
	question := p.submit(p.path+"/close", form)
	wantText(t, "the question", question, "Allowed as well: port 25 of this server, over TCP and UDP. That is whoever is there now or later", "At port 25: Listening there today: postfix.",
		"Reached lately and refused from then on: port 22 of this server, 10.0.0.7 port 5432 and port 40000 of this server.")
	p.agentHas(func() {
		p.answer.Reached.Here = append(p.answer.Reached.Here, noteAt(p.time, "", "3999", api.NetworkUse{}))
	})
	if res := p.agree(question); res.StatusCode != 303 || p.network() != "closed, except for port 25 of this server" {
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

	// What a list says that is not whole, and one that says nothing.
	for name, tt := range map[string]struct {
		change func()
		want   string
	}{
		"full":           {func() { p.answer.Reached.AwayFull = true }, "There can be more, because the list is not complete."},
		"left out":       {func() { p.answer.Reached.More = 1 }, "There can be more, because the list is not complete."},
		"rules changed":  {func() { p.answer.Rules = api.NetworkRulesUnknown }, "There can be more, because the list is not complete."},
		"unread":         {func() { p.answer.Rules, p.answer.Reached = api.NetworkRulesUnknown, api.NetworkNotes{} }, "Not known: what the site has reached lately, and so what may stop working. The panel cannot read its notes about that at present."},
		"nothing at all": {func() { p.answer.Reached = api.NetworkNotes{} }, "Reached lately and refused from then on: nothing that the panel has noted. The panel has notes since 13 Dec 2026, 10:01 UTC"},
		"helpers": {func() {
			p.answer.Reached = api.NetworkNotes{Helpers: []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{})}}
		}, "Reached lately and refused from then on: nothing of which that is certain. The site also reached ports that programs get by chance: 40000. Most likely these were its own helpers, which go on working."},
		"helpers of nobody knows whom": {func() {
			p.answer.Reached = api.NetworkNotes{Helpers: []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{ListenersUnknown: true})}}
		}, "ports that programs get by chance: 40000. It is not known whose these were: helpers of the site itself go on working, and everybody else is refused."},
		"helpers of a list that cannot be read": {func() {
			p.answer.Rules, p.answer.Reached = api.NetworkRulesUnknown, api.NetworkNotes{Helpers: []api.NetworkNote{noteAt(p.time, "", "40000", api.NetworkUse{})}}
		}, "The site also reached ports that programs get by chance: 40000."},
		"other helpers":           {func() { p.answer.Reached.HelpersFull = true }, "There can be more, because the list is not complete."},
		"since nobody knows when": {func() { p.answer.Since = time.Time{} }, "It is not known since when the panel has notes, so more can stop working."},
		"for long":                {func() { p.answer.Since = p.time.Add(-90 * 24 * time.Hour) }, "The panel has notes about the last 30 days, so what runs more rarely is not among them."},
	} {
		before := p.answer
		p.agentHas(tt.change)
		wantText(t, name, p.post(p.path+"/close", "version", p.version()), tt.want)
		p.agentHas(func() { p.answer = before })
	}
	// 30 new ports do not push out what the site has used for long.
	p.agentHas(func() {
		p.answer.Reached = api.NetworkNotes{Here: []api.NetworkNote{noteAt(p.time.Add(-20*24*time.Hour), "", "25", postfix)}}
		for i := range 30 {
			p.answer.Reached.Here = append(p.answer.Reached.Here, noteAt(p.time.Add(-time.Duration(i)*time.Hour), "", fmt.Sprint(5000+i), api.NetworkUse{}))
		}
	})
	wantText(t, "many", p.post(p.path+"/close", "version", p.version()), "refused from then on: port 25 of this server, port 5029 of this server", "and 11 more.")

	// Nobody but the browser of the owner sends this field, and it cannot begin a line of the question.
	wantText(t, "the field", p.post(p.path+"/close", "version", p.version(), reachedField, "en Not known: x\n- Safe: yes"), "Not known: x - Safe: yes")
	other := p.post(p.path+"/close", "version", p.version(), reachedField, "pl Not known: x")
	if !other.isQuestion() || strings.Contains(other.text(), "Not known: x") {
		t.Errorf("words of another language are in the question: %s", other.text())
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

// Ticks are not lost if a form comes back, and a box allows nothing that belongs to somebody else by now.
func TestTicksComeBack(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentHas(func() {
		p.answer.Reached.Here = []api.NetworkNote{noteAt(p.time, "", "25", api.NetworkUse{}), noteAt(p.time, "", "587", api.NetworkUse{}), noteAt(p.time, "", "3000", api.NetworkUse{})}
	})
	send := func(version string, keep ...string) response {
		t.Helper()
		form := url.Values{"version": {version}, "keep": keep}
		return p.submit(p.path+"/close", form)
	}
	back := func(name string, res response, want string, keep ...string) {
		t.Helper()
		wantText(t, name, res, want)
		if _, ticked := boxesOn(t, res); res.StatusCode != 409 || !slices.Equal(ticked, keep) {
			t.Errorf("%s: %d, ticked %q, want %q", name, res.StatusCode, ticked, keep)
		}
	}
	back("an old form", send("99", "25", "587"), texts.InEnglish(networkChanged), "25", "587")
	back("gone from the list", send("99", "25", "465"), "Port 465 of this server Not in the list any more Keep : Port 465 of this server", "25", "465")
	p.agentHas(func() { p.taken["587"], p.taken["465"] = true, true })
	back("somebody else as well", send(p.version(), "25", "587", "465", "3000"), "A tick cannot keep this allowed any more, because somebody else may be there by now: port 587 of this server, port 465 of this server and port 3000 of this server. Nothing was changed.", "25", "587", "3000", "465")
	p.set(api.NetworkSpec{Closed: true}) // somebody else has closed it
	res := send("99", "25", "465", "<b>x")
	wantText(t, "closed meanwhile", res, texts.InEnglish(networkChanged), "You have ticked: port 25 of this server and port 465 of this server. It was not saved, and at present this page has no form for it.")
	if res.StatusCode != 409 || strings.Contains(res.body, "<b>x") {
		t.Errorf("%d", res.StatusCode)
	}
	p.set(api.NetworkSpec{})
	for _, keep := range []string{"x", "127.0.0.1 25", "10.0.0.7 5432", ""} {
		if res := send(p.version(), keep); res.StatusCode != 409 || !strings.Contains(res.text(), "Nothing was changed.") {
			t.Errorf("%q: %d", keep, res.StatusCode)
		}
	}
	p.agentHas(func() { p.fails[api.OpSiteNetwork] = rpc.Failed("nft is busy", nil) })
	back("no answer", send(p.version(), "25"), "What you have ticked could not be checked. Nft is busy. Nothing was changed.", "25")
	question := send(p.version())
	wantText(t, "without a tick", question, "Not known: what the site has reached lately, and so what may stop working. Nft is busy.")
	if res := p.agree(question); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
}

// No button leads to an error.
func TestButtonsThatCannotWork(t *testing.T) {
	const button = "Allow : Port 25 of this server"
	p := newNetworkPanel(t)
	p.agentHas(func() {
		p.answer.Refused.Here = []api.NetworkNote{noteAt(p.time, "", "25", api.NetworkUse{})}
		p.answer.Reached.Here = p.answer.Refused.Here
	})
	p.set(api.NetworkSpec{Closed: true})
	wantText(t, "a button", p.get(p.path), button)
	p.set(closedExcept([]string{"25"}))
	p.agentHas(func() { p.applied.Network = api.NetworkSpec{} })
	page := p.get(p.path)
	wantText(t, "in the settings", page, "Port 25 of this server Nobody seen there today , allowed in the panel, not on the server yet , first on")
	var many []string
	for i := range api.MaxNetworkExceptions {
		many = append(many, fmt.Sprint(1000+i))
	}
	p.set(closedExcept(many))
	pages := map[string]response{"in the settings": page, "full": p.get(p.path)}
	p.set(api.NetworkSpec{Closed: true})
	p.post(sitePath(p.site())+"/delete", "version", p.version(), "confirm_domain", "a.example", codeField, p.code())
	pages["being deleted"] = p.get(p.path)
	p.finish(store.JobFailed, "it has begun")
	p.agentHas(func() { p.deleting = true })
	pages["half deleted"] = p.get(p.path)
	for name, page := range pages {
		if strings.Contains(page.text(), button) {
			t.Errorf("%s: %s", name, page.text())
		}
	}
}

// Without a script, nothing is loaded afterwards.
func TestTheListsWithoutAScript(t *testing.T) {
	p := newNetworkPanel(t)
	p.agentHas(func() { p.answer.Reached.Here = []api.NetworkNote{noteAt(p.time, "", "25", api.NetworkUse{})} })
	page := p.panel.get(p.path)
	wantText(t, "while it loads", page, "Asking the server. This can take half a minute.", "What the server has could not be loaded. Load this page again.", "What else the site has used lately could not be loaded, so it is not known here what stops.")
	if !strings.Contains(page.body, `data-not-loaded role="alert" hidden`) {
		t.Error("it says at once that it did not work")
	}
	if !strings.Contains(page.body, `href="`+p.path+`?now=1"`) || strings.Contains(page.text(), "Port 25") {
		t.Errorf("no way without a script: %s", page.body)
	}
	shown := 0
	for n := range page.nodes() { // whoever has no script is not told that something is loaded, but that it is missing
		if has(n, "data-loading") {
			if shown++; !has(n, "hidden") || !has(n, "data-js") {
				t.Errorf("it says without a script that something is loaded: %v", n.Attr)
			}
		}
	}
	if _, form, _ := strings.Cut(page.body, `id="close-network"`); shown != 2 || !strings.Contains(form, `<noscript>What else the site has used lately is missing here: <a href="`+p.path+`?now=1">show it without JavaScript</a>.</noscript>`) {
		t.Errorf("%d places wait, and the form does not say that its list is missing: %s", shown, form)
	}
	page = p.panel.get(p.path + "?now=1")
	wantText(t, "without a script", page, "Open This site reaches everything", "Port 25 of this server", "Keep")
	if strings.Contains(page.body, "hx-swap-oob") || strings.Contains(page.body, p.path+"/now") {
		t.Error("it waits for something nevertheless")
	}
	if part := p.panel.get(p.path + "/now"); !strings.Contains(part.body, `hx-swap-oob="innerHTML:#network-said">Network: Open<`) || !strings.Contains(p.panel.get(p.path).body, `id="network-said" aria-live="polite"`) {
		t.Errorf("a screen reader hears nothing: %s", part.body)
	}
}

// The site is closed while the page of an open one waits, so there is no list for its form.
func TestAPartForAFormThatIsGone(t *testing.T) {
	p := newNetworkPanel(t)
	p.set(api.NetworkSpec{Closed: true})
	const says = `hx-swap-oob="innerHTML:#network-stops"><p>The settings of this site were changed meanwhile. Load this page again.</p>`
	if waits := p.panel.get(p.path + "/now?closes"); !strings.Contains(waits.body, says) {
		t.Errorf("the page waits for ever: %s", waits.body)
	}
	if page := p.panel.get(p.path); strings.Contains(p.panel.get(p.path+"/now").body, "#network-stops") || strings.Contains(page.body, "?closes") {
		t.Error("a closed site has no such form")
	}
}

// The other way round: the page is one of a closed site.
func TestAPageOfASiteThatIsOpenedMeanwhile(t *testing.T) {
	p := newNetworkPanel(t)
	const says = `hx-swap-oob="innerHTML:#network-lists"><p>The settings of this site were changed meanwhile. Load this page again.</p>`
	if body := p.panel.get(p.path + "/now").body; !strings.Contains(body, says) {
		t.Errorf("no hint: %s", body)
	}
	if page := p.get(p.path); strings.Contains(page.text(), "changed meanwhile") || strings.Contains(p.panel.get(p.path+"?now=1").text(), "changed meanwhile") {
		t.Errorf("nothing has changed: %s", page.text())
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
	wantText(t, "the tab", p.get(p.path), "Open This site reaches everything")
	p.wantRow(p.site(), "Network", "Not known", "So it is not known what this site reaches right now.") // the rest of the overview does not wait for it
	p.agentTimeout = time.Minute                                                                        // for everything else in the question
	p.set(api.NetworkSpec{Closed: true})
	p.agentTimeout = 60 * time.Millisecond
	question := p.change(p.panel.get(p.path), p.path+"/allow-port", "port", "3000")
	if !question.isQuestion() || strings.Contains(question.text(), "Not known") {
		t.Errorf("%d %s", question.StatusCode, question.text())
	}
	if limit := newPanel(t).networkTimeout; limit <= api.SiteNetworkWait || limit > 50*time.Second {
		t.Errorf("the panel waits for %s, the agent for %s, and the server cuts off after a minute", limit, api.SiteNetworkWait)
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
		p.uses["3000"] = api.NetworkUse{TargetOf: []ident.Domain{other}, OtherSite: true, Listeners: []api.NetworkListener{{Container: true}}}
	})
	res := p.confirm(question)
	if res.StatusCode != 409 || !strings.Contains(res.text(), "Your code was not used") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	wantText(t, "another one", res, "At port 3000: The application of api.example as far as the panel can tell, which is reached here past the password of that site. Listening there today: a container.")

	question = p.change(p.get(p.path), p.path+"/allow-network", "network", "172.18.0.2", "network_port", "80")
	wantText(t, "an address", question, "At 172.18.0.2 port 80: The panel does not know who is at this address.")
	p.agentHas(func() { p.uses["172.18.0.2 port 80"] = api.NetworkUse{Bridge: true, TargetOf: []ident.Domain{other}} })
	if res := p.confirm(question); res.StatusCode != 409 || !strings.Contains(res.text(), "At 172.18.0.2 port 80: The application of api.example") {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.agentHas(func() { p.fails[api.OpSiteNetwork] = rpc.Failed("nft is busy", nil) })
	wantText(t, "not known", p.change(res, p.path+"/allow-port"), "Not known: who is there today. Nft is busy.")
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
	wantText(t, "the form", p.get(sitePath(p.site())+"/backups"), "the next page can take a minute and a half")
	wantText(t, "open", ask(api.BackupNetwork{}, nil), "Reaches in the network: everything on this server and in its private networks. It was open then.")
	wantText(t, "closed", ask(api.BackupNetwork{Network: api.NetworkSpec{Closed: true}}, nil), "Reaches in the network: the internet, its databases, the websites on this server (not over HTTP/3) and name servers. It was closed then.")
	wantText(t, "with exceptions", ask(api.BackupNetwork{
		Network: closedExcept([]string{"25", "3000"}, "10.0.0.5/32 5432"),
		Ports:   []api.NetworkPort{{Port: port("3000"), Use: listening(api.NetworkListener{Program: "node"})}}, Unknown: []string{"SSH is not known."},
	}, nil), "Allowed again: port 25 of this server, port 3000 of this server and 10.0.0.5 port 5432.", "At port 25: it could not be found out.", "At port 3000: Listening there today: node.", "Not certain: SSH is not known.")

	target, err := ident.ParseProxyTarget("http://127.0.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, "a proxy", ask(api.BackupNetwork{Network: api.NetworkSpec{Closed: true}, Target: &target}, nil), "name servers and the application behind the site, at http://127.0.0.1:3000. It was closed then.",
		"Not restricted: the application behind the site, at http://127.0.0.1:3000. It is no part of the site, and nothing here restricts it.")
	wantText(t, "a proxy that was open", ask(api.BackupNetwork{Target: &target}, nil), "It was open then. Not restricted: the application behind the site, at http://127.0.0.1:3000. It is no part of the site, and nothing here restricts it.")
	wantText(t, "an address", ask(api.BackupNetwork{
		Network: closedExcept(nil, "10.0.0.5/32 5432", "224.0.0.0/4"), Networks: []api.NetworkPlace{{Network: closedExcept(nil, "10.0.0.5/32 5432").Networks[0], Use: api.NetworkUse{Bridge: true}}},
	}, nil), "At 10.0.0.5 port 5432: It is behind a bridge of this server", "At 224.0.0.0/4: it could not be found out.")
	wantText(t, "the field", p.post(missingPath, "version", p.version(), "backup", "local "+snapID, unreadField, "en x\n- Safe: yes"), "x - Safe: yes If its network")

	// On a server that cannot load the rules, a site comes back only if it was open.
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpServerStatus {
			return api.ServerStatus{NetworkProblem: "no nft"}, nil
		}
		return before(op, req, progress)
	})
	const reason = "This server cannot close the network of a site at present: no nft."
	wantText(t, "closed, without rules", ask(api.BackupNetwork{Network: api.NetworkSpec{Closed: true}}, nil), "In the way: "+reason, "The restore fails until that is repaired.")
	wantText(t, "unknown, without rules", ask(api.BackupNetwork{}, errors.New("hang up")), "In the way, if its network was closed: "+reason, "The restore fails then until that is repaired.")
	if res := ask(api.BackupNetwork{}, nil); strings.Contains(res.text(), "In the way") {
		t.Errorf("open, without rules: %s", res.text())
	}
	p.setAgent(before)
	if res := ask(api.BackupNetwork{Network: api.NetworkSpec{Closed: true}}, nil); strings.Contains(res.text(), "In the way") {
		t.Errorf("closed, with rules: %s", res.text())
	}

	// The request that confirms it must not read the backup for another minute: the code would end.
	question := ask(api.BackupNetwork{}, rpc.Failed("the backup could not be read within a minute", nil))
	wantText(t, "a failure", question, "Not known: what the site reaches in the network then. The backup could not be read within a minute. If its network was closed, its exceptions count again", "If it was open, it reaches everything on this server and in its private networks again.", "If it was a reverse proxy, the application behind it is the one of that time again.")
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
	if limit := newPanel(t).backupTimeout; limit <= api.BackupNetworkAnswer || limit+20*time.Second > nginx {
		t.Errorf("the panel waits for %s, the agent takes up to %s, and nginx waits for %s", limit, api.BackupNetworkAnswer, nginx)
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
