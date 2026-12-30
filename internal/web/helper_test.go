package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/rpc/rpctest"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	goodPassword = "correct horse battery"
	clientIP     = "192.0.2.1" // where httptest requests come from
)

// syncBuffer is a log that may be read while it is written.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// testVersion is the version of the program in these tests.
const testVersion = "98.76.54"

// panel is a server with one browser. Its clock only moves by hand.
type panel struct {
	*server
	t        *testing.T
	time     time.Time
	log      *syncBuffer
	failures *syncBuffer

	path  string // of the database
	mu    sync.Mutex
	agent rpctest.Handler // nil answers everything with null

	cookie *http.Cookie // the browser's session
	host   string       // at which the browser has the panel open, example.com if it is empty

	login, password string
	totp            auth.TOTP
	recovery        []string
}

// emptyDatabase is a database to which all migrations are applied. That takes longer than most tests, above all with the
// race detector, so it is done once and every panel begins with a copy. The migrations are tested in internal/store.
var emptyDatabase = sync.OnceValues(func() (content []byte, err error) {
	dir, err := os.MkdirTemp("", "simple-panel-web")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	path := filepath.Join(dir, "panel.db")
	db, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	// The last one that closes the database moves everything from the file next to it into this one.
	if err := db.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

func newPanel(t *testing.T) *panel {
	t.Helper()
	path := filepath.Join(t.TempDir(), "panel.db")
	content, err := emptyDatabase()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p := &panel{t: t, path: path, time: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), log: &syncBuffer{}, failures: &syncBuffer{}}
	agent := rpc.NewClient(rpctest.Start(t, func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		p.mu.Lock()
		h := p.agent
		p.mu.Unlock()
		var answer any
		var err error
		if h != nil {
			answer, err = h(op, req, progress)
		}
		if op == api.OpSiteList && answer == nil && err == nil {
			return p.siteList(req), nil
		}
		return answer, err
	}))
	p.server = newServer(Deps{
		Store:        db,
		Auth:         auth.NewWeak(db, func() time.Time { return p.time }, rand.Reader),
		Agent:        agent,
		Queue:        jobs.New(db, agent),
		Log:          slog.New(slog.NewTextHandler(p.log, nil)),
		FailedLogins: p.failures,
		Version:      testVersion,
	})
	// A busy computer can take longer to answer than people wait for a page. TestHowLongAPageWaits has the real time.
	p.agentTimeout, p.overviewLimits = time.Minute, map[string]time.Duration{}
	return p
}

// speaks has the panel offer only these languages. Whatever a browser wants, it gets the first if that is not among them.
func (p *panel) speaks(languages ...*texts.Language) {
	p.languages = nil
	pages := loadPages(p.static) // not those of all other tests
	for _, l := range languages {
		p.languages = append(p.languages, offer{l.About, sync.OnceValue(func() *spoken { return newSpoken(l, pages, p.Log) })})
	}
}

func (p *panel) setAgent(h rpctest.Handler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.agent = h
}

// siteState is what an agent without any trouble says about a site: the server has those that
// the panel knows. req is the request.
func (p *panel) siteState(req json.RawMessage) api.SiteState {
	var ref api.SiteRef
	if err := json.Unmarshal(req, &ref); err != nil {
		p.t.Error(err)
	}
	sites, err := p.Store.Sites(context.Background())
	if err != nil {
		p.t.Error(err)
	}
	return api.SiteState{Exists: slices.ContainsFunc(sites, func(site store.Site) bool { return site.Spec.Domain == ref.Domain })}
}

// siteList is what an agent without any trouble says about all sites: the server has those that were created, with the
// settings of the panel. A test about anything else answers itself.
func (p *panel) siteList(req json.RawMessage) api.SiteList {
	var query api.SiteListQuery
	if err := json.Unmarshal(req, &query); err != nil {
		p.t.Error(err)
	}
	sites, err := p.Store.Sites(context.Background())
	if err != nil && p.t.Context().Err() == nil { // otherwise the test is over, and nobody waits for this
		p.t.Error(err)
	}
	list := api.SiteList{Sites: []api.SiteRecord{}}
	for _, site := range sites {
		if !site.Creating() && !site.Restored() && !slices.Contains(query.Except, site.Spec.Domain) {
			list.Sites = append(list.Sites, api.SiteRecord{Spec: site.Spec})
		}
	}
	return list
}

