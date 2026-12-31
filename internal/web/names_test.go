package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

// namePanel is a panel with one site, whose agent knows where names lead.
type namePanel struct {
	*calmSite
	verdicts map[string]api.NameVerdict // here if there is none
	silent   bool
}

func newNamePanel(t *testing.T) *namePanel {
	t.Helper()
	p := &namePanel{calmSite: newCalmSite(t), verdicts: map[string]api.NameVerdict{}}
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op != api.OpSiteCheckName {
			return before(op, req, progress)
		}
		var asked api.SiteName
		if err := json.Unmarshal(req, &asked); err != nil || asked.Site != p.site.Spec.Domain {
			t.Errorf("asked with %s: %v", req, err)
		}
		if p.silent {
			return nil, errors.New("no answer")
		}
		if verdict, ok := p.verdicts[asked.Name.String()]; ok {
			return verdict, nil
		}
		return api.NameVerdict{State: api.NameHere}, nil
	})
	return p
}

func (p *namePanel) path() string { return sitePath(p.site) }

func (p *namePanel) rename(name string, fields ...string) response {
	p.t.Helper()
	return p.panel.change(p.get(p.path()+"/settings"), p.path()+"/name", append([]string{"name", name}, fields...)...)
}

// spec is what the panel has.
func (p *namePanel) spec() api.SiteSpec { return p.latest(p.site.ID).Spec }

func (p *namePanel) wantNames(what, name string, aliases, former string) {
	p.t.Helper()
	list := func(names []ident.Domain) string {
		var all []string
		for _, one := range names {
			all = append(all, one.String())
		}
		return strings.Join(all, " ")
	}
	if spec := p.spec(); spec.Name().String() != name || list(spec.Aliases) != aliases || list(spec.Former) != former || spec.Main == spec.Domain {
		p.t.Errorf("%s: called %s (main %q), also %q, before %q, want %s, %q, %q", what, spec.Name(), spec.Main, list(spec.Aliases), list(spec.Former), name, aliases, former)
	}
}

func TestASiteGetsAnotherName(t *testing.T) {
	p := newNamePanel(t)
	question := p.rename("new.example")
	wantText(t, "question", question, "Change the name of the site", "shop.example gets the name new.example.", "Without a break:", "whoever opens shop.example and www.shop.example gets to new.example",
		"With www: the site also answers for www.new.example", "the files in /var/www/shop.example, the SSH user")
	if question.inputs().Has(codeField) {
		t.Error("it asks for a code")
	}
	res := p.agree(question)
	p.wantNames("while the job waits", "new.example", "www.new.example", "shop.example www.shop.example")
	p.finish(store.JobSucceeded, "")
	job := res.Header.Get("Location")
	wantText(t, "job", p.get(job), "Change the name of shop.example to new.example", "Go to new.example")
	wantText(t, "settings", p.get(p.path()+"/settings"), "shop.example Leads to new.example Remove", "www.shop.example Leads to new.example Remove")

	// And back, without the names that it had meanwhile.
	question = p.rename("shop.example", "redirect", "-")
	wantText(t, "back", question, "nobody gets to the site by new.example and www.new.example any more")
	p.agree(question)
	p.finish(store.JobSucceeded, "")
	p.wantNames("back", "shop.example", "www.shop.example", "")
}

