package agent

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/randomtest"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// TestRandomCertificates walks through what happens to certificates in months, in any order: the DNS
// changes, Let's Encrypt refuses, owners upload their own, sites come and go, and the power fails.
// After each step, look says what has to be true. Sites get other names as well, also those of each other and of the panel, and a name
// that the site has loses its certificate only together with the name.
//
// It takes three things for right: a disabled site does not lead to https, whatever its certificate
// is, an order that a power cut has prevented counts for nothing, and a site has three days to get
// its certificate once nothing is in the way. Whoever asks for an order gets one each time, and the
// agent itself waits after a failure, see tend.

type tlsWalk struct {
	t        *testing.T
	s        *tlsServer
	sites    map[string]api.SiteSpec
	uploaded map[string]bool // that a site has a certificate of its owner
	good     time.Time       // since when nothing is in the way of any order
	failed   []tlsOrder
	limited  bool // a limit of Let's Encrypt refuses all orders
	panel    string
	kept     map[string][]string // by site: the names that have a certificate, while a change is under way that has not come through
	renamed  int
	rnd      *rand.Rand
	log      []string
	odd      int
	orders   int
}

type tlsOrder struct {
	at     time.Time
	domain string
	names  []string
	until  time.Time // when Let's Encrypt goes on, if it has said so
}

// limitedFor is how long a limit of Let's Encrypt goes on after each order.
const limitedFor = 30 * time.Hour

var tlsNames = []string{"a.test", "www.a.test", "shop.a.test", "b.test", "www.b.test"}

func (w *tlsWalk) say(format string, args ...any) {
	w.log = append(w.log, w.s.time.UTC().Format("2 Jan 15:04 ")+fmt.Sprintf(format, args...))
}

func (w *tlsWalk) wrong(format string, args ...any) {
	w.odd++
	w.t.Errorf("%s\nafter:\n  %s", fmt.Sprintf(format, args...), strings.Join(w.log[max(0, len(w.log)-16):], "\n  "))
}

// wire has a server use the internet of this test.
func (w *tlsWalk) wire(srv *server) {
	old := w.s.server.Agent
	w.s.server = srv
	srv.now = func() time.Time { return w.s.time }
	srv.addresses, srv.lookup, srv.fetch, srv.askEdge = old.addresses, old.lookup, old.fetch, old.askEdge
	srv.certbot = w.certbot
}

func (w *tlsWalk) certbot(c sysruntest.Call) (sysrun.Result, error) {
	w.keeps("while certbot works")
	if w.limited {
		w.s.refuse = limitWordsOf(w.s.time.Add(limitedFor))
	}
	res, err := w.s.runCertbot(c)
	if c.Args[0] == "certonly" {
		w.orders++
		if err != nil {
			failed := tlsOrder{at: w.s.time, domain: strings.TrimPrefix(argument(c.Args, "--cert-name"), lineagePrefix)}
			if spec, err := w.s.loadSpec(specPath(domain(w.t, failed.domain))); err == nil && spec != nil {
				failed.names = siteNames(*spec)
			}
			if w.limited {
				failed.until = w.s.time.Add(limitedFor).Truncate(time.Second)
			}
			w.failed = append(w.failed, failed)
		}
	}
	return res, err
}

func (w *tlsWalk) pass(d time.Duration) {
	for end := w.s.time.Add(d); w.s.time.Before(end); {
		w.s.time = w.s.time.Add(min(12*time.Hour, end.Sub(w.s.time)))
		// The timer of certbot renews what has less than a third left.
		dirs, _ := filepath.Glob(w.s.at(letsencryptDir + "/live/" + lineagePrefix + "*"))
		for _, dir := range dirs {
			name := filepath.Base(dir)
			cert := w.s.loadLineage(name)
			if cert == nil || cert.notAfter.Sub(w.s.time) > 30*24*time.Hour || w.s.refuse != "" {
				continue
			}
			if slices.ContainsFunc(cert.names, func(n string) bool { return w.s.records[n] != ownAddress }) {
				continue
			}
			w.s.lineage(name, defaultACME, cert.names...)
			if err := w.s.CertRenewed(w.t.Context(), "/etc/letsencrypt/live/"+name); err != nil {
				w.say("the hook after a renewal: %v", err)
			}
		}
		w.tend()
		w.look("in between")
		if w.odd > 0 {
			return
		}
	}
}