// hasNoSites makes the agent say that the server has none of the sites, as after a creation that has failed.
func (p *panel) hasNoSites() {
	p.mu.Lock()
	answer := p.agent
	p.mu.Unlock()
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		if op == api.OpSiteCheck {
			return api.SiteCheck{Sites: []api.CheckedSite{}}, nil
		}
		return answer(op, req, progress)
	})
}

// isQuestion reports whether a page asks for a code and repeats what was sent.
func (r response) isQuestion() bool {
	return r.StatusCode == http.StatusOK && r.inputs().Has(readField)
}

// confirm answers the question of a page with a new code.
func (p *panel) confirm(question response) response {
	p.t.Helper()
	if !question.isQuestion() {
		p.t.Fatalf("no question: %d %s", question.StatusCode, question.text())
	}
	var action string
	for n := range question.nodes() {
		if n.Data == "form" && attr(n, "action") != "/logout" {
			action = attr(n, "action")
		}
	}
	form := question.form(action)
	form.Set(codeField, p.code())
	return p.submit(action, form)
}

// confirmed is change for a form that leads to a question, which it answers.
func (p *panel) confirmed(page response, path string, fields ...string) response {
	p.t.Helper()
	return p.confirm(p.change(page, path, fields...))
}

// code returns a code that has not been used yet.
//
// Once in a million times, the next step has the same one. The panel then takes it for the code of that step, and would
// refuse it there: with thousands of logins, a run of the tests would fail now and then.
func (p *panel) code() string {
	const step = 30 * time.Second
	for p.time = p.time.Add(step); p.totp.Code(p.time) == p.totp.Code(p.time.Add(step)); {
		p.time = p.time.Add(step)
	}
	return p.totp.Code(p.time)
}

func TestACodeThatTwoStepsShare(t *testing.T) {
	p := newPanel(t)
	p.totp = auth.TOTP{Secret: binary.BigEndian.AppendUint64(make([]byte, 12), 526005)} // found by trying
	if first := p.time.Add(30 * time.Second); p.totp.Code(first) != p.totp.Code(first.Add(30*time.Second)) {
		t.Fatal("this secret has no such steps at the time of a new panel")
	}
	step := int64(0)
	for range 3 {
		code := p.code()
		var ok bool
		if step, ok = p.totp.Verify(code, p.time, step); !ok {
			t.Fatalf("the code of %s is refused", p.time)
		}
	}
}

// deletion asks for the deletion of a site, and returns the page with the question.
func (p *panel) deletion(site store.Site) response {
	p.t.Helper()
	path := fmt.Sprintf("/sites/%d", site.ID)
	return p.change(p.get(path+"/settings"), path+"/delete", "confirm_domain", site.Spec.Domain.String())
}

// overviewRow returns what the overview of a site says about a tab, or "" if it has no row for it.
func (p *panel) overviewRow(site store.Site, tab string) string {
	p.t.Helper()
	for n := range p.get(fmt.Sprintf("/sites/%d/server", site.ID)).nodes() {
		if n.Data != "li" {
			continue
		}
		var words strings.Builder
		for child := range n.Descendants() {
			if child.Type == html.TextNode {
				words.WriteString(child.Data + " ")
			}
		}
		if row, ok := strings.CutPrefix(strings.TrimSpace(spaces.ReplaceAllString(words.String(), " ")), tab+" "); ok {
			return row
		}
	}
	return ""
}