func TestWhichNamesASiteHasAfterAChange(t *testing.T) {
	names := func(list string) (all []ident.Domain) {
		for _, name := range strings.Fields(list) {
			all = append(all, domain(name))
		}
		return all
	}
	for what, tt := range map[string]struct {
		aliases, former, name string
		redirect              bool
		wantAliases, want     string
		www                   string
	}{
		"plain":                          {"", "", "b.example", true, "", "a.example", ""},
		"without a redirect":             {"x.example", "", "b.example", false, "x.example", "", ""},
		"to www":                         {"www.a.example", "", "www.a.example", true, "", "a.example", ""},
		"with www":                       {"www.a.example x.example", "", "b.example", true, "x.example", "a.example www.a.example", "www.b.example"},
		"with www to a subdomain":        {"www.a.example", "", "shop.b.example", true, "", "a.example www.a.example", ""},
		"with www, which it has already": {"www.a.example www.b.example", "", "b.example", true, "www.b.example", "a.example www.a.example", ""},
		"to an earlier name":             {"", "b.example c.example", "b.example", true, "", "c.example a.example", ""},
	} {
		spec := api.SiteSpec{Domain: domain("a.example"), Aliases: names(tt.aliases), Former: names(tt.former)}
		after, www := withName(spec, domain(tt.name), tt.redirect)
		if after.Name().String() != tt.name || !slices.Equal(after.Aliases, names(tt.wantAliases)) || !slices.Equal(after.Former, names(tt.want)) || (www == nil) != (tt.www == "") || www != nil && www.String() != tt.www {
			t.Errorf("%s: %+v, www %v", what, after, www)
		}
		if len(spec.Aliases) != len(names(tt.aliases)) || len(spec.Former) != len(names(tt.former)) {
			t.Errorf("%s: the names of before have changed: %+v", what, spec)
		}
	}
}

// As long as the new name does not lead here, nothing is changed, and the form says what is missing.
func TestANameThatDoesNotLeadHere(t *testing.T) {
	server := []netip.Addr{netip.MustParseAddr("192.0.2.10")}
	for what, tt := range map[string]struct {
		name    string
		verdict api.NameVerdict
		says    []string
	}{
		"no record": {"new.example", api.NameVerdict{State: api.NameNowhere, Server: server},
			[]string{"new.example does not lead to this server yet: it has no DNS record. Nothing was changed.", "where the DNS of new.example is managed", "Type A Name new.example Address 192.0.2.10", "Check again"}},
		"an address of the other kind": {"blog.new.example", api.NameVerdict{State: api.NameNowhere, Server: []netip.Addr{netip.MustParseAddr("2001:db8::7")}}, []string{"Type AAAA Name blog.new.example Address 2001:db8::7"}},
		"elsewhere":                    {"new.example", api.NameVerdict{State: api.NameElsewhere, Server: server, Addresses: []netip.Addr{netip.MustParseAddr("203.0.113.5")}}, []string{"new.example leads to 203.0.113.5 and not to this server", "Address 192.0.2.10"}},
		"no certificate there":         {"blog.new.example", api.NameVerdict{State: api.NameNoCloudflare}, []string{"Cloudflare has no certificate for blog.new.example", "If you have only just added it"}},
		"too deep for that":            {"a.blog.new.example", api.NameVerdict{State: api.NameNoCloudflare}, []string{"only for new.example and names with one part before it. Use a-blog.new.example , for example"}},
		"taken":                        {"new.example", api.NameVerdict{State: api.NameTaken, Owner: "other.example"}, []string{"new.example already belongs to the site other.example."}},
		"of the panel":                 {"new.example", api.NameVerdict{State: api.NameTaken}, []string{"new.example is the domain of the panel"}},
	} {
		p := newNamePanel(t)
		p.verdicts[tt.name] = tt.verdict
		jobs := p.jobs()
		res := p.rename(tt.name, "redirect", "-")
		wantText(t, what, res, tt.says...)
		form := res.form(p.path() + "/name")
		if res.StatusCode != 422 || form.Get("name") != tt.name || form.Has("redirect") || p.jobs() != jobs {
			t.Errorf("%s: %d, form %v, %d jobs more", what, res.StatusCode, form, p.jobs()-jobs)
		}
		p.wantNames(what, "shop.example", "www.shop.example", "")
	}
}

