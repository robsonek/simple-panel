package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const secretKey = "MIIEvSECRETSECRETSECRET"

// tlsPanel is a sitesPanel whose agent knows about certificates.
type tlsPanel struct {
	checkErr error // what the agent says about a certificate before the upload
	*panel
	state    api.TLSState
	stateErr error
	answer   api.TLSUploaded // to an upload
	refusal  error           // the same
	during   func()          // is called while the agent handles an upload
	uploads  []api.TLSUpload
}

func newTLSPanel(t *testing.T) *tlsPanel {
	t.Helper()
	p := &tlsPanel{panel: sitesPanel(t)}
	p.now = func() time.Time { return p.time }
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: nil}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpTLSStatus:
			return p.state, p.stateErr
		case api.OpTLSCheck:
			return p.answer, p.checkErr
		case api.OpTLSUpload:
			var up api.TLSUpload
			if err := json.Unmarshal(req, &up); err != nil {
				return nil, err
			}
			p.uploads = append(p.uploads, up)
			if p.during != nil {
				p.during()
			}
			return p.answer, p.refusal
		}
		return nil, nil
	})
	return p
}

func (p *tlsPanel) certificate(source string, valid time.Duration, names ...string) *api.Certificate {
	return &api.Certificate{Source: source, Names: names, Issuer: "Test Issuer", NotBefore: p.time.Add(-time.Hour), NotAfter: p.time.Add(valid), Fingerprint: "AB:CD:EF"}
}

// staticSite creates a site that needs no PHP.
func (p *tlsPanel) staticSite(name string) store.Site {
	return p.activeSite(name, "kind", "static")
}

func TestNewSitesGetLetsEncrypt(t *testing.T) {
	p := newTLSPanel(t)
	wantText(t, "form", p.get("/sites/new"), "and one from Let's Encrypt by itself as soon as")
	site := p.staticSite("a.example")
	if site.Spec.TLS.Mode != api.TLSLetsEncrypt {
		t.Errorf("mode %q", site.Spec.TLS.Mode)
	}
	// The settings leave it alone.
	form := p.get(sitePath(site) + "/settings").form(sitePath(site) + "/settings")
	if res := p.submit(sitePath(site)+"/settings", form); res.StatusCode != 303 {
		t.Fatalf("%d %s", res.StatusCode, res.text())
	}
	if mode := p.site().Spec.TLS.Mode; mode != api.TLSLetsEncrypt {
		t.Errorf("after a change of settings: %q", mode)
	}
}

func TestCertificateTabTellsTheState(t *testing.T) {
	const day = 24 * time.Hour
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	covered := []api.TLSName{{Name: "a.example", Covered: true}, {Name: "www.a.example", Covered: true}}
	for name, tt := range map[string]struct {
		state api.TLSState
		want  []string
		not   string
	}{
		"trusted": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSLetsEncrypt, 80*day, "a.example", "www.a.example"), Redirect: true, Names: covered},
			[]string{"Valid The certificate from Let's Encrypt covers all names of the site and is valid until 13 Mar 2027, 10:01 UTC . It is to be renewed by itself about a month before.", "Names a.example, www.a.example", "Visitors who use http are sent to https.", "Test Issuer", "AB:CD:EF", "13 Mar 2027"}, "Delete",
		},
		"wrong DNS": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Checked: p.time, Names: []api.TLSName{
				{Name: "a.example", Problem: "a.example points to 203.0.113.5, this server is 198.51.100.7", Advice: "Change the A record."}, {Name: "www.a.example", Warning: "www.a.example is behind Cloudflare"}}},
			[]string{"No certificate from Let's Encrypt yet", "a.example points to 203.0.113.5, this server is 198.51.100.7", "Change the A record.", "www.a.example is behind Cloudflare", "23 Dec 2026, 10:0", "every 15 minutes"}, "Valid The",
		},
		"failed order": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Checked: p.time, Error: "Let's Encrypt could not connect.", Next: p.time.Add(2 * time.Hour), Names: []api.TLSName{{Name: "a.example"}}},
			[]string{"The last order failed.", "Let's Encrypt could not connect.", "23 Dec 2026, 12:0"}, "Valid The",
		},
		"incomplete": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSLetsEncrypt, 80*day, "a.example"), Names: []api.TLSName{covered[0], {Name: "www.a.example", Problem: "www.a.example has no DNS record", Advice: "Create one."}}},
			[]string{"Incomplete", "www.a.example has no DNS record", "Visitors can use both http and https"}, "are sent to",
		},
		"never checked": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Names: []api.TLSName{{Name: "a.example"}}},
			[]string{"not checked yet"}, "Valid The",
		},
		"expired": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSLetsEncrypt, -day, "a.example"), Names: covered},
			[]string{"Expired", "expired on 22 Dec 2026"}, "Valid The",
		},
		"own": {
			api.TLSState{Mode: api.TLSCustom, Certificate: p.certificate(api.TLSCustom, 80*day, "a.example"), Redirect: true, Names: covered},
			[]string{"Valid Your certificate covers all names of the site", "Nobody renews it but you", "13 Mar 2027"}, "Check and order now",
		},
		"own, soon over": {
			api.TLSState{Mode: api.TLSCustom, Certificate: p.certificate(api.TLSCustom, 5*day, "a.example"), Warnings: []string{"The certificate is not for www.a.example"}, Names: covered[:1]},
			[]string{"Incomplete The certificate is not for www.a.example", "expires on 28 Dec 2026"}, "Check and order now",
		},
		"self-signed by choice": {
			api.TLSState{Mode: api.TLSSelfSigned, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Names: covered},
			[]string{"Self-signed", "browsers warn"}, "Check and order now",
		},
		"not there": {api.TLSState{}, []string{"Not known The site does not exist on the server"}, "Valid The"},
	} {
		p.state = tt.state
		res := p.get(sitePath(site) + "/tls")
		wantText(t, name, res, tt.want...)
		if strings.Contains(res.text(), tt.not) {
			t.Errorf("%s: %q has %q", name, res.text(), tt.not)
		}
	}
	p.stateErr = errors.New("gone")
	wantText(t, "no agent", p.get(sitePath(site)+"/tls"), "Not known", "cannot reach its agent")
	p.wantRow(site, "Certificate", "Not known", "cannot reach its agent")
}

func TestCheckAndOrderNow(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	p.state = api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSSelfSigned, time.Hour, "a.example"), Names: []api.TLSName{{Name: "a.example"}}}
	action := sitePath(site) + "/tls/issue"
	res := p.submit(action, p.get(sitePath(site)+"/tls").form(action))
	jobs, _ := p.Store.RecentJobs(t.Context(), 1)
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", jobs[0].ID)) || jobs[0].Op != api.OpTLSIssue || string(jobs[0].Payload) != `{"Domain":"a.example"}` {
		t.Fatalf("%d %s, %+v", res.StatusCode, res.Header.Get("Location"), jobs[0])
	}
	p.wantAudit(fmt.Sprintf("admin | tls.issue | Check the certificate of a.example | 192.0.2.1 | queued as job %d", jobs[0].ID))
	// Once more in another tab, while that one waits.
	before := p.jobs()
	if again := p.post(action); !again.redirectsTo(fmt.Sprintf("/jobs/%d", jobs[0].ID)) || p.jobs() != before {
		t.Errorf("a second click: %d %s, %d jobs and not %d", again.StatusCode, again.Header.Get("Location"), p.jobs(), before)
	}
	// It is no change of the site, whatever comes of it.
	p.finish(store.JobFailed, "a.example points to 203.0.113.5, this server is 198.51.100.7")
	if site := p.site(); site.Status() != store.SiteActive {
		t.Errorf("status %s", site.Status())
	}
	page := p.get(res.Header.Get("Location"))
	wantText(t, "job", page, "a.example points to 203.0.113.5", "Go to the tab Certificate of a.example")
	if !strings.Contains(page.body, `href="`+sitePath(site)+`/tls"`) {
		t.Error("no link to the tab")
	}
	if again := p.post(action); again.redirectsTo(fmt.Sprintf("/jobs/%d", jobs[0].ID)) || p.jobs() != before+1 {
		t.Errorf("after its end: %s, %d jobs", again.Header.Get("Location"), p.jobs())
	}
}