// wantRow looks for words in what the overview of a site says about a tab.
func (p *panel) wantRow(site store.Site, tab string, want ...string) {
	p.t.Helper()
	row := p.overviewRow(site, tab)
	for _, words := range want {
		if !strings.Contains(row, words) {
			p.t.Errorf("the overview says about %s: %q, without %q", tab, row, words)
		}
	}
}

// setupLink returns the path of a setup link, for a new account if login is "".
func (p *panel) setupLink(login string) string {
	p.t.Helper()
	token, err := p.Auth.CreateSetupToken(p.t.Context(), login)
	if err != nil {
		p.t.Fatal(err)
	}
	return "/setup/" + token
}

// account creates an account without the browser.
func (p *panel) account(login string) {
	p.t.Helper()
	token, err := p.Auth.CreateAccountToken(p.t.Context(), login)
	if err != nil {
		p.t.Fatal(err)
	}
	pending, err := p.Auth.PendingSetup(p.t.Context(), token)
	if err != nil {
		p.t.Fatal(err)
	}
	p.login, p.password, p.totp = login, goodPassword, pending.TOTP
	p.recovery, _, err = p.Auth.RedeemSetupToken(p.t.Context(), token, login, goodPassword, p.code())
	if err != nil {
		p.t.Fatal(err)
	}
}

// signedIn returns a panel whose browser is logged in as admin.
func signedIn(t *testing.T) *panel {
	t.Helper()
	p := newPanel(t)
	p.account("admin")
	res := p.post("/login", "login", "admin", "password", goodPassword, "code", p.code())
	if res.StatusCode != http.StatusSeeOther || p.cookie == nil {
		t.Fatalf("login: %d\n%s", res.StatusCode, res.body)
	}
	return p
}

// signIn logs the browser in again.
func (p *panel) signIn() {
	p.t.Helper()
	p.cookie = nil
	if res := p.post("/login", "login", p.login, "password", p.password, "code", p.code()); p.cookie == nil {
		p.t.Fatalf("login: %d\n%s", res.StatusCode, res.body)
	}
}

type response struct {
	*http.Response
	body string
}

func (p *panel) get(path string, header ...string) response {
	p.t.Helper()
	return p.do("GET", path, nil, header...)
}

// post sends a form as the browser would from a page of the panel.
func (p *panel) post(path string, fields ...string) response {
	p.t.Helper()
	form := url.Values{}
	for pair := range slices.Chunk(fields, 2) {
		form.Add(pair[0], pair[1])
	}
	return p.submit(path, form)
}

func (p *panel) submit(path string, form url.Values) response {
	p.t.Helper()
	return p.do("POST", path, form, "Sec-Fetch-Site", "same-origin")
}

func (p *panel) do(method, path string, form url.Values, header ...string) response {
	p.t.Helper()
	r := httptest.NewRequestWithContext(p.t.Context(), method, path, strings.NewReader(form.Encode()))
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for pair := range slices.Chunk(header, 2) {
		r.Header.Add(pair[0], pair[1])
	}
	return p.send(r)
}

// send sends a request with the browser's cookie and keeps the one it gets.
func (p *panel) send(r *http.Request) response {
	p.t.Helper()
	if p.cookie != nil {
		r.AddCookie(p.cookie)
	}
	if p.host != "" {
		r.Host = p.host
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	res := response{Response: w.Result()}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	res.body = string(body)
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		if words := englishAsked(res); words != "" {
			p.t.Errorf("%s %s: in English in a question: %s", r.Method, r.URL, words)
		}
		for n := range res.nodes() { // each point of a question has a title, whatever has found it
			if n.Data == "li" && attr(n.Parent, "class") == "question" && !beginsBold(n) {
				p.t.Errorf("%s %s: a point of the question has no title: %s", r.Method, r.URL, textOf(n))
			}
		}
		for n := range res.nodes() {
			if fields := formFields(n); (fields[confirmPasskeyField] || fields[readField] || fields[codeField]) && !fields[languageField] {
				p.t.Errorf("%s %s: the form to %s takes an answer and does not say its language", r.Method, r.URL, attr(n, "action"))
			}
		}
		if problem := notAsSigned(res); problem != "" {
			p.t.Errorf("%s %s: %s", r.Method, r.URL, problem)
		}
		for _, problem := range wrongIDs(res) {
			p.t.Errorf("%s %s: %s", r.Method, r.URL, problem)
		}
	}
	for _, c := range res.Cookies() {
		if c.Name != auth.ExpiredCookie().Name {
			continue // see loadAgain
		}
		p.cookie = c
		if c.MaxAge < 0 {
			p.cookie = nil
		}
	}
	return res
}