func TestNamesThatTheFormRefuses(t *testing.T) {
	p := newNamePanel(t)
	for name, says := range map[string]string{
		"":              "domain",
		"http://x":      "domain",
		"shop.example":  "The site has this name already.",
		"other.example": "other.example already belongs to the site other.example.",
	} {
		if res := p.rename(name); res.StatusCode != 422 || !strings.Contains(res.text(), says) {
			t.Errorf("%q: %d %s", name, res.StatusCode, res.text())
		}
	}
	// Nobody would get in.
	if _, err := p.Store.UpdateSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(spec *api.SiteSpec) { spec.Access.CloudflareOnly = true }, "Change", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.rename("new.example"); res.StatusCode != 422 || !strings.Contains(res.text(), "only lets visitors in through Cloudflare, and new.example does not lead there") {
		t.Errorf("only Cloudflare: %d %s", res.StatusCode, res.text())
	}
	p.verdicts["new.example"] = api.NameVerdict{State: api.NameCloudflare}
	if res := p.rename("new.example"); !res.isQuestion() {
		t.Errorf("behind Cloudflare: %d %s", res.StatusCode, res.text())
	}
	// Without an answer, the job finds out.
	p.silent = true
	wantText(t, "no answer", p.rename("new.example"), "Not known yet: whether new.example leads to this server")
	// A page from before a change.
	page := p.get(p.path() + "/settings")
	p.agree(p.rename("new.example"))
	if res := p.panel.change(page, p.path()+"/name", "name", "third.example"); res.StatusCode != 409 || !strings.Contains(res.text(), "was changed meanwhile") {
		t.Errorf("an old page: %d %s", res.StatusCode, res.text())
	}
	if res := p.rename("third.example"); res.StatusCode != 409 {
		t.Errorf("while a job runs: %d %s", res.StatusCode, res.text())
	}
}