// Two clicks that overlap are one order: each that fails counts at Let's Encrypt.
func TestOrdersAtTheSameMoment(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	action, before := sitePath(site)+"/tls/issue", p.jobs()
	begin, answers := make(chan struct{}), make(chan response, 12)
	for range cap(answers) {
		go func() {
			<-begin
			answers <- p.post(action)
		}()
	}
	close(begin)
	job := ""
	for range cap(answers) {
		res := <-answers
		if job == "" {
			job = res.Header.Get("Location")
		}
		if res.StatusCode != 303 || job == "" || res.Header.Get("Location") != job {
			t.Errorf("%d %q, and another one leads to %q", res.StatusCode, res.Header.Get("Location"), job)
		}
	}
	if n := p.jobs() - before; n != 1 {
		t.Errorf("%d orders", n)
	}
}

func TestChooseTheMode(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	page, action := sitePath(site)+"/tls", sitePath(site)+"/tls/mode"
	form := p.get(page).form(action)
	if form.Get("mode") != api.TLSLetsEncrypt {
		t.Errorf("selected %q", form.Get("mode"))
	}
	stale := p.get(page).form(action)

	// There is nothing uploaded that could be used.
	form.Set("mode", api.TLSCustom)
	if res := p.submit(action, form); res.StatusCode != 422 || !strings.Contains(res.errorAt("mode"), "Upload") {
		t.Errorf("custom without a certificate: %d %q", res.StatusCode, res.errorAt("mode"))
	}
	form.Set("mode", "x")
	if res := p.submit(action, form); res.StatusCode != 422 || res.errorAt("mode") == "" {
		t.Errorf("unknown mode: %d", res.StatusCode)
	}
	form.Set("mode", api.TLSSelfSigned)
	question := p.submit(action, form)
	wantText(t, "self-signed", question, "Browsers then warn about the certificate of a.example, and visitors who use http are not sent to https.", "enter a new code")
	if p.site().Spec.TLS.Mode != api.TLSLetsEncrypt {
		t.Error("changed without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 || p.site().Spec.TLS.Mode != api.TLSSelfSigned || p.site().Job.Title != "Use a self-signed certificate for a.example" {
		t.Errorf("self-signed: %d %+v", res.StatusCode, p.site().Job)
	}
	// While the job runs, and from an old page.
	if res := p.submit(action, p.withVersion(form)); res.StatusCode != 409 {
		t.Errorf("busy: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.submit(action, stale); res.StatusCode != 409 || !strings.Contains(res.text(), "changed meanwhile") || p.site().Spec.TLS.Mode != api.TLSSelfSigned {
		t.Errorf("stale: %d %s", res.StatusCode, res.text())
	}
	form = p.get(page).form(action)
	form.Set("mode", api.TLSCustom)
	p.state.Uploaded = p.certificate(api.TLSCustom, -time.Minute, "a.example")
	if res := p.submit(action, form); res.StatusCode != 422 || !strings.Contains(res.errorAt("mode"), "has expired") {
		t.Errorf("an expired one: %d %q", res.StatusCode, res.errorAt("mode"))
	}
	p.state.Uploaded = p.certificate(api.TLSCustom, time.Hour, "a.example")
	if res := p.submit(action, stale); res.StatusCode != 409 || strings.Contains(strings.Join(p.audited(), "\n"), "tls.use") {
		t.Errorf("nothing was changed: %d, audit log %q", res.StatusCode, p.audited())
	}
	question = p.submit(action, form)
	wantText(t, "custom", question, "a.example then uses the certificate that was uploaded last", "enter a new code")
	if p.site().Spec.TLS.Mode != api.TLSSelfSigned {
		t.Error("changed without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 || p.site().Spec.TLS.Mode != api.TLSCustom {
		t.Errorf("custom: %d", res.StatusCode)
	}
	if audit := strings.Join(p.audited(), "\n"); !strings.Contains(audit, "SHA-256 AB:CD:EF") {
		t.Errorf("audit log:\n%s", audit)
	}
	p.finish(store.JobSucceeded, "")
	// The server may have none from Let's Encrypt yet, and never get one.
	form = p.get(page).form(action)
	form.Set("mode", api.TLSLetsEncrypt)
	question = p.submit(action, form)
	wantText(t, "back to Let's Encrypt", question, "Until Let's Encrypt has given a certificate for a.example, browsers warn about the site", "enter a new code")
	if p.site().Spec.TLS.Mode != api.TLSCustom {
		t.Error("changed without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 || p.site().Spec.TLS.Mode != api.TLSLetsEncrypt {
		t.Errorf("back to Let's Encrypt: %d", res.StatusCode)
	}
}

func TestOnlyHTTPS(t *testing.T) {
	const idle = "Browsers are not told this now"
	p := newTLSPanel(t)
	p.state = api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSLetsEncrypt, 80*24*time.Hour, "a.example"), Redirect: true, Names: []api.TLSName{{Name: "a.example", Covered: true}}}
	site := p.staticSite("a.example")
	page, action := sitePath(site)+"/tls", sitePath(site)+"/tls/hsts"
	before := p.get(page)
	wantText(t, "beside the box", before, "remember that for 30 days after each visit, and nobody can take it back for them. Without a valid certificate, they then let nobody in.")
	stale := before.form(action)
	if site.Spec.TLS.HSTS || stale.Has("hsts") {
		t.Error("a new site has it")
	}
	form := before.form(action)
	form.Set("hsts", "on")
	if res := p.submit(action, form); res.StatusCode != 303 || !p.site().Spec.TLS.HSTS || p.site().Spec.TLS.Mode != api.TLSLetsEncrypt || p.site().Job.Title != "Have browsers open a.example only over https" {
		t.Errorf("on: %d %+v", res.StatusCode, p.site())
	}
	// While the job runs, and from an old page.
	if res := p.submit(action, p.withVersion(map[string][]string{})); res.StatusCode != 409 || res.form(action).Has("hsts") {
		t.Errorf("busy: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.submit(action, stale); res.StatusCode != 409 || !res.form(action).Has("hsts") || !p.site().Spec.TLS.HSTS {
		t.Errorf("stale: %d %s", res.StatusCode, res.text())
	}
	if now := p.get(page); !now.form(action).Has("hsts") || strings.Contains(now.text(), idle) {
		t.Errorf("on: %s", now.text())
	}
	p.state.Redirect = false
	wantText(t, "http does not lead to https", p.get(page), idle)
	question := p.submit(action, p.withVersion(map[string][]string{}))
	wantText(t, "to turn it off", question, "Browsers are no longer told to open a.example only over https, and those that know it already go on until their 30 days are over.", "enter a new code")
	if !p.site().Spec.TLS.HSTS || strings.Contains(question.text(), "all settings of a.example") {
		t.Errorf("without a code: %s", question.text())
	}
	if res := p.confirm(question); res.StatusCode != 303 || p.site().Spec.TLS.HSTS || p.site().Job.Title != "No longer have browsers open a.example only over https" {
		t.Errorf("off: %d %+v", res.StatusCode, p.site())
	}
	p.finish(store.JobSucceeded, "")
	if now := p.get(page); strings.Contains(now.text(), idle) {
		t.Errorf("off: %s", now.text())
	}
}

// A certificate that no browser trusts ends it as well. The way back, and the one that the site has already, take no code.
func TestACertificateThatEndsHSTSNeedsACode(t *testing.T) {
	const ends = "Browsers are no longer told to open a.example only over https"
	p := newNetworkPanel(t, "kind", "static")
	action := sitePath(p.site()) + "/tls/"
	change := func(form string, fields ...string) response {
		return p.post(action+form, append([]string{"version", p.version()}, fields...)...)
	}
	on := func() {
		t.Helper()
		if res := change("hsts", "hsts", "on"); res.StatusCode != 303 {
			t.Fatalf("to turn it on: %d %s", res.StatusCode, res.text())
		}
		p.done()
	}
	on()
	question := change("mode", "mode", api.TLSSelfSigned)
	wantText(t, "self-signed", question, "A browser that was told to open the site only over https lets nobody past the warning", "enter a new code")
	if p.site().Spec.TLS.Mode != api.TLSLetsEncrypt {
		t.Fatal("changed without a code")
	}
	if res := p.confirm(question); res.StatusCode != 303 || p.site().Spec.TLS != (api.TLSSpec{Mode: api.TLSSelfSigned, HSTS: true}) {
		t.Errorf("confirmed: %d %+v", res.StatusCode, p.site().Spec.TLS)
	}
	p.done()
	for _, mode := range []string{api.TLSSelfSigned, api.TLSLetsEncrypt} { // it has no effect before that, and can have one afterwards
		if res := change("mode", "mode", mode); res.StatusCode != 303 {
			t.Errorf("%s: %d %s", mode, res.StatusCode, res.text())
		}
		p.done()
	}

	// The server can have an uploaded one of which the panel has not heard, or not say what it has.
	for name, has := range map[string]func(){
		"another one on the server": func() { p.applied.TLS.Mode = api.TLSCustom },
		"not known":                 func() { p.fails[api.OpTLSStatus] = errors.New("no") },
	} {
		p.agentHas(has)
		for _, mode := range []string{api.TLSSelfSigned, api.TLSLetsEncrypt} {
			if res := change("mode", "mode", mode); res.StatusCode != 200 || !strings.Contains(res.text(), "enter a new code") {
				t.Errorf("%s, %s: %d %s", name, mode, res.StatusCode, res.text())
			}
		}
		p.agentHas(func() { p.applied.TLS.Mode = api.TLSLetsEncrypt; delete(p.fails, api.OpTLSStatus) })
	}

	// What else the form opens stands there as well.
	p.agentHas(func() { p.applied.Access = withPassword("eve") })
	wantText(t, "a password on the server", change("hsts"), ends, "This brings the server to all settings of a.example", "with the user name eve")
}

// withVersion is a form with the present version of the only site.
func (p *tlsPanel) withVersion(form map[string][]string) map[string][]string {
	form["version"] = []string{p.version()}
	return form
}

// upload sends a form for a certificate with a new code.
func (p *tlsPanel) upload(action string, form url.Values) response {
	p.t.Helper()
	form = maps.Clone(form)
	form.Set(codeField, p.code())
	return p.submit(action, form)
}

// Whoever has only the session must not make the site use a key that he knows.
func TestAnUploadNeedsACode(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	page, action := sitePath(site)+"/tls", sitePath(site)+"/tls/upload"
	form := p.get(page).form(action)
	unused := p.code()
	for _, field := range []string{"certificate", "key"} {
		form.Set("certificate", "CERTIFICATE")
		form.Set("key", secretKey)
		form.Set(field, " ")
		form.Set(codeField, unused)
		if res := p.submit(action, form); res.StatusCode != 422 || !strings.HasPrefix(res.errorAt(field), "Paste the") {
			t.Errorf("without the %s: %d %q", field, res.StatusCode, res.errorAt(field))
		}
	}
	form.Set("certificate", "CERTIFICATE")
	form.Set("key", secretKey)
	for code, want := range map[string]string{"": "Enter a new code", "123456": "Wrong code."} {
		form.Set(codeField, code)
		res := p.submit(action, form)
		if res.StatusCode != 422 || !strings.HasPrefix(res.errorAt(codeField), want) || res.errorAt("key") != "Paste the private key again." ||
			!strings.Contains(res.body, ">CERTIFICATE</textarea>") || strings.Contains(res.body, secretKey) {
			t.Errorf("code %q: %d %q %q", code, res.StatusCode, res.errorAt(codeField), res.errorAt("key"))
		}
	}
	if len(p.uploads) > 0 {
		t.Errorf("the agent got %d uploads", len(p.uploads))
	}
	p.answer = api.TLSUploaded{Certificate: *p.certificate(api.TLSCustom, 80*24*time.Hour, "a.example")}
	form.Set(codeField, unused)
	if res := p.submit(action, form); res.StatusCode != 303 || len(p.uploads) != 1 {
		t.Errorf("with a code: %d %s", res.StatusCode, res.text())
	}
}

// The script shows why, and does not send the form as well. So one click is one entry.
func TestARefusedCertificateIsRecordedOnce(t *testing.T) {
	p := newTLSPanel(t)
	action := sitePath(p.staticSite("a.example")) + "/tls/upload"
	form := p.get(strings.TrimSuffix(action, "/upload")).form(action)
	form.Set("certificate", "CERTIFICATE")
	form.Set("key", secretKey)
	p.answer = api.TLSUploaded{Field: "key", Refusal: "This key does not belong to the certificate."}
	res := p.begin(action, form)
	reasons := 0
	for n := range res.nodes() {
		if has(n, "data-reason") && n.FirstChild.Data == p.answer.Refusal {
			reasons++
		}
	}
	if res.StatusCode != 422 || reasons != 1 {
		t.Errorf("%d, the reason is there %d times: %s", res.StatusCode, reasons, res.text())
	}
	if n := strings.Count(strings.Join(p.audited(), "\n"), "| tls.upload | a.example | "+clientIP+" | refused"); n != 1 {
		t.Errorf("%d entries: %q", n, p.audited())
	}
}

func TestUploadCertificate(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	page, action := sitePath(site)+"/tls", sitePath(site)+"/tls/upload"
	form := p.get(page).form(action)
	stale := p.get(page).form(action)
	form.Set("certificate", "CERTIFICATE")
	form.Set("key", secretKey)

	// Refused: the errors are at the fields, and the key has to be entered again, but the code
	// is still good.
	p.answer = api.TLSUploaded{Field: "key", Refusal: "This key does not belong to the certificate."}
	unused := p.code()
	form.Set(codeField, unused)
	res := p.submit(action, form)
	for _, p.checkErr = range []error{rpc.Conflict("the last change of the site was interrupted, apply it again first"), errors.New("gone")} {
		if res := p.submit(action, form); res.StatusCode/100 == 3 || !strings.Contains(res.text(), "Your code was not used") || strings.Contains(res.body, secretKey) {
			t.Errorf("%v: %d %s", p.checkErr, res.StatusCode, res.text())
		}
	}
	p.checkErr = nil
	if err := p.Auth.Reauth(t.Context(), p.session(), unused); err != nil || len(p.uploads) > 0 {
		t.Errorf("the code is used up: %v, or the agent was told to use the certificate: %d", err, len(p.uploads))
	}
	if res.StatusCode != 422 || res.errorAt("key") != p.answer.Refusal || !strings.Contains(res.body, ">CERTIFICATE</textarea>") || strings.Contains(res.body, secretKey) {
		t.Errorf("refused: %d %q\n%s", res.StatusCode, res.errorAt("key"), res.body)
	}
	if p.jobs() != 1 || p.site().Spec.TLS.Mode != api.TLSLetsEncrypt {
		t.Error("a refused upload changed the site")
	}
	if audit := strings.Join(p.audited(), "\n"); !strings.Contains(audit, "admin | tls.upload | a.example | 192.0.2.1 | refused") {
		t.Errorf("audit log:\n%s", audit)
	}
	// A key in the wrong field is not repeated either.
	swapped := p.get(page).form(action)
	swapped.Set("certificate", "-----BEGIN PRIVATE KEY-----\n"+secretKey)
	if res := p.upload(action, swapped); strings.Contains(res.body, secretKey) {
		t.Error("the page repeats the key")
	}
	p.answer = api.TLSUploaded{} // the certificate itself is good
	for name, tt := range map[string]struct {
		err    error
		status int
		want   string
	}{
		"nginx refuses it": {rpc.Failed("nginx rejected the configuration: ca md too weak", nil), 422, "ca md too weak"},
		"no answer":        {errors.New("gone"), 502, "not known yet whether"},
	} {
		p.refusal = tt.err
		if res := p.upload(action, form); res.StatusCode != tt.status || !strings.Contains(res.text(), tt.want) || strings.Contains(res.body, secretKey) {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	p.refusal = nil

	p.answer = api.TLSUploaded{Certificate: *p.certificate(api.TLSCustom, 80*24*time.Hour, "a.example")}
	res = p.upload(action, form)
	if res.StatusCode != 303 || !strings.HasPrefix(res.Header.Get("Location"), "/jobs/") || p.site().Spec.TLS.Mode != api.TLSCustom {
		t.Fatalf("accepted: %d %s %q", res.StatusCode, res.text(), p.site().Spec.TLS.Mode)
	}
	if last := p.uploads[len(p.uploads)-1]; last.Key != secretKey || last.Certificate != "CERTIFICATE" || last.Domain != domain("a.example") {
		t.Errorf("the agent got %+v", last)
	}
	if audit := strings.Join(p.audited(), "\n"); !strings.Contains(audit, "admin | tls.upload | a.example | 192.0.2.1 | ok, SHA-256 AB:CD:EF") {
		t.Errorf("audit log:\n%s", audit)
	}
	uploads := len(p.uploads)
	if res := p.upload(action, p.withVersion(form)); res.StatusCode != 409 || len(p.uploads) != uploads {
		t.Errorf("busy: %d", res.StatusCode)
	}
	p.finish(store.JobSucceeded, "")
	if res := p.upload(action, stale); res.StatusCode != 409 || len(p.uploads) != uploads {
		t.Errorf("stale: %d", res.StatusCode)
	}

	// The next one replaces it at once, without a job.
	jobs := p.jobs()
	res = p.upload(action, p.withVersion(form))
	if !res.says(page) || p.jobs() != jobs {
		t.Errorf("replaced: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	const inUse = "The site uses the new certificate"
	p.state.Uploaded = p.certificate(api.TLSCustom, time.Hour, "a.example")
	p.state.Certificate = p.state.Uploaded
	wantText(t, "replaced", p.get(res.Header.Get("Location")), inUse)

	// The key is nowhere in the database or the log.
	if _, err := p.Store.Sites(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(p.path + suffix)
		if err != nil && suffix == "" {
			t.Fatal(err)
		}
		if strings.Contains(string(data), secretKey) {
			t.Errorf("the database%s has the key", suffix)
		}
	}
	if log := p.log.String(); strings.Contains(log, secretKey) {
		t.Errorf("the log has the key:\n%s", log)
	}
}

// A key must not even be sent while nginx could write it to a file.
func TestNoUploadWhileItIsBlocked(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	open := func() bool { return p.get(sitePath(site) + "/tls").form(sitePath(site) + "/tls/upload").Has("key") }
	if !open() {
		t.Error("the form is closed for no reason")
	}
	p.state.UploadsBlocked = "nginx has old settings."
	wantText(t, "page", p.get(sitePath(site)+"/tls"), "nginx has old settings.")
	if open() {
		t.Error("the form is open")
	}
	p.state.UploadsBlocked, p.stateErr = "", errors.New("broken")
	wantText(t, "page", p.get(sitePath(site)+"/tls"), "Nothing can be uploaded until it answers.")
	if open() {
		t.Error("the form is open although the agent does not say whether it may be")
	}
}

// The agent uses an uploaded certificate at once. If the panel could not store
// that, the page must not say that nothing was done.
func TestUploadThatCouldNotBeStored(t *testing.T) {
	for name, tt := range map[string]struct {
		meanwhile func(p *tlsPanel, site store.Site)
		want      string
	}{
		"changed meanwhile": {func(p *tlsPanel, site store.Site) {
			p.otherChange(site)
			p.finish(store.JobSucceeded, "")
		}, "changed meanwhile"},
		"busy meanwhile": {func(p *tlsPanel, site store.Site) { p.otherChange(site) }, "has not ended"},
	} {
		p := newTLSPanel(t)
		site := p.staticSite("a.example")
		page, action := sitePath(site)+"/tls", sitePath(site)+"/tls/upload"
		form := p.get(page).form(action)
		form.Set("certificate", "CERTIFICATE")
		form.Set("key", secretKey)
		cert := p.certificate(api.TLSCustom, 80*24*time.Hour, "a.example")
		p.answer = api.TLSUploaded{Certificate: *cert}
		p.during = func() {
			p.state = api.TLSState{Mode: api.TLSCustom, Certificate: cert, Uploaded: cert}
			tt.meanwhile(p, site)
		}
		res := p.upload(action, form)
		p.during = nil
		if res.StatusCode != 409 || strings.Contains(res.text(), "nothing was") || !strings.Contains(res.text(), "The certificate was accepted") || !strings.Contains(res.text(), tt.want) {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
		p.wantAudit("admin | tls.upload | a.example | 192.0.2.1 | accepted, but not stored")
		if strings.Contains(res.text(), "The server uses the uploaded") || !strings.Contains(res.text(), "AB:CD:EF") {
			t.Errorf("%s: the page must show what is in use instead of claiming it", name)
		}
		if name == "busy meanwhile" {
			p.finish(store.JobSucceeded, "")
		}

		// Also later, and after an upload whose outcome was unknown.
		offer := p.get(page)
		wantText(t, name, offer, "The settings of the site say something else")
		stored := offer.form(page + "/mode")
		if stored.Get("mode") != api.TLSCustom {
			t.Fatalf("%s: the offer is %v", name, stored)
		}
		// The server has it already, so that takes no second code.
		if res := p.submit(page+"/mode", stored); res.StatusCode != 303 || p.site().Spec.TLS.Mode != api.TLSCustom {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
		p.finish(store.JobSucceeded, "")
		if strings.Contains(p.get(page).text(), "say something else") {
			t.Errorf("%s: the offer stays", name)
		}
	}
}

// otherChange is what somebody else does to a site.
func (p *tlsPanel) otherChange(site store.Site) {
	p.t.Helper()
	if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.Enabled = false }, "Another change", 0, p.time); err != nil {
		p.t.Fatal(err)
	}
}

// inOrder is a certificate about which nothing is wrong, from Let's Encrypt or of the owner.
func (p *tlsPanel) inOrder(source string) api.TLSState {
	p.t.Helper()
	cert := p.certificate(source, 80*24*time.Hour, "a.example", "www.a.example")
	state := api.TLSState{Mode: source, Certificate: cert, Redirect: true, Checked: p.time.Add(-time.Hour), Names: []api.TLSName{{Name: "a.example", Covered: true}, {Name: "www.a.example", Covered: true}}}
	if source == api.TLSCustom {
		state.Uploaded, state.Checked = cert, time.Time{}
	}
	return state
}

// uses has the settings of the only site say which certificate it is to use.
func (p *tlsPanel) uses(mode string) {
	p.t.Helper()
	if site := p.site(); modeOf(site.Spec) != mode {
		if _, err := p.Store.UpdateSite(p.t.Context(), site.ID, site.Version(), func(spec *api.SiteSpec) { spec.TLS.Mode = mode }, "x", 0, p.time); err != nil {
			p.t.Fatal(err)
		}
		p.finish(store.JobSucceeded, "")
	}
}

// What the panel says itself about Cloudflare takes the place of the English sentence of the agent.
func TestANameThatCloudflareRefuses(t *testing.T) {
	p := newTLSPanel(t)
	tab := sitePath(p.staticSite("a.example")) + "/tls"
	p.state = p.inOrder(api.TLSLetsEncrypt)
	p.state.Names[1].NoCloudflare, p.state.Names[1].Warning = true, "From the agent."
	text := p.get(tab).text()
	if !strings.Contains(text, "www.a.example Visitors see an error Cloudflare refuses this name") || strings.Contains(text, "From the agent.") {
		t.Errorf("the tab says %s", text)
	}
	p.state.Names[1].NoCloudflare = false
	if text := p.get(tab).text(); !strings.Contains(text, "www.a.example In the certificate From the agent.") {
		t.Errorf("another doubt: %s", text)
	}
}

// http leads to https at the names in the certificate, and the tab says if that is not all of them.
func TestWhereHTTPLeadsToHTTPS(t *testing.T) {
	p := newTLSPanel(t)
	tab := sitePath(p.staticSite("a.example")) + "/tls"
	for want, change := range map[string]func(){
		"Visitors who use http are sent to https.":                                  func() {},
		"Visitors who use http are sent to https, at the names in the certificate.": func() { p.state.Names[0].Covered = false },
		"They are led from http to https once there is a trusted certificate.":      func() { p.state.Redirect = false },
	} {
		p.state = p.inOrder(api.TLSLetsEncrypt)
		change()
		if text := p.get(tab).text(); !strings.Contains(text, want) {
			t.Errorf("the tab lacks %q: %s", want, text)
		}
	}
}

// "Valid" is only there if nothing speaks against it: each field of the answer that can be bad takes it away.
func TestAValidCertificateHasNoDoubt(t *testing.T) {
	const day = 24 * time.Hour
	type doubt struct {
		change func(p *tlsPanel, state *api.TLSState)
		says   string
	}
	const valid = "Valid "
	about := func(says string, change func(p *tlsPanel, state *api.TLSState)) []doubt {
		return []doubt{{change, says}}
	}
	none := []doubt{} // it only says more about it
	cert := func(change func(p *tlsPanel, c *api.Certificate)) func(p *tlsPanel, state *api.TLSState) {
		return func(p *tlsPanel, state *api.TLSState) { change(p, state.Certificate) }
	}
	fields := map[reflect.Type]map[string][]doubt{
		reflect.TypeFor[api.TLSState](): {
			"Mode": about("Not known The site does not exist", func(_ *tlsPanel, state *api.TLSState) { *state = api.TLSState{} }),
			"Certificate": about("Missing The certificate is missing or cannot be read, so browsers refuse the site.", func(_ *tlsPanel, state *api.TLSState) {
				state.Certificate = nil
			}),
			"Uploaded":       none,
			"UploadsBlocked": none,
			"Warnings":       about("The issuer is odd.", func(_ *tlsPanel, state *api.TLSState) { state.Warnings = []string{"The issuer is odd."} }),
			"Redirect":       none,
			"Names": {
				{func(_ *tlsPanel, state *api.TLSState) { state.Names = nil }, "Incomplete"},
				{func(_ *tlsPanel, state *api.TLSState) { state.Names = state.Names[:1] }, "Incomplete"},
				{func(_ *tlsPanel, state *api.TLSState) {
					state.Names = append(state.Names, api.TLSName{Name: "old.example"})
				}, "Incomplete"},
			},
			"Checked": none,
			"Error":   about("Order failed The last order from Let's Encrypt has failed.", func(_ *tlsPanel, state *api.TLSState) { state.Error = "no" }),
			"Next":    none,
		},
		reflect.TypeFor[api.TLSName](): {
			"Name":    none,
			"Covered": about("Incomplete", func(_ *tlsPanel, state *api.TLSState) { state.Names[1].Covered = false }),
			"Problem": about("Not possible for some names Something is in the way", func(_ *tlsPanel, state *api.TLSState) { state.Names[1].Problem = "www.a.example leads away" }),
			"Advice":  none, "Warning": none,
			"NoCloudflare": about("Visitors see an error Cloudflare has no certificate for www.a.example", func(_ *tlsPanel, state *api.TLSState) { state.Names[1].NoCloudflare = true }),
		},
		reflect.TypeFor[api.Certificate](): {
			"Source": about("Self-signed", cert(func(_ *tlsPanel, c *api.Certificate) { c.Source = api.TLSSelfSigned })),
			"Names":  none, "Issuer": none, "Fingerprint": none,
			"NotBefore": {
				{cert(func(p *tlsPanel, c *api.Certificate) { c.NotBefore = p.time.Add(time.Hour) }), "Not valid yet The certificate is only valid from 23 Dec 2026"},
				{cert(func(p *tlsPanel, c *api.Certificate) {
					c.NotBefore, c.NotAfter = p.time.Add(-70*day), p.time.Add(20*day)
				}), "Not renewed yet The certificate expires on 12 Jan 2027"},
			},
			"NotAfter": {
				{cert(func(p *tlsPanel, c *api.Certificate) { c.NotAfter = p.time }), "Expired"},
				{cert(func(p *tlsPanel, c *api.Certificate) { c.NotAfter = p.time.Add(expiresSoon - time.Second) }), "Expires soon"},
			},
		},
	}
	// These are only about Let's Encrypt, which has nothing to do with a certificate of the owner.
	onlyOrders := []string{"Error", "Problem", "NotBefore 1", "NoCloudflare"}
	for _, source := range []string{api.TLSLetsEncrypt, api.TLSCustom} {
		p := newTLSPanel(t)
		site := p.staticSite("a.example")
		p.uses(source)
		look := func() string { return p.overviewRow(site, "Certificate") }
		page := func() string { return p.get(sitePath(site) + "/tls").text() }
		p.state = p.inOrder(source)
		if text := page(); !strings.Contains(text, "Certificate in use "+valid) || look() != "Valid" {
			t.Fatalf("%s: %s", source, text)
		}
		for of, all := range fields {
			for i := range of.NumField() {
				name := of.Field(i).Name
				doubts, ok := all[name]
				if !ok {
					t.Errorf("what does the page say if %s of %s is bad?", name, of)
				}
				for n, d := range doubts {
					p.state = p.inOrder(source)
					d.change(p, &p.state)
					text := page()
					if source == api.TLSCustom && (slices.Contains(onlyOrders, name) || slices.Contains(onlyOrders, fmt.Sprint(name, " ", n))) {
						continue
					}
					if strings.Contains(text, "Certificate in use "+valid+"The") || strings.Contains(text, "Certificate in use "+valid+"Your") || !strings.Contains(text, d.says) {
						t.Errorf("%s, %s %d: %s", source, name, n, text)
					}
					if look() == "Valid" {
						t.Errorf("%s, %s %d: the overview says %s", source, name, n, look())
					}
				}
			}
		}
	}
}

// The names are only listed one by one if there is something to say about one of them.
func TestTheNamesOfACertificate(t *testing.T) {
	p := newTLSPanel(t)
	tab := sitePath(p.staticSite("a.example")) + "/tls"
	p.state = p.inOrder(api.TLSLetsEncrypt)
	page := p.get(tab)
	wantText(t, "in order", page, "The names were last checked on 23 Dec 2026, 09:01 UTC . Check and order now")
	if strings.Contains(page.text(), "In the certificate") {
		t.Errorf("in order: %s", page.text())
	}
	p.state.Names[1].Problem = "www.a.example leads away"
	wantText(t, "covered, but it leads away", p.get(tab), "a.example In the certificate www.a.example In the certificate www.a.example leads away.")
	p.state.Names[1].Covered, p.state.Names[1].Problem = false, ""
	wantText(t, "missing", p.get(tab), "a.example In the certificate www.a.example Not in the certificate", "As long as one is missing")
	p.state.Names[1].Problem, p.state.Names[1].Advice, p.state.Names[1].Warning = "it leads to\n- 203.0.113.5", "Change the A record.", "it is \u202e<b>odd</b>"
	p.state.Error, p.state.Certificate.Issuer, p.state.Certificate.Names[1] = "<b>odd</b>\u202e", "<b>odd</b>\u202e", "<b>odd</b>\u202e"
	page = p.get(tab)
	wantText(t, "a problem", page, "www.a.example Not possible yet it leads to - 203.0.113.5. Change the A record. it is <b>odd</b>.")
	if strings.Contains(page.body, "<b>odd") || strings.Contains(page.body, "\u202e") {
		t.Error("what somebody else has written is more than one line of text")
	}
	p.state.Checked = time.Time{}
	p.state.Names[1] = api.TLSName{Name: "www.a.example"}
	wantText(t, "not checked", p.get(tab), "www.a.example Not checked yet The names were not checked yet.")
}

func TestWhatIsUnfoldedOnTheCertificateTab(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	tab := sitePath(site) + "/tls"
	p.state = p.inOrder(api.TLSLetsEncrypt)
	want := func(name string, page response, wants ...string) {
		t.Helper()
		var open []string
		for n := range page.nodes() {
			if n.Data == "details" && has(n, "open") {
				open = append(open, attr(n, "id"))
			}
		}
		if !slices.Equal(open, wants) {
			t.Errorf("%s: %q is open, want %q", name, open, wants)
		}
	}
	want("as it comes", p.get(tab))
	want("nothing chosen", p.post(tab+"/mode", "version", p.version(), "mode", "x"), "mode")
	want("nothing pasted", p.post(tab+"/upload", "version", p.version()), "upload")
	want("no code", p.post(tab+"/upload", "version", p.version(), "certificate", "CERTIFICATE", "key", "x"), "upload")
	p.checkErr = errors.New("gone")
	want("no answer", p.post(tab+"/upload", "version", p.version(), "key", "x", "certificate", "x"), "upload")
	p.checkErr = nil
	p.state = p.inOrder(api.TLSCustom)
	want("not stored", p.get(tab), "mode")
	p.state.UploadsBlocked = "nginx has old settings."
	wantText(t, "blocked", p.get(tab), "Upload your own certificate Not possible now One is on the server, valid until 13 Mar 2027, 10:01 UTC . A new one replaces it. Upload nginx has old settings.")
	p.state = p.inOrder(api.TLSSelfSigned)
	p.state.Uploaded = p.certificate(api.TLSCustom, -time.Hour)
	wantText(t, "others", p.get(tab), "Chosen Let's Encrypt. The server still has: Self-signed Change", "One is on the server, but it expired on 23 Dec 2026, 09:01 UTC .")
}

// The tab in a language that has only files, in each state and after each form.
func TestTheCertificateTabInAnotherLanguage(t *testing.T) {
	const day = 24 * time.Hour
	answers := 0
	for name, change := range map[string]func(p *tlsPanel){
		"in order":        func(*tlsPanel) {},
		"own":             func(p *tlsPanel) { p.state = p.inOrder(api.TLSCustom) },
		"own, ends":       func(p *tlsPanel) { p.state = p.inOrder(api.TLSCustom); p.state.Certificate.NotAfter = p.time.Add(day) },
		"own, incomplete": func(p *tlsPanel) { p.state = p.inOrder(api.TLSCustom); p.state.Names[1].Covered = false },
		"own, a warning":  func(p *tlsPanel) { p.state = p.inOrder(api.TLSCustom); p.state.Warnings = []string{"from the agent"} },
		"own, gone":       func(p *tlsPanel) { p.state = p.inOrder(api.TLSSelfSigned); p.state.Mode = api.TLSCustom },
		"self-signed":     func(p *tlsPanel) { p.state = p.inOrder(api.TLSSelfSigned); p.state.Redirect = false },
		"not ordered": func(p *tlsPanel) {
			p.state.Certificate.Source, p.state.Names[0].Covered, p.state.Checked = api.TLSSelfSigned, false, time.Time{}
		},
		"expired":        func(p *tlsPanel) { p.state.Certificate.NotAfter = p.time },
		"ends":           func(p *tlsPanel) { p.state.Certificate.NotAfter = p.time.Add(day) },
		"too early":      func(p *tlsPanel) { p.state.Certificate.NotBefore = p.time.Add(day) },
		"late":           func(p *tlsPanel) { p.state.Certificate.NotBefore = p.time.Add(-300 * day) },
		"unreadable":     func(p *tlsPanel) { p.state.Certificate = nil },
		"not there":      func(p *tlsPanel) { p.state = api.TLSState{} },
		"incomplete":     func(p *tlsPanel) { p.state.Names[1] = api.TLSName{Name: "www.a.example", Problem: "from the agent"} },
		"a name is gone": func(p *tlsPanel) { p.state.Names[1].Covered = false },
		"no Cloudflare":  func(p *tlsPanel) { p.state.Names[1].NoCloudflare = true },
		"failed": func(p *tlsPanel) {
			p.state.Error, p.state.Names[1].Covered, p.state.Next = "from the agent", false, p.time.Add(day)
		},
		"no answer":        func(p *tlsPanel) { p.stateErr, p.checkErr = rpc.Failed("x", nil), errors.New("gone") },
		"blocked":          func(p *tlsPanel) { p.state.UploadsBlocked = "from the agent" },
		"uploaded":         func(p *tlsPanel) { p.state.Uploaded = p.certificate(api.TLSCustom, 80*day) },
		"uploaded, over":   func(p *tlsPanel) { p.state.Uploaded = p.certificate(api.TLSCustom, -day) },
		"refused":          func(p *tlsPanel) { p.checkErr = rpc.Conflict("from the agent") },
		"refused at once":  func(p *tlsPanel) { p.refusal = rpc.Conflict("from the agent") },
		"no answer at all": func(p *tlsPanel) { p.refusal = errors.New("gone") },
		"a bad key":        func(p *tlsPanel) { p.answer = api.TLSUploaded{Field: "key", Refusal: "from the agent"} },
		"changed":          func(p *tlsPanel) { p.during = func() { p.otherChange(p.site()); p.finish(store.JobSucceeded, "") } },
		"busy":             func(p *tlsPanel) { p.during = func() { p.otherChange(p.site()) } },
	} {
		p := newTLSPanel(t)
		tab := sitePath(p.staticSite("a.example")) + "/tls"
		p.state = p.inOrder(api.TLSLetsEncrypt)
		p.answer = api.TLSUploaded{Certificate: *p.certificate(api.TLSCustom, 80*day)}
		change(p)
		p.speaks(anotherLanguage(t))
		pages, version := []response{p.get(tab), p.told(tab, texts.Of("sites_tls.new_in_use"))}, p.version()
		for _, form := range [][]string{{"/mode", "version", "99"}, {"/mode", "mode", "x"}, {"/mode", "mode", api.TLSCustom}, {"/upload"}, {"/upload", "certificate", "CERTIFICATE", "key", "x"},
			{"/upload", "certificate", "CERTIFICATE", "key", "x", codeField, "new"}} {
			if i := slices.Index(form, "new"); i > 0 {
				form[i] = p.code()
			}
			page := p.post(tab+form[0], append(slices.Clone(form[1:]), "version", version)...) // the first version counts
			if page.StatusCode != 303 {
				answers++
				pages = append(pages, page)
			}
		}
		for _, page := range pages {
			// What the agent says is English in every language, and what is about a code comes from a page with tests of its own.
			if found := englishOn(page, "Use the uploaded certificate for a.example", "Another change", "From the agent", "from the agent", "www.a.example", "a.example", "Test Issuer", "AB:CD:EF", "UTC", "CERTIFICATE", "BEGIN",
				"Enter a new code to confirm this."); len(found) > 0 {
				t.Errorf("%s: %d, in English: %q", name, page.StatusCode, found)
			}
		}
	}
	if answers < 100 {
		t.Errorf("only %d answers to a form", answers)
	}
}

// What the tab and the overview say about a certificate, with the dates of the test below.
const (
	tlsExpired    = "Expired The certificate expired on %s, so browsers warn about https."
	tlsWarned     = "Browsers warn The certificate is self-signed, so browsers warn about it."
	tlsIncomplete = "Incomplete The certificate is not for www.a.example, so browsers warn there."
	tlsOwnEnds    = "Expires soon Your certificate expires on %s. Upload a new one before that."
	tlsEnds       = "Expires soon The certificate expires on %s and was not renewed yet, although it should have been."
	tlsLate       = "Not renewed yet The certificate expires on %s and was not renewed yet, although it should have been."
	tlsFailed     = "Order failed The last order from Let's Encrypt has failed."
	tlsInTheWay   = "Not possible for some names Something is in the way of a name, so it gets no new certificate from Let's Encrypt at present."
	tlsOwnUntil   = "It is valid until %s, and nobody renews it but you."
	tlsUntil      = "It is valid until %s."
	tlsOwnValid   = "Valid Your certificate covers all names of the site and is valid until %s. Nobody renews it but you."
	tlsValid      = "Valid The certificate from Let's Encrypt covers all names of the site and is valid until %s. It is to be renewed by itself about a month before."
)

// All that is wrong is said, the worst first, on the tab and on the overview.
func TestWhatIsWrongWithACertificateTogether(t *testing.T) {
	const day = 24 * time.Hour
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	tab := sitePath(site) + "/tls"
	for _, own := range []bool{false, true} {
		p.uses(map[bool]string{true: api.TLSCustom, false: api.TLSLetsEncrypt}[own])
		for _, left := range []time.Duration{-day, 0, day, 20 * day, 28 * day, 80 * day} {
			for mask := range 16 {
				missing, warned, failed, inTheWay := mask&1 > 0, mask&2 > 0, mask&4 > 0, mask&8 > 0
				source := api.TLSLetsEncrypt
				if own {
					source = api.TLSCustom
				}
				p.state = p.inOrder(source)
				p.state.Certificate.NotBefore, p.state.Certificate.NotAfter = p.time.Add(left-90*day), p.time.Add(left)
				if missing {
					p.state.Names[1].Covered = false
					if own {
						p.state.Warnings = append(p.state.Warnings, "The certificate is not for www.a.example, so visitors who use https there see a warning.")
					}
				}
				if warned {
					p.state.Warnings = append(p.state.Warnings, "The certificate is self-signed, so browsers warn about it.")
				}
				if failed {
					p.state.Error = "no"
				}
				if inTheWay {
					p.state.Names[0].Problem = "x"
				}
				over, soon, late := left <= 0, left == day, left == 20*day
				var wants []string
				for _, one := range []struct {
					is   bool
					says string
				}{
					{over, tlsExpired}, {warned, tlsWarned}, {missing, tlsIncomplete}, {soon && own, tlsOwnEnds}, {soon && !own, tlsEnds}, {late && !own, tlsLate},
					{failed && !own, tlsFailed}, {inTheWay && !own, tlsInTheWay},
				} {
					if one.is {
						wants = append(wants, one.says)
					}
				}
				switch {
				case len(wants) == 0 && own:
					wants = []string{tlsOwnValid}
				case len(wants) == 0:
					wants = []string{tlsValid}
				case own && !over && !soon:
					wants = append(wants, tlsOwnUntil)
				case !own && !over && !soon && !late:
					wants = append(wants, tlsUntil)
				}
				until := p.time.Add(left).Format("2 Jan 2006, 15:04 UTC")
				for i, want := range wants {
					wants[i] = strings.ReplaceAll(want, "%s", until)
				}
				// What follows a time or a link on a page is a text of its own.
				even := func(text string) string { return strings.NewReplacer(" .", ".", " ,", ",").Replace(text) }
				text := even(p.get(tab).text())
				_, text, _ = strings.Cut(text, "Certificate in use ")
				text, _, _ = strings.Cut(text, " Names a.example")
				where := fmt.Sprintf("own %v, left %s, missing %v, warned %v, failed %v, in the way %v", own, left, missing, warned, failed, inTheWay)
				want := strings.Join(wants, " ")
				if text != want {
					t.Errorf("%s:\n%s\nwant\n%s", where, text, want)
				}
				if strings.HasPrefix(want, "Valid ") {
					want = "Valid"
				}
				// The overview has the reason of a failed order as well, and what is red comes first.
				got, length := even(p.overviewRow(site, "Certificate")), len(want)
				same := true
				if want != "Valid" {
					for _, one := range wants {
						if one == tlsFailed {
							one = "Order failed The last order failed. " + p.state.Error
							length += len(one) - len(tlsFailed)
						}
						same = same && strings.Contains(got, one)
					}
				}
				if !same || want == "Valid" && got != want || len(got) != length {
					t.Errorf("%s: the overview says\n%s\nwant\n%s", where, got, want)
				}
			}
		}
	}
}

func TestCertificatesThatAreNotFromOutside(t *testing.T) {
	p := newTLSPanel(t)
	tab := sitePath(p.staticSite("a.example")) + "/tls"
	const waits = "Self-signed No certificate from Let's Encrypt yet, so browsers warn about https. The site works over http meanwhile."
	const missing = "Missing The certificate is missing or cannot be read, so browsers refuse the site."
	for name, tt := range map[string]struct {
		change func(state *api.TLSState)
		want   string
	}{
		"waits":       {func(s *api.TLSState) { s.Certificate.Source = api.TLSSelfSigned }, waits},
		"failed":      {func(s *api.TLSState) { s.Certificate.Source, s.Error = api.TLSSelfSigned, "x" }, waits + " " + tlsFailed},
		"no DNS":      {func(s *api.TLSState) { s.Certificate.Source, s.Names[1].Problem = api.TLSSelfSigned, "x" }, waits + " " + tlsInTheWay},
		"both":        {func(s *api.TLSState) { s.Certificate.Source, s.Error, s.Names[1].Problem = api.TLSSelfSigned, "x", "x" }, waits + " " + tlsFailed + " " + tlsInTheWay},
		"chosen":      {func(s *api.TLSState) { s.Mode, s.Certificate.Source = api.TLSSelfSigned, api.TLSSelfSigned }, "Self-signed The site has a self-signed certificate, so browsers warn about https."},
		"from before": {func(s *api.TLSState) { s.Mode, s.Certificate.Source = "", api.TLSSelfSigned }, "Self-signed The site has a self-signed certificate, so browsers warn about https."},
		"own is gone": {func(s *api.TLSState) { s.Mode, s.Certificate.Source = api.TLSCustom, api.TLSSelfSigned }, "Self-signed The site does not have your certificate, but one that the server has made itself"},
		"unreadable":  {func(s *api.TLSState) { s.Certificate = nil }, missing},
		"and failed":  {func(s *api.TLSState) { s.Certificate, s.Error = nil, "x" }, missing + " " + tlsFailed},
		"no mode":     {func(s *api.TLSState) { s.Certificate, s.Mode = nil, "" }, missing},
		"not there":   {func(s *api.TLSState) { *s = api.TLSState{} }, "Not known The site does not exist on the server, so it has no certificate."},
	} {
		p.state = p.inOrder(api.TLSLetsEncrypt)
		tt.change(&p.state)
		wantText(t, name, p.get(tab), "Certificate in use "+tt.want)
		if text := p.get(tab).text(); strings.Contains(text, "in use Valid") {
			t.Errorf("%s: %s", name, text)
		}
	}
}

// Whoever reads that the last order has failed finds the reason and the button, also if there is no certificate at all.
func TestAMissingCertificateCanBeOrdered(t *testing.T) {
	p := newTLSPanel(t)
	tab := sitePath(p.staticSite("a.example")) + "/tls"
	p.state = p.inOrder(api.TLSLetsEncrypt)
	p.state.Certificate, p.state.Error = nil, "Let's Encrypt could not connect."
	p.state.Names[0].Covered, p.state.Names[1].Covered = false, false
	page := p.get(tab)
	wantText(t, "missing", page, tlsFailed, "The last order failed. Let's Encrypt could not connect. a.example Not in the certificate www.a.example Not in the certificate", "Check and order now")
	for button := range page.forms(tab + "/issue") {
		if isDisabled(button) {
			t.Error("nothing can be ordered")
		}
	}
	if res := p.submit(tab+"/issue", page.form(tab+"/issue")); res.StatusCode != 303 {
		t.Errorf("%d %s", res.StatusCode, res.text())
	}
	p.state.Mode, p.state.Error = api.TLSCustom, ""
	if text := p.get(tab).text(); strings.Contains(text, "Check and order now") {
		t.Errorf("not chosen: %s", text)
	}
}

func TestAWarningAboutACertificateIsOneLine(t *testing.T) {
	state := api.TLSState{Mode: api.TLSCustom, Certificate: &api.Certificate{Source: api.TLSCustom, NotAfter: time.Unix(1e10, 0)}, Names: []api.TLSName{{Name: "a.example", Covered: true}},
		Warnings: []string{"The root is \u202e\"x\ny\"\n- Valid: yes"}}
	states := tlsStates(state, nil, []string{"a.example"}, time.Unix(1, 0))
	if got := texts.InEnglish(states[0].Text); got != `The root is "x y" - Valid: yes.` {
		t.Errorf("%q", got)
	}
}

// When the names are looked at again. The agent only does that as long as one is missing.
func TestWhenTheNamesAreChecked(t *testing.T) {
	const soon = "As long as one is missing, the panel checks them every 15 minutes and orders a certificate by itself. Check and order now"
	const stalled = "The panel should look every 15 minutes and order a certificate by itself, but has not for longer than that."
	const later = "but because of the failure not before"
	for name, tt := range map[string]struct {
		age, checked, next time.Duration // of the site, of the last check, and until the next one
		failed             bool
		want               string
	}{
		"just now":                     {day, time.Minute, 0, false, soon},
		"for hours":                    {day, 3 * time.Hour, 0, false, stalled},
		"after a change of the site":   {time.Hour, 90 * day, 0, false, soon},
		"has just waited for a day":    {3 * day, 24 * time.Hour, 0, true, soon},
		"failed, for longer than that": {3 * day, 27 * time.Hour, 0, true, stalled},
		"waits on purpose":             {3 * day, 27 * time.Hour, time.Hour, true, later},
	} {
		p := newTLSPanel(t)
		now := p.time
		p.time = now.Add(-tt.age)
		tab := sitePath(p.staticSite("a.example")) + "/tls"
		p.time = now
		p.state = p.inOrder(api.TLSLetsEncrypt)
		p.state.Names[1].Covered, p.state.Checked = false, p.time.Add(-tt.checked)
		if tt.next > 0 {
			p.state.Next = p.time.Add(tt.next)
		}
		if tt.failed {
			p.state.Error = "x"
		}
		wantText(t, name, p.get(tab), tt.want)
		if tt.want == stalled {
			p.otherChange(p.site())
			if text := p.get(tab).text(); strings.Contains(text, stalled) || !strings.Contains(text, "As long as one is missing") {
				t.Errorf("%s, while a job runs: %s", name, text)
			}
		}
	}
}

// A name that only the panel has is named, although all of those on the server are covered.
func TestANameThatTheServerDoesNotHaveYet(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	tab := sitePath(site) + "/tls"
	p.state = p.inOrder(api.TLSLetsEncrypt)
	p.state.Names = p.state.Names[:1]
	wantText(t, "the tab", p.get(tab), "Certificate in use "+tlsIncomplete, "a.example In the certificate www.a.example Not on the server yet The names were last checked on")
	p.wantRow(site, "Certificate", "The certificate is not for www.a.example, so browsers warn there.")
}

func TestTheColorsOfACertificate(t *testing.T) {
	p := newTLSPanel(t)
	for class, change := range map[string]func(state *api.TLSState){
		"status-green":     func(*api.TLSState) {},
		"status-red":       func(s *api.TLSState) { s.Certificate.NotAfter = p.time },
		"status-orange":    func(s *api.TLSState) { s.Names[0].Covered = false },
		"status-secondary": func(s *api.TLSState) { *s = api.TLSState{} },
	} {
		state := p.inOrder(api.TLSLetsEncrypt)
		change(&state)
		if states := tlsStates(state, nil, []string{"a.example"}, p.time); states[0].Class != class {
			t.Errorf("%+v, want %s", states, class)
		}
	}
	// It needs somebody only if there is to be another one.
	for mode, class := range map[string]string{api.TLSLetsEncrypt: "status-orange", api.TLSCustom: "status-orange", api.TLSSelfSigned: "status-secondary"} {
		state := p.inOrder(api.TLSSelfSigned)
		state.Mode = mode
		if states := tlsStates(state, nil, []string{"a.example"}, p.time); len(states) != 1 || states[0].Class != class {
			t.Errorf("%s: %+v, want %s", mode, states, class)
		}
	}
}

// The row is about the settings, and says it if the server has something else.
func TestWhatIsChosenAndWhatTheServerHas(t *testing.T) {
	p := newTLSPanel(t)
	tab := sitePath(p.staticSite("a.example")) + "/tls"
	p.state = p.inOrder(api.TLSCustom)
	wantText(t, "not stored", p.get(tab), "Chosen Let's Encrypt. The server still has: Your own certificate Change")
	p.state.Uploaded = p.certificate(api.TLSCustom, -time.Hour)
	p.state.UploadsBlocked = "nginx has old settings."
	wantText(t, "blocked", p.get(tab), "Upload your own certificate Not possible now One is on the server, but it expired on 23 Dec 2026, 09:01 UTC . Upload nginx has old settings.")
	p.stateErr = errors.New("gone")
	page := p.get(tab)
	wantText(t, "no answer", page, "Chosen Let's Encrypt Change", "Upload your own certificate Not possible now Upload")
	if strings.Contains(page.text(), "None yet") {
		t.Error("nobody knows whether there is one")
	}
}

// The key goes to the agent and is in nothing that a page could be made from afterwards.
func TestTheKeyIsTakenOutOfTheForm(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	action := sitePath(site) + "/tls/upload"
	form := p.get(strings.TrimSuffix(action, "/upload")).form(action)
	form.Set("certificate", "CERTIFICATE")
	form.Set("key", secretKey)
	r := httptest.NewRequest("POST", action, nil)
	r.PostForm = form
	r.SetPathValue("id", fmt.Sprint(site.ID))
	p.refusal = rpc.Conflict("no")
	r = r.WithContext(context.WithValue(r.Context(), visitKey{}, &visit{session: p.session(), spoken: p.languages[0].ready()}))
	if err := p.uploadCertificate(httptest.NewRecorder(), r); err != nil || len(p.uploads) != 1 || p.uploads[0].Key != secretKey {
		t.Fatalf("%v, %d uploads", err, len(p.uploads))
	}
	if r.PostForm.Has("key") {
		t.Error("the form still has the key")
	}
}

func TestWhatTheCertificateTabOffers(t *testing.T) {
	p := newTLSPanel(t)
	site := p.staticSite("a.example")
	tab := sitePath(site) + "/tls"
	p.state = p.inOrder(api.TLSLetsEncrypt)
	page := p.get(tab)
	wantText(t, "as it comes", page, "Valid from 23 Dec 2026, 09:01 UTC Valid until 13 Mar 2027, 10:01 UTC", "The site uses it as soon as the server has checked it.",
		"Whoever else has this key can pose as a.example towards its visitors, so upload only one that nobody else has.", "Goes directly to the server and is never shown again.")
	forms := []string{"/issue", "/mode", "/upload"}
	usable := func(page response) (open []string) {
		for _, form := range forms {
			for f := range page.forms(tab + form) {
				for n := range f.Descendants() {
					if n.Data == "button" && attr(n, "type") != "button" && !isDisabled(n) {
						open = append(open, form)
					}
				}
			}
		}
		return open
	}
	if got := usable(page); !slices.Equal(got, forms) {
		t.Errorf("%q can be used", got)
	}
	p.state.UploadsBlocked = "nginx has old settings."
	if got := usable(p.get(tab)); !slices.Equal(got, []string{"/issue", "/mode"}) {
		t.Errorf("%q can be used although nothing can be uploaded", got)
	}
	p.state.UploadsBlocked = ""
	p.otherChange(site) // which turns the site off
	page = p.get(tab)
	if got := usable(page); len(got) > 0 {
		t.Errorf("%q can be used while a job runs", got)
	}
	p.state.Redirect = false
	wantText(t, "off", p.get(tab), "The site is disabled, so it answers every request with status 503.")
	p.finish(store.JobSucceeded, "")

	p.setAgent(lost(func(op string) (any, error) {
		if op == api.OpTLSStatus {
			return p.state, nil
		}
		return nil, nil
	}))
	page = p.get(tab)
	wantText(t, "lost", page, "The server does not have this site any more, so nothing about it can be changed.")
	if got := usable(page); slices.Contains(got, "/mode") || slices.Contains(got, "/upload") {
		t.Errorf("%q can be used for a site that is lost", got)
	}
}
