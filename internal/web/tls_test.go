package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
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
	wantText(t, "form", p.get("/sites/new"), "gets a certificate from Let's Encrypt by itself")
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
			[]string{"Trusted", "covers all names of the site and is renewed by itself", "Visitors who use http are sent to https.", "Test Issuer", "AB:CD:EF", "13 Mar 2027"}, "Delete",
		},
		"wrong DNS": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Checked: p.time, Names: []api.TLSName{
				{Name: "a.example", Problem: "a.example points to 203.0.113.5, this server is 198.51.100.7", Advice: "Change the A record."}, {Name: "www.a.example", Warning: "www.a.example is behind Cloudflare"}}},
			[]string{"No certificate from Let's Encrypt yet", "a.example points to 203.0.113.5, this server is 198.51.100.7", "Change the A record.", "www.a.example is behind Cloudflare", "23 Dec 2026, 10:0", "every 15 minutes"}, "Trusted",
		},
		"failed order": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Checked: p.time, Error: "Let's Encrypt could not connect.", Next: p.time.Add(2 * time.Hour), Names: []api.TLSName{{Name: "a.example"}}},
			[]string{"The last order failed.", "Let's Encrypt could not connect.", "23 Dec 2026, 12:0"}, "Trusted",
		},
		"incomplete": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSLetsEncrypt, 80*day, "a.example"), Names: []api.TLSName{covered[0], {Name: "www.a.example", Problem: "www.a.example has no DNS record", Advice: "Create one."}}},
			[]string{"Incomplete", "www.a.example has no DNS record", "http works as well as https"}, "are sent to",
		},
		"never checked": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Names: []api.TLSName{{Name: "a.example"}}},
			[]string{"not checked yet"}, "Trusted",
		},
		"expired": {
			api.TLSState{Mode: api.TLSLetsEncrypt, Certificate: p.certificate(api.TLSLetsEncrypt, -day, "a.example"), Names: covered},
			[]string{"Expired", "expired on 22 Dec 2026"}, "Trusted",
		},
		"own": {
			api.TLSState{Mode: api.TLSCustom, Certificate: p.certificate(api.TLSCustom, 80*day, "a.example"), Redirect: true, Names: covered},
			[]string{"Your certificate", "nobody renews it", "13 Mar 2027"}, "Check and order now",
		},
		"own, soon over": {
			api.TLSState{Mode: api.TLSCustom, Certificate: p.certificate(api.TLSCustom, 5*day, "a.example"), Warnings: []string{"The certificate is not for www.a.example"}, Names: covered[:1]},
			[]string{"Expires soon", "28 Dec 2026", "not for www.a.example"}, "Check and order now",
		},
		"self-signed by choice": {
			api.TLSState{Mode: api.TLSSelfSigned, Certificate: p.certificate(api.TLSSelfSigned, 3000*day, "a.example"), Names: covered},
			[]string{"Self-signed", "browsers warn"}, "Check and order now",
		},
		"not there": {api.TLSState{}, []string{"Unknown", "does not exist on the server"}, "Trusted"},
	} {
		p.state = tt.state
		res := p.get(sitePath(site) + "/tls")
		wantText(t, name, res, tt.want...)
		if strings.Contains(res.text(), tt.not) {
			t.Errorf("%s: %q has %q", name, res.text(), tt.not)
		}
		// The overview says the same in one sentence.
		if summary := p.get(sitePath(site) + "/tls/summary"); summary.StatusCode != 200 || !strings.Contains(res.text(), strings.TrimSuffix(summary.text(), " Show the certificate")) {
			t.Errorf("%s: summary %q", name, summary.text())
		}
	}
	p.stateErr = errors.New("gone")
	wantText(t, "no agent", p.get(sitePath(site)+"/tls"), "Unknown", "cannot reach its agent")
	overview := p.get(sitePath(site))
	if !strings.Contains(overview.body, `hx-get="`+sitePath(site)+`/tls/summary"`) || strings.Contains(overview.text(), "self-signed") {
		t.Errorf("overview %s", overview.text())
	}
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
	if res := p.submit(action, form); res.StatusCode != 303 || p.site().Spec.TLS.Mode != api.TLSSelfSigned || p.site().Job.Title != "Use a self-signed certificate for a.example" {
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
	if res := p.submit(action, form); res.StatusCode != 303 || p.site().Spec.TLS.Mode != api.TLSCustom {
		t.Errorf("custom: %d", res.StatusCode)
	}
	if audit := strings.Join(p.audited(), "\n"); !strings.Contains(audit, "SHA-256 AB:CD:EF") {
		t.Errorf("audit log:\n%s", audit)
	}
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
	if !res.redirectsTo(page+"?uploaded=1") || p.jobs() != jobs {
		t.Errorf("replaced: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	const inUse = "The site uses the new certificate"
	p.state.Uploaded = p.certificate(api.TLSCustom, time.Hour, "a.example")
	p.state.Certificate = p.state.Uploaded
	wantText(t, "replaced", p.get(page+"?uploaded=1"), inUse)
	// The owner has put another one into the nginx file by hand.
	p.state.Foreign = true
	if text := p.get(page + "?uploaded=1").text(); strings.Contains(text, inUse) {
		t.Errorf("another certificate: %s", text)
	}
	p.state.Foreign = false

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