// After a job that has failed, the site is called as before, also for the next change of something else. One that was cut off keeps the
// wish, until it fails when it is repeated.
func TestTheNameAfterAJobThatFails(t *testing.T) {
	p := newNamePanel(t)
	p.agree(p.rename("new.example"))
	p.finish(store.JobFailed, "the site keeps the name shop.example, because there is no certificate for new.example.")
	p.wantNames("failed", "shop.example", "www.shop.example", "")
	if text := p.get(p.path()).text(); strings.Contains(text, "leads here") {
		t.Errorf("the overview: %s", text)
	}
	if err := p.Store.CheckNames(t.Context(), p.other.ID, api.SiteSpec{Domain: p.other.Spec.Domain, Main: domain("new.example")}); err != nil {
		t.Errorf("the name is not free again: %v", err)
	}
	p.agree(p.rename("new.example"))
	p.finish(store.JobInterrupted, "")
	p.wantNames("cut off", "new.example", "www.new.example", "shop.example www.shop.example")
	res := p.post(p.path()+"/apply", "version", fmt.Sprint(p.latest(p.site.ID).Version()))
	if res.isQuestion() {
		res = p.confirm(res)
	}
	if res.StatusCode != 303 {
		t.Fatalf("again: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobFailed, "no")
	p.wantNames("cut off and then failed", "shop.example", "www.shop.example", "")
}

func TestAnEarlierNameGoes(t *testing.T) {
	p := newNamePanel(t)
	p.agree(p.rename("new.example"))
	p.finish(store.JobSucceeded, "")
	page := p.get(p.path() + "/settings")
	res := p.post(p.path()+"/name/remove", "version", fmt.Sprint(p.latest(p.site.ID).Version()), "former", "www.shop.example")
	wantText(t, "question", res, "Remove the earlier name", "nobody gets to the site by www.shop.example any more")
	p.agree(res)
	p.finish(store.JobSucceeded, "")
	p.wantNames("one is gone", "new.example", "www.new.example", "shop.example")
	if res := p.submit(p.path()+"/name/remove", page.form(p.path()+"/name/remove")); res.StatusCode != 409 {
		t.Errorf("an old page: %d", res.StatusCode)
	}
	if res := p.post(p.path()+"/name/remove", "version", fmt.Sprint(p.latest(p.site.ID).Version()), "former", "www.new.example"); res.StatusCode != 409 {
		t.Errorf("not an earlier name: %d", res.StatusCode)
	}
	// Whoever enters it as another name wants the site itself there.
	res = p.panel.change(p.get(p.path()+"/settings"), p.path()+"/settings", "aliases", "www.new.example shop.example")
	p.confirm(res)
	p.wantNames("as another name", "new.example", "www.new.example shop.example", "")
}

// WordPress leads from www. to the name that it knows, and back, so there is a break then.
func TestTheQuestionAboutWWWOfWordPress(t *testing.T) {
	const back, usual = "sends everybody back to the old name until you have run the commands", "has its old address in the database"
	p := newNamePanel(t)
	if _, err := p.Store.UpdateSite(t.Context(), p.site.ID, p.latest(p.site.ID).Version(), func(spec *api.SiteSpec) { spec.PHP.Preset = api.PresetWordPress }, "Change", 0, p.time); err != nil {
		t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
	for name, www := range map[string]bool{"www.shop.example": true, "new.example": false} {
		text := p.rename(name).text()
		if strings.Contains(text, back) != www || strings.Contains(text, usual) == www || strings.Contains(text, "Without a break") == www {
			t.Errorf("%s: %s", name, text)
		}
	}
}

// WordPress has its address in the database. The commands are those of the documentation.
func TestWhatIsLeftToDoAfterAnotherName(t *testing.T) {
	public, err := ident.ParsePublicDir("public")
	if err != nil {
		t.Fatal(err)
	}
	before := &api.SiteNames{Main: domain("old.example")}
	spec := api.SiteSpec{Domain: domain("first.example"), Main: domain("new.example"), Kind: api.KindPHP, PHP: &api.PHPSpec{Preset: api.PresetWordPress}, PublicDir: public}
	step := nameStepOf(api.SiteApply{SiteSpec: spec, Before: before}, "/x/ssh")
	if want := "\nphp wp-cli.phar --path=public search-replace '//old.example' '//new.example' --all-tables-with-prefix --skip-columns=guid"; step == nil || !strings.HasSuffix(step.Commands, want) || strings.Count(step.Commands, "\n") != 1 {
		t.Errorf("WordPress: %+v", step)
	}
	for _, page := range []string{"wordpress.md", "pl/wordpress.md"} {
		text, err := os.ReadFile("../../docs/" + page)
		if commands := strings.NewReplacer("old.example", "OLD", "new.example", "NEW").Replace(step.Commands); err != nil || !strings.Contains(string(text), "\n"+commands+"\n") {
			t.Errorf("%s has other commands than %s: %v", page, commands, err)
		}
	}
	spec.PublicDir = ident.PublicDir{}
	if step := nameStepOf(api.SiteApply{SiteSpec: spec, Before: before}, ""); !strings.Contains(step.Commands, " --path=. ") {
		t.Errorf("without a public directory: %+v", step)
	}
	spec.PHP.Preset = api.PresetLaravel
	if step := nameStepOf(api.SiteApply{SiteSpec: spec, Before: before}, ""); step == nil || step.Commands != "" {
		t.Errorf("Laravel: %+v", step)
	}
	if step := nameStepOf(api.SiteApply{SiteSpec: spec}, ""); step != nil {
		t.Errorf("another change: %+v", step)
	}
	spec.Kind, spec.PHP = api.KindStatic, nil
	if step := nameStepOf(api.SiteApply{SiteSpec: spec, Before: before}, ""); step != nil {
		t.Errorf("only files: %+v", step)
	}

	p := newNamePanel(t)
	job := p.agree(p.rename("new.example")).Header.Get("Location")
	if text := p.get(job).text(); strings.Contains(text, "One step is left") {
		t.Errorf("before the job has ended: %s", text)
	}
	p.finish(store.JobSucceeded, "")
	wantText(t, "the job", p.get(job), "One step is left", "If the application knows its own address, such as Laravel in APP_URL")
}

// The tab Certificate leads to the form if the name of the site is the one that gets no certificate.
func TestTheWayFromTheCertificateToTheName(t *testing.T) {
	p := newNamePanel(t)
	to := `href="` + p.path() + `/settings#name"`
	for i, want := range []bool{true, false} {
		p.tls.Names[i].Covered, p.tls.Names[i].Problem = false, "it has no DNS record"
		if got := strings.Contains(p.get(p.path()+"/tls").body, to); got != want {
			t.Errorf("name %d: %v", i, got)
		}
		p.tls.Names[i].Covered, p.tls.Names[i].Problem = true, ""
	}
}