// formFields returns the names of the fields of a form, and nothing for any other element.
func formFields(form *html.Node) map[string]bool {
	fields := map[string]bool{}
	if form.Data == "form" {
		for n := range form.Descendants() {
			fields[attr(n, "name")] = true
		}
	}
	return fields
}

// beginsBold reports whether the first words of an element are bold, also if they are marked as English.
func beginsBold(n *html.Node) bool {
	for n = n.FirstChild; n != nil && n.Data == "span"; n = n.FirstChild {
	}
	return n != nil && n.Data == "strong"
}

// notAsSigned compares the words of a question on a page with those that are hashed and signed, of which its form has the hash:
// each sign counts. Every question that any test sees goes through this.
func notAsSigned(res response) string {
	for form := range res.nodes() {
		if form.Data != "form" {
			continue
		}
		read, lines, inForm := "", askedOn(form), false
		for n := range form.Descendants() {
			inForm = inForm || has(n, "data-question") // which leaves out the first line: the form says that itself
			if attr(n, "name") == readField {
				read = attr(n, "value")
			}
		}
		tag := read[:max(strings.LastIndex(read, "-"), 0)]
		if len(lines) == 0 || inForm {
			continue
		}
		if want := fmt.Sprintf("%s-%x", tag, sha256.Sum256([]byte(strings.Join(lines, "\n")))); read != want {
			return fmt.Sprintf("the question that is shown is not the one that is signed: %q", lines)
		}
	}
	return ""
}

// askedOn returns the lines and points of a question as they stand on a page.
func askedOn(within *html.Node) (lines []string) {
	for n := range within.Descendants() {
		point := n.Data == "li" && attr(n.Parent, "class") == "question"
		if !point && (n.Data != "p" || attr(n, "class") != "question") {
			continue
		}
		var words strings.Builder
		if point {
			words.WriteString("- ")
		}
		var write func(within *html.Node)
		write = func(within *html.Node) {
			for one := range within.ChildNodes() {
				switch {
				case one.Type == html.TextNode:
					words.WriteString(one.Data)
				case one.Data == "bdi" || attr(one, "lang") == "en": // for which there are signs in what is signed
					words.WriteString(map[bool]string{true: "\u2068", false: "\u2066"}[one.Data == "bdi"])
					write(one)
					words.WriteString("\u2069")
				default:
					write(one)
				}
			}
		}
		write(n)
		lines = append(lines, words.String())
	}
	return lines
}

// wrongIDs looks at a page or a part of one: an ID must be there once, because a script and
// a label only find the first one, and what names an ID needs an element that has it. Every
// page that any test loads goes through this.
func wrongIDs(res response) (problems []string) {
	ids := map[string]bool{}
	for n := range res.nodes() {
		if id := attr(n, "id"); id != "" {
			if ids[id] {
				problems = append(problems, fmt.Sprintf("the ID %q is there twice", id))
			}
			ids[id] = true
		}
	}
	if !strings.Contains(res.body, "<html") {
		return problems // the rest of the page may have what it names
	}
	for n := range res.nodes() {
		for _, a := range n.Attr {
			var names []string
			switch a.Key {
			case "for", "form", "list", "data-copy", "aria-labelledby", "aria-describedby", "aria-controls", "aria-owns", "aria-details", "aria-errormessage", "aria-activedescendant":
				names = strings.Fields(a.Val)
			case "href", "hx-target", "hx-include", "hx-indicator", "hx-select", "hx-disabled-elt", "hx-sync":
				for part := range strings.SplitSeq(a.Val, ",") {
					if name, ok := strings.CutPrefix(strings.TrimSpace(part), "#"); ok {
						name, _, _ = strings.Cut(name, ":")
						names = append(names, name)
					}
				}
			}
			for _, name := range names {
				if !ids[name] {
					problems = append(problems, fmt.Sprintf("<%s %s=%q> leads to nothing", n.Data, a.Key, a.Val))
				}
			}
		}
	}
	return problems
}