// tend has the agent look after all certificates. It places no order sooner than checkEvery after the last one of a site that has
// failed, or than Let's Encrypt has said, as long as that failure is not over and the site has the same names.
func (w *tlsWalk) tend() {
	// A failure is over with a certificate, and with its site: one that is created anew knows nothing of it.
	w.failed = slices.DeleteFunc(w.failed, func(order tlsOrder) bool {
		r, err := w.s.loadRecord(domain(w.t, order.domain))
		_, there := w.sites[order.domain]
		return err != nil || r.Failures == 0 || !there
	})
	wait := map[string]time.Time{}
	for _, order := range w.failed {
		if spec, err := w.s.loadSpec(specPath(domain(w.t, order.domain))); err != nil || spec == nil || !(&certificateRecord{For: order.names}).isFor(siteNames(*spec)) {
			delete(wait, order.domain)
			continue
		}
		wait[order.domain] = order.at.Add(checkEvery)
		if order.until.After(wait[order.domain]) {
			wait[order.domain] = order.until
		}
	}
	certbot := w.s.certbot
	w.s.certbot = func(c sysruntest.Call) (sysrun.Result, error) {
		if name := strings.TrimPrefix(argument(c.Args, "--cert-name"), lineagePrefix); c.Args[0] == "certonly" && w.s.time.Before(wait[name]) {
			w.wrong("the agent orders for %s by itself, and has to wait until %s", name, wait[name].UTC().Format("2 Jan 15:04"))
		}
		return certbot(c)
	}
	w.s.tendCertificates(w.t.Context())
	w.s.certbot = certbot
}

type lineageInfo struct {
	names    []string
	notAfter time.Time
}

func (s *tlsServer) loadLineage(name string) *lineageInfo {
	data, err := os.ReadFile(s.at(letsencryptDir + "/live/" + name + "/fullchain.pem"))
	key, err2 := os.ReadFile(s.at(letsencryptDir + "/live/" + name + "/privkey.pem"))
	if err != nil || err2 != nil {
		return nil
	}
	leaf := leafOf(append(data, key...))
	if leaf == nil {
		return nil
	}
	return &lineageInfo{leaf.DNSNames, leaf.NotAfter}
}

// covers returns the names of a site that visitors reach over https without a warning, as it is on the disk.
func (w *tlsWalk) covers(first string) []string {
	spec, err := w.s.loadSpec(specPath(domain(w.t, first)))
	if err != nil || spec == nil {
		return nil
	}
	use, ok := w.s.usedCertificate(*spec)
	cert := w.s.loadCertificate(use.path)
	if !ok || !use.trusted || cert == nil {
		return nil
	}
	lacks := uncovered(cert, siteNames(*spec))
	return slices.DeleteFunc(siteNames(*spec), func(name string) bool { return slices.Contains(lacks, name) })
}

// keeps checks that a change which has not come through has taken no certificate from a name.
func (w *tlsWalk) keeps(when string) {
	for first, names := range w.kept {
		if spec, err := w.s.loadSpec(specPath(domain(w.t, first))); err != nil || spec == nil || spec.Fingerprint() != w.sites[first].Fingerprint() {
			continue // it has come through
		}
		now := w.covers(first)
		for _, name := range names {
			if !slices.Contains(now, name) {
				w.wrong("%s: %s of the site %s has lost its certificate, which is for %v", when, name, first, now)
			}
		}
	}
}

