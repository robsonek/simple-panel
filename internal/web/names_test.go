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
	there    *api.SiteNames // on the server, if those are others than in the panel
	onList   error          // instead of the settings that the server has
	after    func(string)   // a name was asked about
}

func newNamePanel(t *testing.T) *namePanel {
	t.Helper()
	p := &namePanel{calmSite: newCalmSite(t), verdicts: map[string]api.NameVerdict{}}
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteList {
			list := p.siteList(req)
			for i, site := range list.Sites {
				if p.there != nil && site.Spec.Domain == p.site.Spec.Domain {
					list.Sites[i].Spec = site.Spec.Called(*p.there)
				}
			}
			return list, p.onList
		}
		if op != api.OpSiteCheckName {
			return before(op, req, progress)
		}
		var asked api.SiteName
		if err := json.Unmarshal(req, &asked); err != nil || asked.Site != p.site.Spec.Domain {
			t.Errorf("asked with %s: %v", req, err)
		}
		if p.after != nil {
			defer p.after(asked.Name.String())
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

// set brings other settings to the panel and the server.
func (p *namePanel) set(change func(*api.SiteSpec)) {
	p.t.Helper()
	if _, err := p.Store.UpdateSite(p.t.Context(), p.site.ID, p.latest(p.site.ID).Version(), change, "Change", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
	p.finish(store.JobSucceeded, "")
}

// failInForce ends the oldest job, which has failed after the server had the name.
func (p *namePanel) failInForce() {
	p.t.Helper()
	job, err := p.startOldest()
	if err == nil {
		err = p.Store.FailJobInForce(p.t.Context(), job.ID, "cannot set up the cron jobs of the site, apply it again", p.time)
	}
	if err != nil {
		p.t.Fatal(err)
	}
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
	if strings.Contains(question.text(), "It also answers for") {
		t.Errorf("it says twice which names the site gets: %s", question.text())
	}
	res := p.confirm(question)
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
	p.set(func(spec *api.SiteSpec) { spec.Access.CloudflareOnly = true })
	if res := p.rename("new.example"); res.StatusCode != 422 || !strings.Contains(res.text(), "only lets visitors in through Cloudflare, and new.example does not lead there") {
		t.Errorf("only Cloudflare: %d %s", res.StatusCode, res.text())
	}
	p.verdicts["new.example"] = api.NameVerdict{State: api.NameCloudflare}
	if res := p.rename("new.example"); !res.isQuestion() {
		t.Errorf("behind Cloudflare: %d %s", res.StatusCode, res.text())
	}
	// Without an answer, the job finds out, but not whether the name leads through Cloudflare.
	p.silent = true
	if res := p.rename("new.example"); res.StatusCode != 422 || !strings.Contains(res.text(), "It cannot be found out right now whether new.example leads to this server.") {
		t.Errorf("only Cloudflare, and no answer: %d %s", res.StatusCode, res.text())
	}
	p.set(func(spec *api.SiteSpec) { spec.Access.CloudflareOnly = false })
	wantText(t, "no answer", p.rename("new.example"), "Not known yet: whether new.example leads to this server")
	// A page from before a change.
	page := p.get(p.path() + "/settings")
	p.confirm(p.rename("new.example"))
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
	p.confirm(p.rename("new.example"))
	p.finish(store.JobFailed, "the site keeps the name shop.example, because there is no certificate for new.example.")
	p.wantNames("failed", "shop.example", "www.shop.example", "")
	if text := p.get(p.path()).text(); strings.Contains(text, "leads here") {
		t.Errorf("the overview: %s", text)
	}
	if err := p.Store.CheckNames(t.Context(), p.other.ID, api.SiteSpec{Domain: p.other.Spec.Domain, Main: domain("new.example")}); err != nil {
		t.Errorf("the name is not free again: %v", err)
	}
	p.confirm(p.rename("new.example"))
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
	p.confirm(p.rename("new.example"))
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
	wantText(t, "as another name", res, "No longer sent on: shop.example. Whoever opens one of them gets the site itself.")
	p.agree(res)
	p.wantNames("as another name", "new.example", "www.new.example shop.example", "")
}

// WordPress leads from www. to the name that it knows, and back, so there is a break then.
func TestTheQuestionAboutWWWOfWordPress(t *testing.T) {
	const back, usual = "sends everybody back to the old name until you have run the commands", "has its old address in the database"
	p := newNamePanel(t)
	p.set(func(spec *api.SiteSpec) { spec.PHP.Preset = api.PresetWordPress })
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
	if want := "\nphp wp-cli.phar --path=public search-replace '//old\\.example(?![\\w-]|\\.\\w)' '//new.example' --regex --all-tables-with-prefix --skip-columns=guid\nphp wp-cli.phar --path=public cache flush"; step == nil || !strings.HasSuffix(step.Commands, want) || strings.Count(step.Commands, "\n") != 2 {
		t.Errorf("WordPress: %+v", step)
	}
	for _, page := range []string{"wordpress.md", "pl/wordpress.md"} {
		text, err := os.ReadFile("../../docs/" + page)
		if commands := strings.NewReplacer(`old\.example`, "OLD", "new.example", "NEW").Replace(step.Commands); err != nil || !strings.Contains(string(text), "\n"+commands+"\n") {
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
	job := p.confirm(p.rename("new.example")).Header.Get("Location")
	if text := p.get(job).text(); strings.Contains(text, "One step is left") {
		t.Errorf("before the job has ended: %s", text)
	}
	p.finish(store.JobSucceeded, "")
	wantText(t, "the job", p.get(job), "One step is left", "If the application knows its own address, such as Laravel in APP_URL")
}

// The commands are right from the moment when the server has the name. With www. nobody gets in without them, also if something else
// goes on failing.
func TestTheCommandsAfterAJobThatHasFailed(t *testing.T) {
	const says = "One step is left"
	p := newNamePanel(t)
	p.set(func(spec *api.SiteSpec) { spec.PHP.Preset = api.PresetWordPress })
	steps := func(what, job string, want bool) {
		t.Helper()
		if page := p.get(job); strings.Contains(page.text(), says) != want || strings.Contains(page.body, `id="step-commands"`) != want {
			t.Errorf("%s: a step: %v, want %v: %s", what, !want, want, page.text())
		}
	}
	taken := p.confirm(p.rename("new.example")).Header.Get("Location")
	p.finish(store.JobFailed, "there is no certificate")
	steps("the names went back", taken, false)
	cut := p.confirm(p.rename("new.example")).Header.Get("Location")
	p.finish(store.JobInterrupted, "")
	steps("nobody knows", cut, false)

	res := p.post(p.path()+"/apply", "version", fmt.Sprint(p.latest(p.site.ID).Version()))
	if res.isQuestion() {
		res = p.confirm(res)
	}
	failed := res.Header.Get("Location")
	p.failInForce()
	steps("the server has the name", failed, true)
	steps("the job before", cut, false)
	steps("the first one", taken, false)

	// Once the site has another name, the commands of before would bring the application back to this one.
	apply := func() string {
		t.Helper()
		res := p.post(p.path()+"/apply", "version", fmt.Sprint(p.latest(p.site.ID).Version()))
		if res.isQuestion() {
			res = p.confirm(res)
		}
		p.finish(store.JobSucceeded, "")
		return res.Header.Get("Location")
	}
	second := apply()
	steps("done", second, true)
	steps("it was repeated", failed, false)
	p.confirm(p.rename("third.example"))
	steps("the next name is on its way", second, false)
	p.finish(store.JobFailed, "there is no certificate")
	steps("which did not come", second, true)
	third := p.confirm(p.rename("third.example")).Header.Get("Location")
	p.failInForce()
	steps("the next name", third, true)
	steps("the one before", second, false)
	apply()
	p.set(func(spec *api.SiteSpec) { spec.Enabled = false })
	steps("after another change", second, false)
}

// WordPress can know any of the names that only lead to the site now, so there is a command for each of them. What only begins with
// such a name belongs to somebody else, or is the new one when somebody runs the commands again.
func TestTheCommandsForWordPress(t *testing.T) {
	names := func(list string) (all []ident.Domain) {
		for _, name := range strings.Fields(list) {
			all = append(all, domain(name))
		}
		return all
	}
	for what, tt := range map[string]struct {
		main, aliases, former      string // before
		now, nowAliases, nowFormer string
		want                       []string // the names to replace
	}{
		"with www": {"old.example", "www.old.example shop.example", "", "new.example", "shop.example www.new.example", "old.example www.old.example",
			[]string{`old\.example`, `www\.old\.example`}},
		"without a redirect": {"old.example", "www.old.example", "", "new.example", "", "",
			[]string{`old\.example`, `www\.old\.example`}},
		"one from before": {"old.example", "", "first.example", "new.example", "", "first.example old.example",
			[]string{`old\.example`, `first\.example`}},
		"back to an earlier one": {"old.example", "", "new.example", "new.example", "", "old.example", []string{`old\.example`}},
		"only www":               {"old.example", "www.old.example", "", "www.old.example", "", "old.example", []string{`old\.example`}},
		"it begins with the old one": {"shop.co", "www.shop.co", "", "shop.com", "", "shop.co www.shop.co",
			[]string{`shop\.co`, `www\.shop\.co`}},
	} {
		req := api.SiteApply{SiteSpec: api.SiteSpec{Domain: domain("inner.example"), Main: domain(tt.now), Aliases: names(tt.nowAliases), Former: names(tt.nowFormer)},
			Before: &api.SiteNames{Main: domain(tt.main), Aliases: names(tt.aliases), Former: names(tt.former)}}
		want := "phar/wp-cli.phar"
		for _, one := range tt.want {
			want += "\nphp wp-cli.phar --path=. search-replace '//" + one + `(?![\w-]|\.\w)' '//` + tt.now + "' --regex --all-tables-with-prefix --skip-columns=guid"
		}
		if got := commandsForWordPress(req); !strings.HasSuffix(got, want+"\nphp wp-cli.phar --path=. cache flush") {
			t.Errorf("%s:\n%s\nwant\n%s", what, got, want)
		}
	}
}

// A name that the server does not know as one of the site can have belonged to another one a moment ago, so it needs a code, whichever
// form it is entered in. One that it knows needs none.
func TestWhichNamesNeedACode(t *testing.T) {
	aliases := func(names ...string) func(*namePanel) response {
		return func(p *namePanel) response {
			return p.panel.change(p.get(p.path()+"/settings"), p.path()+"/settings", "aliases", strings.Join(names, " "))
		}
	}
	rename := func(name string, fields ...string) func(*namePanel) response {
		return func(p *namePanel) response { return p.rename(name, fields...) }
	}
	there := func(names ...string) func(*namePanel) {
		return func(p *namePanel) {
			p.there = &api.SiteNames{}
			for _, name := range names {
				p.there.Aliases = append(p.there.Aliases, domain(name))
			}
		}
	}
	for what, tt := range map[string]struct {
		before func(*namePanel)
		send   func(*namePanel) response
		code   bool
	}{
		"a new name":                                 {nil, rename("new.example"), true},
		"a new name without the redirect":            {nil, rename("new.example", "redirect", "-"), true},
		"a new name of a site that is off":           {func(p *namePanel) { p.set(func(spec *api.SiteSpec) { spec.Enabled = false }) }, rename("new.example"), true},
		"another name of the site":                   {nil, rename("www.shop.example"), false},
		"another name without redirect":              {nil, rename("www.shop.example", "redirect", "-"), false},
		"another name that the server does not have": {there(), rename("www.shop.example"), true},
		"another name, as an alias":                  {nil, aliases("www.shop.example", "new.example"), true},
		"an earlier name": {func(p *namePanel) {
			p.set(func(spec *api.SiteSpec) { spec.Aliases, spec.Former = nil, []ident.Domain{domain("was.example")} })
		}, rename("was.example"), false},
		"the server does not answer": {func(p *namePanel) { p.onList = errors.New("hang up") }, rename("www.shop.example"), true},
	} {
		p := newNamePanel(t)
		if tt.before != nil {
			tt.before(p)
		}
		if res := tt.send(p); !res.isQuestion() || res.inputs().Has(codeField) != tt.code {
			t.Errorf("%s: a code: %v, want %v: %d %s", what, res.inputs().Has(codeField), tt.code, res.StatusCode, res.text())
		}
	}
	// With www. that comes along.
	p := newNamePanel(t)
	p.set(func(spec *api.SiteSpec) { spec.Former = append(spec.Former, domain("was.example")) })
	question := p.rename("was.example")
	wantText(t, "with www", question, "With www: the site also answers for www.was.example")
	if !question.inputs().Has(codeField) {
		t.Error("www. comes along without a code")
	}
}

// What the question says besides, and what it must not say.
func TestTheQuestionAboutAnotherName(t *testing.T) {
	for what, tt := range map[string]struct {
		set      func(*api.SiteSpec)
		verdicts map[string]api.NameVerdict
		says     []string
		not      []string
	}{
		"usual": {nil, nil, []string{"Without a break:", "With www:"}, []string{"Without www:", "Your redirects"}},
		// The agent gives it the name at once then, and orders nothing before.
		"turned off":  {func(spec *api.SiteSpec) { spec.Enabled = false }, nil, nil, []string{"Without a break"}},
		"self-signed": {func(spec *api.SiteSpec) { spec.TLS.Mode = api.TLSSelfSigned }, nil, nil, []string{"Without a break"}},
		"www does not lead here": {nil, map[string]api.NameVerdict{"www.new.example": {State: api.NameNowhere}},
			[]string{"Without www: the site does not get www.new.example, because visitors would not get in there yet."}, []string{"With www:"}},
		"www leads past Cloudflare": {func(spec *api.SiteSpec) { spec.Access.CloudflareOnly = true }, map[string]api.NameVerdict{"new.example": {State: api.NameCloudflare}},
			[]string{"Without www: the site does not get www.new.example"}, []string{"With www:"}},
		"www leads through Cloudflare": {func(spec *api.SiteSpec) { spec.Access.CloudflareOnly = true }, map[string]api.NameVerdict{"new.example": {State: api.NameCloudflare}, "www.new.example": {State: api.NameCloudflare}},
			[]string{"With www: the site also answers for www.new.example"}, []string{"Without www:"}},
		"www was an earlier name": {func(spec *api.SiteSpec) { spec.Former = []ident.Domain{domain("www.new.example")} }, nil, []string{"With www: the site also answers for www.new.example"}, nil},
		"a site without www":      {func(spec *api.SiteSpec) { spec.Aliases = nil }, map[string]api.NameVerdict{"www.new.example": {State: api.NameNowhere}}, nil, []string{"With www:", "Without www:"}},
	} {
		p := newNamePanel(t)
		if tt.set != nil {
			p.set(tt.set)
		}
		for name, verdict := range tt.verdicts {
			p.verdicts[name] = verdict
		}
		question := p.rename("new.example")
		wantText(t, what, question, append(tt.says, "shop.example gets the name new.example.")...)
		for _, not := range tt.not {
			if strings.Contains(question.text(), not) {
				t.Errorf("%s: it says %q: %s", what, not, question.text())
			}
		}
	}
}

// A redirect of the site to one of its own names leads away once it does not have that any more.
func TestRedirectsToANameThatGoes(t *testing.T) {
	const line = "Your redirects to a name that goes: "
	p := newNamePanel(t)
	p.set(func(spec *api.SiteSpec) {
		spec.Access.Redirects = []api.Redirect{{From: "/a", To: "https://Shop.example/b", Code: 301}, {From: "/c", To: "/d", Code: 301}, {From: "/e", To: "https://www.shop.example:443/", Code: 302}, {From: "/f", To: "https://else.example/", Code: 301}}
	})
	if text := p.rename("new.example").text(); strings.Contains(text, line) {
		t.Errorf("with the redirect of the old name: %s", text)
	}
	question := p.rename("new.example", "redirect", "-")
	wantText(t, "without it", question, line+"/a and /e.")
	p.confirm(p.rename("new.example"))
	p.finish(store.JobSucceeded, "")
	res := p.post(p.path()+"/name/remove", "version", fmt.Sprint(p.latest(p.site.ID).Version()), "former", "shop.example")
	wantText(t, "an earlier name goes", res, line+"/a.")
}

// The DNS can say something else when the question is confirmed. The job never brings what nobody has read.
func TestTheJobHasTheNamesOfTheQuestion(t *testing.T) {
	const www = "www.new.example"
	for _, first := range []string{api.NameNowhere, api.NameHere} {
		p := newNamePanel(t)
		then := map[string]string{api.NameNowhere: api.NameHere, api.NameHere: api.NameNowhere}[first]
		p.verdicts[www] = api.NameVerdict{State: first}
		question := p.rename("new.example")
		p.verdicts[www] = api.NameVerdict{State: then}
		jobs := p.jobs()
		if again := p.confirm(question); again.StatusCode != 409 || p.jobs() != jobs || strings.Contains(again.text(), "With www:") != (then == api.NameHere) {
			t.Errorf("%s, then %s: %d %s", first, then, again.StatusCode, again.text())
		}
		// And in the middle of the request, after the question was made once more.
		p = newNamePanel(t)
		p.verdicts[www] = api.NameVerdict{State: first}
		question = p.rename("new.example")
		p.after = func(name string) {
			if name == "new.example" {
				p.verdicts[www] = api.NameVerdict{State: then}
			}
		}
		if res := p.confirm(question); res.StatusCode != 303 {
			t.Fatalf("%s: %d %s", first, res.StatusCode, res.text())
		}
		p.wantNames(first, "new.example", map[string]string{api.NameNowhere: "", api.NameHere: www}[first], "shop.example www.shop.example")
	}
}

// Without an order for a certificate, nobody looks again where the name leads.
func TestANameOfWhichNothingIsKnown(t *testing.T) {
	for what, set := range map[string]func(*api.SiteSpec){
		"self-signed": func(spec *api.SiteSpec) { spec.TLS.Mode = api.TLSSelfSigned }, "its own certificate": func(spec *api.SiteSpec) { spec.TLS.Mode = api.TLSCustom },
		"turned off": func(spec *api.SiteSpec) { spec.Enabled = false },
	} {
		p := newNamePanel(t)
		p.set(set)
		p.silent = true
		if res := p.rename("new.example"); res.StatusCode != 422 || !strings.Contains(res.text(), "It cannot be found out right now whether new.example leads to this server. Nothing was changed.") {
			t.Errorf("%s: %d %s", what, res.StatusCode, res.text())
		}
	}
}

// As long as it is not certain what the server calls the site, or whether it has it, there is no other name to be had.
func TestNoNameBeforeTheLastJobIsDone(t *testing.T) {
	const says = "First finish the last change of the site with Try again above."
	refuses := func(what string, p *panel, site store.Site) {
		t.Helper()
		path := sitePath(site)
		page := p.get(path + "/settings")
		wantText(t, what, page, says, "Try again")
		if strings.Contains(page.body, `action="`+path+`/name"`) {
			t.Errorf("%s: the form is there", what)
		}
		jobs := p.jobs()
		for _, name := range []string{"third.example", site.Spec.Name().String()} {
			if res := p.post(path+"/name", "version", fmt.Sprint(site.Version()), "name", name); res.StatusCode != 409 || !strings.Contains(res.text(), says) || p.jobs() != jobs {
				t.Errorf("%s: %s: %d %s", what, name, res.StatusCode, res.text())
			}
		}
	}
	for what, end := range map[string]func(p *namePanel){
		"cut off": func(p *namePanel) { p.finish(store.JobInterrupted, "") },
		"in force": func(p *namePanel) {
			p.failInForce()
		},
	} {
		p := newNamePanel(t)
		p.confirm(p.rename("new.example"))
		end(p)
		refuses(what, p.panel, p.latest(p.site.ID))
	}
	p := newServerPanel(t).panel
	p.createSite("domain", "a.example")
	sites, err := p.Store.Sites(t.Context())
	if err != nil || len(sites) != 1 {
		t.Fatal(sites, err)
	}
	p.finish(store.JobInterrupted, "")
	refuses("created", p, p.latest(sites[0].ID))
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