func (r response) redirectsTo(path string) bool {
	return r.StatusCode == http.StatusSeeOther && r.Header.Get("Location") == path
}

// says reports whether an answer leads to a page that says what was done, see sayOnce.
func (r response) says(path string) bool {
	number, ok := strings.CutPrefix(r.Header.Get("Location"), path+"?"+saidField+"=")
	return r.StatusCode == http.StatusSeeOther && ok && len(number) >= 20
}

// told loads a page as if something had just been done.
func (p *panel) told(path string, note texts.Text) response {
	p.t.Helper()
	return p.get(p.said.add(p.session().ID(), path, note, p.now()))
}

var spaces = regexp.MustCompile(`\s+`)

// text returns what a reader of the page sees.
func (r response) text() string {
	var b strings.Builder
	for n := range r.nodes() {
		if n.Type == html.TextNode {
			b.WriteString(n.Data + " ")
		}
	}
	return strings.TrimSpace(spaces.ReplaceAllString(b.String(), " "))
}

// hasText reports whether a page has a text of a report. A point in time is an element of its own there, so spaces do not count.
func (r response) hasText(text string) bool {
	return strings.Contains(spaces.ReplaceAllString(r.text(), ""), spaces.ReplaceAllString(text, ""))
}

func (r response) nodes() func(yield func(*html.Node) bool) {
	doc, err := html.Parse(strings.NewReader(r.body))
	if err != nil {
		panic(err)
	}
	return doc.Descendants()
}

// inputs returns the values of the named fields of a page.
func (r response) inputs() url.Values {
	values := url.Values{}
	for n := range r.nodes() {
		if n.Type == html.ElementNode && n.Data == "input" {
			values.Add(attr(n, "name"), attr(n, "value"))
		}
	}
	return values
}

// form returns what a browser without JavaScript would send for the form with
// this action.
func (r response) form(action string) url.Values {
	values := url.Values{}
	found := false
	for f := range r.nodes() {
		if f.Data != "form" || attr(f, "action") != action {
			continue
		}
		found = true
		for n := range f.Descendants() {
			name := attr(n, "name")
			if n.Type != html.ElementNode || name == "" || isDisabled(n) {
				continue
			}
			switch n.Data {
			case "input":
				if kind := attr(n, "type"); (kind != "radio" && kind != "checkbox") || has(n, "checked") {
					values.Add(name, attr(n, "value"))
				}
			case "textarea":
				if n.FirstChild == nil {
					values.Add(name, "")
				} else {
					values.Add(name, n.FirstChild.Data)
				}
			case "select":
				for option := range n.Descendants() {
					if has(option, "selected") {
						values.Add(name, attr(option, "value"))
					}
				}
			}
		}
	}
	if !found {
		panic("no form for " + action + ": " + r.body)
	}
	return values
}

// forms returns those whose action ends in this.
func (r response) forms(action string) func(yield func(*html.Node) bool) {
	return func(yield func(*html.Node) bool) {
		for n := range r.nodes() {
			if n.Data == "form" && strings.HasSuffix(attr(n, "action"), action) && !yield(n) {
				return
			}
		}
	}
}

func isDisabled(n *html.Node) bool {
	for ; n != nil; n = n.Parent {
		if has(n, "disabled") {
			return true
		}
	}
	return false
}

func has(n *html.Node, name string) bool {
	return slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == name })
}