// owners checks that each name leads to the site that has it, and that no certificate is shared.
func (w *tlsWalk) owners(when string) {
	has := map[string]string{}
	if w.panel != "" {
		has[w.panel] = "the panel"
	}
	for first, spec := range w.sites {
		if first == w.panel {
			w.wrong("%s: %s is the domain of the panel and the first name of a site", when, first)
		}
		if stored, err := w.s.loadSpec(specPath(spec.Domain)); err != nil || stored == nil || stored.Fingerprint() != spec.Fingerprint() {
			w.wrong("%s: the settings of %s are %+v %v, want %+v", when, first, stored, err, spec)
		}
		if c, err := w.s.findCertified(spec.Domain); err != nil || c != nil && c.site == nil {
			w.wrong("%s: the certificates of %s are those of the panel: %v", when, first, err)
		}
		served, err := w.s.vhostNames(spec.Domain)
		if err != nil {
			w.t.Fatal(err)
		}
		slices.Sort(served)
		for _, name := range slices.Compact(served) {
			if other, ok := has[name]; ok {
				w.wrong("%s: %s leads to %s and to %s", when, name, other, first)
			}
			has[name] = first
		}
		for _, name := range siteNames(spec) {
			if has[name] != first {
				w.wrong("%s: %s does not lead to %s", when, name, first)
			}
		}
		if site, err := w.s.SiteCalled(spec.Name()); err != nil || site != spec.Domain {
			w.wrong("%s: a command about %s means %s, %v", when, spec.Name(), site, err)
		}
	}
	if left, _ := filepath.Glob(w.s.at(vhostDir + "/new~*")); len(left) > 0 {
		w.wrong("%s: nginx answers for names that nobody has: %q", when, left)
	}
}

// look checks what has to be true at every moment, once the loop has looked after everything.
func (w *tlsWalk) look(when string) {
	w.owners(when)
	for name, spec := range w.sites {
		use, ok := w.s.usedCertificate(spec)
		if !ok {
			w.wrong("%s: %s uses no certificate that the panel knows", when, name)
			continue
		}
		cert := w.s.loadCertificate(use.path)
		var lacks []string
		if cert != nil {
			lacks = uncovered(cert, siteNames(spec))
		}
		conf := w.s.read(vhostPath(spec.Domain))
		leads := strings.Contains(conf, "return 301 https://$host") || strings.Contains(conf, "return 301 https://"+spec.Name().String()) || strings.Contains(conf, "return 302 https://$host")
		if leads && (cert == nil || isSelfSigned(cert) || !w.s.time.Before(cert.NotAfter)) {
			w.wrong("%s: %s leads visitors to https with a certificate that browsers refuse: %v", when, name, use)
		}
		for _, one := range servedNames(spec) {
			if stays := strings.Contains(conf, "if ($host = "+one+") {"); leads && stays != slices.Contains(lacks, one) {
				w.wrong("%s: %s stays on http is %v, and its certificate lacks %v", when, one, stays, lacks)
			}
		}
		want := certificatePath(spec.Domain)
		switch spec.TLS.Mode {
		case api.TLSCustom:
			if w.uploaded[name] {
				want = customPath(spec.Domain)
			}
		case api.TLSLetsEncrypt:
			if c := w.s.loadCertificate(letsencryptPath(spec.Domain)); coversAny(c, servedNames(spec)) {
				want = letsencryptPath(spec.Domain)
			}
		}
		if use.path != want {
			w.wrong("%s: %s uses %s and not %s", when, name, use.path, want)
		}
		if trusted := cert != nil && !isSelfSigned(cert) && w.s.time.Before(cert.NotAfter); trusted && !leads && spec.Enabled {
			w.wrong("%s: %s has a certificate, and does not lead to https", when, name)
		}
		if state := w.s.status(spec); len(state.Drift) > 0 || state.Attention != "" {
			w.wrong("%s: %s: %+v", when, name, state)
		}
		// Nothing has been in the way for three days.
		if !w.good.IsZero() && w.s.time.Sub(w.good) > 72*time.Hour && spec.TLS.Mode == api.TLSLetsEncrypt {
			if use.path != letsencryptPath(spec.Domain) || len(lacks) > 0 || cert.NotAfter.Sub(w.s.time) < 20*24*time.Hour {
				w.wrong("%s: %s has no good certificate, although nothing was in the way since %s: %s, lacks %v", when, name, w.good.UTC().Format("2 Jan 15:04"), use.path, lacks)
			}
		}
	}
	for _, name := range []string{"a.test", "b.test"} {
		if _, ok := w.sites[name]; ok || name == w.panel {
			continue
		}
		for _, path := range []string{letsencryptDir + "/live/sp-" + name, letsencryptDir + "/renewal/sp-" + name + ".conf", tlsDir + "/" + name} {
			if ok, _ := w.s.exists(path); ok {
				w.wrong("%s: %s is left of %s", when, path, name)
			}
		}
	}
}

