package web

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// inPolish has the panel in a language that has the sentences of the agent.
func (p *calmSite) inPolish(t *testing.T) {
	t.Helper()
	choices, err := texts.Choices()
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range choices {
		if choice.Tag == "pl" {
			polish, err := choice.Ready()
			if err != nil {
				t.Fatal(err)
			}
			p.speaks(polish)
			return
		}
	}
	t.Fatal("there is no Polish")
}

// What the agent says about a state is in the language of the page, on the page of it and in the row of the overview, and the words of a
// program within it are marked as English.
func TestStatesOfTheAgentInTheLanguageOfThePage(t *testing.T) {
	const english = `<span lang="en" dir="ltr">`
	for name, tt := range map[string]struct {
		change func(p *calmSite)
		path   string
		wants  []string
	}{
		"network, its own rules": {func(p *calmSite) {
			p.network.Rules = api.NetworkRulesUnknown
			p.network.Problem = "the rules do not have the settings of this site yet. The panel makes the rules again by itself, which takes some seconds. If this stays, look at the dashboard"
		}, "/network?now=1", []string{"Sieć powinna być zamknięta, ale nie ma pewności, że jest. Reguły nie mają jeszcze ustawień tej witryny. Panel sam tworzy reguły od nowa, co trwa kilka sekund. Jeśli to się utrzymuje, zajrzyj na pulpit."}},
		"network, a cause": {func(p *calmSite) {
			p.network.Rules = api.NetworkRulesMissing
			p.network.Problem = "the rules for what sites reach in the network cannot be loaded again: <b>the rules are being loaded</b>"
		}, "/network?now=1", []string{"Nie da się ponownie wczytać reguł, które mówią, z czym witryny mogą łączyć się w sieci: " + english + "&lt;b&gt;the rules are being loaded&lt;/b&gt;</span>."}},
		"network, nobody knows it": {func(p *calmSite) {
			p.network.Rules, p.network.Problem = api.NetworkRulesMissing, "the rules are in place. Nothing is wrong"
		}, "/network?now=1", []string{english + "The rules are in place. Nothing is wrong.</span>"}},
		"ssh": {func(p *calmSite) {
			p.keys.Problem = "SSH sessions of a removed key may still be open. Apply the keys again to end them. /etc/ssh/x was changed. Until that is solved, nobody can log in to this site over SSH. Apply the keys again."
		}, "/ssh", []string{"Aby je zakończyć, zastosuj ponownie klucze. Zmieniono /etc/ssh/x. Dopóki to nie zostanie rozwiązane, nikt nie może zalogować się do tej witryny przez SSH. Zastosuj ponownie klucze."}},
		"certificate, the order": {func(p *calmSite) {
			p.tls.Error = "Let's Encrypt found no usable DNS record for a.example. Let's Encrypt refused b.example: no."
		}, "/tls", []string{"Let&#39;s Encrypt nie znalazło żadnego przydatnego rekordu DNS dla a.example. Let&#39;s Encrypt odrzuciło b.example: " + english + "no</span>."}},
		"certificate, a limit": {func(p *calmSite) {
			p.tls.Error = "Let's Encrypt itself refuses this for now, until 3 Jan 2027, 15:04 UTC. Its words: too many"
		}, "/tls", []string{"odmawia, do <time datetime=\"2027-01-03T15:04:00Z\">3 sty 2027, 15:04 UTC</time>. Jego słowa: " + english + "too many</span>"}},
		"cron": {func(p *calmSite) {
			p.cron.Problem = "The cron daemon is not running, so no job starts by itself."
			p.cron.Drift = []string{"the change of cron job 3 was interrupted", "a sentence of a later agent"}
		}, "/cron", []string{"Usługa cron nie działa", "<li>zmiana zadania crona 3 została przerwana</li>", "<li>" + english + "a sentence of a later agent</span></li>"}},
		"the overview": {func(p *calmSite) {
			p.state.Attention = "The last change was interrupted. Apply the settings of the site again. nginx does not run, so nobody can reach this site or any other one on this server. Apply the settings of the site again to start it."
		}, "/server", []string{"Ostatnia zmiana została przerwana. Zastosuj ponownie ustawienia witryny. nginx nie działa, więc nikt nie otworzy tej witryny"}},
	} {
		p := newCalmSite(t)
		tt.change(p)
		report := func() string { // which stays English, word for word
			data, err := json.Marshal([]any{p.serverReport(), p.siteReport(p.site.Spec.Domain, false)})
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		before := report()
		p.inPolish(t)
		page := p.get(sitePath(p.site) + tt.path)
		for _, want := range tt.wants {
			if !strings.Contains(strings.Join(strings.Fields(page.body), " "), want) {
				t.Errorf("%s: %d, it lacks %q: %s", name, page.StatusCode, want, page.text())
			}
		}
		if now := report(); now != before {
			t.Errorf("%s: the report is another one:\n%s\n%s", name, now, before)
		}
	}
}