// errorAt returns the error shown at a field.
func (r response) errorAt(field string) string {
	for n := range r.nodes() {
		if attr(n, "id") == field+"-error" {
			return strings.TrimSpace(n.FirstChild.Data)
		}
	}
	return ""
}

func attr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

// audited returns the audit log as "actor action target addr result" lines, the
// oldest first, without how jobs have ended.
func (p *panel) audited() []string {
	p.t.Helper()
	return slices.DeleteFunc(p.allAudited(), jobOutcome.MatchString)
}

var jobOutcome = regexp.MustCompile(` \|  \| job [0-9]+ [a-z]+$`)

func (p *panel) allAudited() []string {
	p.t.Helper()
	entries, err := p.Store.ListAudit(context.Background(), 0, 1000)
	if err != nil {
		p.t.Fatal(err)
	}
	var lines []string
	for _, e := range slices.Backward(entries) {
		lines = append(lines, strings.Join([]string{e.Actor, e.Action, e.Target, e.Addr, e.Result}, " | "))
	}
	return lines
}

// wantAudit checks the last entry of the audit log.
func (p *panel) wantAudit(want string) {
	p.t.Helper()
	lines := p.audited()
	if len(lines) == 0 || lines[len(lines)-1] != want {
		p.t.Errorf("audit log %q, want %q at the end", lines, want)
	}
}

// createJob adds a job. Nothing runs it.
func (p *panel) createJob(title string) int64 {
	p.t.Helper()
	id, err := p.Queue.Enqueue(p.t.Context(), "test.op", nil, store.Title(title), 0)
	if err != nil {
		p.t.Fatal(err)
	}
	return id
}

// session returns the session of the browser.
func (p *panel) session() *auth.Session {
	p.t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(p.cookie)
	s, err := p.Auth.SessionFromRequest(r)
	if err != nil {
		p.t.Fatal(err)
	}
	return s
}

func contextWithLocalAddr(ctx context.Context, addr net.Addr) context.Context {
	return context.WithValue(ctx, http.LocalAddrContextKey, addr)
}

// secretOf returns the TOTP secret that a setup page shows as text.
func secretOf(t *testing.T, page response) auth.TOTP {
	t.Helper()
	for n := range page.nodes() {
		if attr(n, "id") == "secret" {
			text := strings.ReplaceAll(n.FirstChild.Data, " ", "")
			secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(text)
			if err != nil {
				t.Fatal(err)
			}
			return auth.TOTP{Secret: secret}
		}
	}
	t.Fatalf("no secret on the page: %s", page.text())
	return auth.TOTP{}
}

// setup fills in a setup page and returns the answer.
func (p *panel) setup(link, login string) response {
	p.t.Helper()
	p.totp = secretOf(p.t, p.get(link))
	return p.post(link, "login", login, "password", goodPassword, "password2", goodPassword, "code", p.code())
}

// startOldest marks the oldest job that waits as running.
func (p *panel) startOldest() (store.Job, error) {
	jobs, err := p.Store.UnfinishedJobs(p.t.Context())
	if err != nil {
		return store.Job{}, err
	}
	for _, job := range jobs {
		if job.Status == store.JobQueued {
			return p.Store.StartJob(p.t.Context(), job.ID, p.time)
		}
	}
	return store.Job{}, store.ErrNotFound
}

// wordsOf writes texts as the report does.
func wordsOf(all []texts.Text) (words []string) {
	for _, text := range all {
		words = append(words, texts.InEnglish(text))
	}
	return words
}

// inQuestion writes texts in English as a line of a question.
func inQuestion(sentences ...texts.Text) string {
	if says := texts.Sentences(sentences...); says != nil {
		return texts.InEnglish(says)
	}
	return ""
}

func networkInShort(spec api.NetworkSpec) string { return inQuestion(networkSettings(spec)) }

func inEnglish(list []texts.Text) string {
	words := make([]string, len(list))
	for i, one := range list {
		words[i] = texts.InEnglish(one)
	}
	return strings.Join(words, "|")
}