func (w *tlsWalk) allGood() bool {
	return w.s.refuse == "" && !slices.ContainsFunc(tlsNames, func(n string) bool { return w.s.records[n] != ownAddress })
}

func (w *tlsWalk) step() {
	pick := func(of ...string) string { return of[w.rnd.IntN(len(of))] }
	name := pick("a.test", "b.test")
	ctx := w.t.Context()
	var what string
	var do func() error
	effect, renames := func() {}, false // to another name, with the same kind of certificate
	switch k := w.rnd.IntN(16); {
	case k < 5:
		spec := staticSite(w.t, name)
		spec.TLS.Mode = pick(api.TLSLetsEncrypt, api.TLSLetsEncrypt, api.TLSLetsEncrypt, api.TLSSelfSigned, api.TLSCustom)
		for _, alias := range tlsNames {
			if strings.HasSuffix(alias, "."+name) && w.rnd.IntN(2) == 0 {
				spec.Aliases = append(spec.Aliases, domain(w.t, alias))
			}
		}
		if main := domain(w.t, pick(tlsNames...)); main != spec.Domain && w.rnd.IntN(2) == 0 { // it gets another name, or has it already
			spec.Main, spec.Aliases = main, slices.DeleteFunc(spec.Aliases, func(alias ident.Domain) bool { return alias == main })
			if w.rnd.IntN(2) == 0 {
				spec.Former = []ident.Domain{spec.Domain}
			}
		}
		spec.Access.HTTP3, spec.Access.MainDomainOnly = w.rnd.IntN(2) == 0, w.rnd.IntN(4) == 0
		spec.Enabled, spec.TLS.HSTS = w.rnd.IntN(5) > 0, w.rnd.IntN(2) == 0
		what = fmt.Sprintf("apply %s %v, former %v, %s", name, append([]ident.Domain{spec.Name()}, spec.Aliases...), spec.Former, spec.TLS.Mode)
		do = func() error { _, err := w.s.applyCertified(ctx, spec, quiet); return err }
		if was, ok := w.sites[name]; ok && was.Enabled && spec.Enabled {
			renames = was.Name() != spec.Name() && was.TLS.Mode == spec.TLS.Mode
		}
		effect = func() {
			if was, ok := w.sites[name]; ok && was.Name() != spec.Name() {
				w.renamed++
			}
			w.sites[name] = spec
		}
	case k == 5 && w.rnd.IntN(4) == 0:
		to := pick(tlsNames...)
		owner, err := w.s.nameOwner(domain(w.t, to))
		if err != nil {
			w.wrong("the panel asks for %s: %v", to, err)
		}
		if w.say("the panel wants %s, which belongs to %q", to, owner); owner != "" {
			return
		}
		self, err := SelfSigned([]string{to}, nil, w.s.time)
		if err != nil {
			w.t.Fatal(err)
		}
		w.panel = to
		w.s.write(SetupPath, `{"Domain":"`+to+`"}`)
		w.s.write(PanelVhost, "server_name "+to+";")
		w.s.write(PanelCertificate, string(self))
	case k < 8:
		of, to := pick(tlsNames...), pick(ownAddress, ownAddress, ownAddress, "203.0.113.5", "", "error")
		w.s.records[of] = to
		w.say("the DNS of %s is %q", of, to)
	case k == 8:
		w.s.refuse = pick("", "", "", "Detail: something is wrong", "a limit")
		w.limited = w.s.refuse == "a limit"
		w.say("certbot refuses: %q", w.s.refuse)
	case k < 11:
		names := []string{name}
		if spec, ok := w.sites[name]; ok { // it has to be for the present name
			names = []string{spec.Name().String()}
		}
		for _, alias := range tlsNames {
			if strings.HasSuffix(alias, "."+name) && !slices.Contains(names, alias) && w.rnd.IntN(3) > 0 {
				names = append(names, alias)
			}
		}
		days := time.Duration(5 + w.rnd.IntN(100))
		at := time.Until(w.s.time)
		chain, key := w.s.ca.issue(at-time.Hour, at+days*24*time.Hour, names...)
		what = fmt.Sprintf("upload a certificate for %v, good for %d days", names, days)
		do = func() error {
			res, err := w.s.uploadTLS(ctx, api.TLSUpload{Domain: domain(w.t, name), Certificate: chain, Key: key}, quiet)
			if err == nil && res.Refusal != "" {
				w.wrong("the upload was refused: %s", res.Refusal)
			}
			return err
		}
		effect = func() {
			spec := w.sites[name]
			spec.TLS.Mode = api.TLSCustom
			w.sites[name], w.uploaded[name] = spec, true
		}
	case k == 11:
		what = "delete " + name
		do = func() error { return w.s.DeleteSite(ctx, domain(w.t, name), DeleteOptions{WithoutBackup: true}, quiet) }
		effect = func() { delete(w.sites, name); delete(w.uploaded, name) }
	case k == 12:
		what = "order now for " + name
		do = func() error {
			_, err := w.s.issueTLS(ctx, api.SiteRef{Domain: domain(w.t, name)}, quiet)
			if err != nil {
				w.say("  %v", err)
			}
			return nil
		}
	default:
		d := time.Duration(1+w.rnd.IntN(40*24)) * time.Hour
		w.say("%d days pass", d/(24*time.Hour))
		if good := w.allGood(); !good {
			w.good = time.Time{}
		} else if w.good.IsZero() {
			w.good = w.s.time
		}
		w.pass(d)
		return
	}
	if good := w.allGood(); !good {
		w.good = time.Time{}
	} else if w.good.IsZero() || do != nil {
		w.good = w.s.time // a new alias or site needs its time as well
	}
	if do == nil {
		return
	}
	var points crashes
	if w.rnd.IntN(3) == 0 {
		points.watch(w.t, w.s.server, &fakeRestic{repos: map[string]*fakeRepo{}}, newMariaServer())
	}
	known := len(w.failed)
	w.kept = map[string][]string{}
	for first := range w.sites {
		if first != name || renames { // whoever chooses another kind of certificate has a self-signed one until it is there
			w.kept[first] = w.covers(first)
		}
	}
	err := do()
	w.s.before = nil
	w.say("%s: %v", what, err)
	if err != nil {
		w.keeps("after it was refused")
	}
	w.kept = nil
	if err != nil && !strings.Contains(err.Error(), "conflict") {
		w.wrong("%s: %v", what, err)
	}
	if len(points) > 0 && err == nil {
		i := w.rnd.IntN(len(points))
		point := points[i]
		w.say("  but the power has failed before %.120q", point.line)
		// Only the orders before that moment have happened.
		placed := 0
		for _, earlier := range points[:i] {
			if strings.Contains(earlier.line, "certonly") {
				placed++
			}
		}
		w.failed = w.failed[:min(len(w.failed), known+placed)]
		srv, _, _ := point.start(w.t)
		w.wire(srv)
		for i := known; i < len(w.failed); i++ {
			// The power may have failed before the agent could write down what it was told. Then it has nothing, or what it was told before.
			if r, err := w.s.loadRecord(domain(w.t, w.failed[i].domain)); err == nil && !r.Until.Equal(w.failed[i].until) {
				w.failed[i].until = time.Time{}
			}
		}
		w.s.time = w.s.time.Add(2 * time.Minute)
		// The panel repeats what was cut off.
		if err := do(); err != nil {
			w.wrong("%s, once more: %v", what, err)
		}
	}
	if err == nil {
		effect()
	}
	w.s.time = w.s.time.Add(time.Duration(1+w.rnd.IntN(50)) * time.Minute)
	w.tend()
	w.look("after " + what)
}

func TestRandomCertificates(t *testing.T) {
	orders, renamed := 0, 0
	randomtest.Each(t, 4, 1, func(t *testing.T, seed uint64) {
		synctest.Test(t, func(t *testing.T) {
			s := newTLS(t)
			w := &tlsWalk{t: t, s: s, sites: map[string]api.SiteSpec{}, uploaded: map[string]bool{}, rnd: rand.New(rand.NewPCG(seed, 11))}
			w.wire(s.server)
			for _, name := range tlsNames {
				s.records[name] = ownAddress
			}
			for range 40 {
				if w.step(); w.odd > 0 {
					return
				}
			}
			orders, renamed = orders+w.orders, renamed+w.renamed
		})
	})
	t.Logf("%d orders, %d other names", orders, renamed)
}
