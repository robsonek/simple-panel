package agent

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const (
	certbot    = "/usr/bin/certbot"
	systemdCat = "/usr/bin/systemd-cat"

	// certbotLog is how journalctl finds the output of certbot.
	certbotLog = "simple-panel-certbot"

	letsencryptDir = "/etc/letsencrypt"
	lineagePrefix  = "sp-" // of the names that certbot has for certificates of the panel
	renewalHook    = letsencryptDir + "/renewal-hooks/deploy/simple-panel"

	// acmeServerFile has the address of another ACME server than that of Let's
	// Encrypt, for example of its staging environment. Only root can create it.
	acmeServerFile = configDir + "/acme-server"
	defaultACME    = "https://acme-v02.api.letsencrypt.org/directory"

	// maxCertifiedName is what certbot can make file names of.
	maxCertifiedName = 240

	orderLimit = 3 * time.Minute // for one run of certbot

	recordDir = stateDir + "/tls"

	refusedFor = 24 * time.Hour

	// longestRefusal is how long a time that Let's Encrypt has named counts at most.
	// The longest of its limits is about a week.
	longestRefusal = 8 * 24 * time.Hour
)

// certificateRecord is what the agent remembers about the orders for a site or
// the panel. It has to survive a restart, or the orders of the agent would come
// as fast again as after the first failure.
type certificateRecord struct {
	Checked time.Time
	Names   []nameCheck // as they were then

	// What follows is about the last order, if it failed or if nobody has seen its end.
	Tried    time.Time
	For      []string  // the names that the certificate was to have in the end. Without them, it was for the present ones
	Failures int       // in a row. Those of orders that somebody asked for are at most one of them
	Error    string    // "" if it did not fail
	Until    time.Time // Let's Encrypt refuses orders until then, if it has said so

	// Refused are aliases that made an order fail, and when. The loop leaves them
	// out for refusedFor, so that the other names get their certificate.
	Refused map[string]refusedName `json:",omitempty"`
}

type refusedName struct {
	At     time.Time
	Reason string
}

func recordPath(domain ident.Domain) string {
	return filepath.Join(recordDir, domain.String()+".json")
}

func (a *Agent) loadRecord(domain ident.Domain) (*certificateRecord, error) {
	r := new(certificateRecord)
	data, err := os.ReadFile(a.at(recordPath(domain)))
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("%s: %w", recordPath(domain), err)
	}
	// The clock was wrong then. What it says about the future would block orders for
	// as long. Until is by the clock of Let's Encrypt.
	now := a.now()
	if now.Before(r.Tried) {
		r.Tried = time.Time{}
	} else if r.Tried.IsZero() && r.Failures > 0 {
		r.Tried = r.Checked // a record from before 0.7 does not say it like this
	}
	maps.DeleteFunc(r.Refused, func(_ string, refused refusedName) bool { return now.Before(refused.At) })
	if now.Before(r.Checked) {
		r.Checked = time.Time{}
	}
	return r, nil
}

func (a *Agent) saveRecord(domain ident.Domain, r *certificateRecord) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := a.ensureDir(recordDir, 0o700, 0, 0); err != nil {
		return err
	}
	return a.writeFile(file{path: recordPath(domain), data: append(data, '\n'), mode: 0o600})
}

// succeeded forgets all about the last failure.
func (r *certificateRecord) succeeded() {
	r.Tried, r.For, r.Failures, r.Error, r.Until = time.Time{}, nil, 0, "", time.Time{}
}

// isFor reports whether the last failure is about these names. A save that changes them orders anyway. This is for the
// loop, if that order had to wait for the DNS or for certbot.
func (r *certificateRecord) isFor(names []string) bool {
	return len(r.For) == 0 || sameNames(r.For, names)
}

// sameNames reports whether these are the same names, in any order.
func sameNames(x, y []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(x)), slices.Sorted(slices.Values(y)))
}

// recordedDomains returns the domains that there are records of.
func (a *Agent) recordedDomains() ([]ident.Domain, error) {
	paths, err := filepath.Glob(a.at(recordDir + "/*.json"))
	if err != nil {
		return nil, err
	}
	var domains []ident.Domain
	for _, path := range paths {
		if domain, err := ident.ParseDomain(strings.TrimSuffix(filepath.Base(path), ".json")); err == nil {
			domains = append(domains, domain)
		}
	}
	return domains, nil
}

// nextByItself returns when there is the next order for these names without somebody who
// asks for it: after each failure in a row the agent waits twice as long, for up to a day,
// and always until the time that Let's Encrypt has named. Let's Encrypt stops to serve
// accounts whose orders fail for weeks. Other names than those of the last order wait for
// nothing, and neither does an order that somebody asks for: if Let's Encrypt refuses it,
// he reads its own answer.
func (r *certificateRecord) nextByItself(now time.Time, names []string) time.Time {
	if r.Failures == 0 || !r.isFor(names) {
		return time.Time{}
	}
	var next time.Time
	if !r.Tried.IsZero() {
		next = r.Tried.Add(min(checkEvery<<min(r.Failures-1, 10), 24*time.Hour))
	}
	if r.Until.After(next) {
		next = r.Until
	}
	if !next.After(now) {
		return time.Time{}
	}
	return next
}

// orderError is why there is no certificate.
type orderError struct {
	message string
	free    bool              // nobody was asked for one, so it does not count
	names   map[string]string // the reason by name, if some of them are the reason
	until   time.Time         // see certificateRecord.Until
}

func (e *orderError) Error() string { return e.message }

func lineageName(domain ident.Domain) string { return lineagePrefix + domain.String() }

func renewalConf(domain ident.Domain) string {
	return letsencryptDir + "/renewal/" + lineageName(domain) + ".conf"
}

// lineage is what certbot has for a domain.
type lineage struct {
	exists  bool // completely
	server  string
	webroot string
	// What kind of key it gets, "" for what nobody has chosen.
	keyType, curve, rsaSize string
}

// readLineage reads the configuration for renewals. certbot creates that file
// empty, and fills it in after all others of the lineage.
func (a *Agent) readLineage(domain ident.Domain) (lineage, error) {
	data, err := os.ReadFile(a.at(renewalConf(domain)))
	if errors.Is(err, fs.ErrNotExist) {
		return lineage{}, nil
	}
	if err != nil {
		return lineage{}, err
	}
	var l lineage
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(line, "=")
		switch value = strings.TrimSpace(value); strings.TrimSpace(key) {
		case "fullchain":
			l.exists = true
		case "server":
			l.server = value
		case "webroot_path":
			l.webroot = strings.TrimSuffix(value, ",")
		case "key_type":
			l.keyType = value
		case curveOption:
			l.curve = value
		case "rsa_key_size":
			l.rsaSize = value
		}
	}
	return l, nil
}

// certificateCurve is that of the keys of certificates. Let's Encrypt recommends it since
// December 2026, and certbot 4 would take P-256.
const certificateCurve = "secp384r1"

// certbotOwnLock is the file, below letsencryptDir, that certbot locks while it works.
const certbotOwnLock = "/.certbot.lock"

// curveOption is the line with which certbot remembers the curve of a certificate. It only
// writes it if somebody has asked for one.
const curveOption = "elliptic_curve"

// strengthenKeys has certbot use certificateCurve from the next renewal on for certificates that
// were ordered before the agent asked for it. Nothing is renewed for this. Where a curve is named
// already, or the key is not an elliptic one, somebody wanted it that way.
func (a *Agent) strengthenKeys(ctx context.Context, domains []ident.Domain) error {
	var errs []error
	for _, domain := range domains {
		if data, err := a.withCurve(domain); err != nil || data == nil {
			errs = append(errs, err)
			continue
		}
		if err := a.strengthenKey(ctx, domain); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", domain, err))
		}
	}
	return errors.Join(errs...)
}

func (a *Agent) strengthenKey(ctx context.Context, domain ident.Domain) error {
	release, err := a.acquireWithin(ctx, certbotLock, time.Second)
	if err != nil {
		return nil // the next round does it
	}
	defer release()
	// Its timer runs it without our lock, and would write the file as it was before.
	unlock, err := a.lockCertbot()
	if err != nil || unlock == nil {
		return err // or the next round does it
	}
	defer unlock()
	data, err := a.withCurve(domain)
	if err != nil || data == nil {
		return err
	}
	return a.writeFile(file{path: renewalConf(domain), data: data, mode: 0o644})
}

// lockCertbot keeps certbot from working until release is called, in the way of certbot itself. It
// returns nil if certbot is at work.
func (a *Agent) lockCertbot() (release func(), err error) {
	path := a.at(letsencryptDir + certbotOwnLock)
	f, err := lockOpenFile(path, 0o600)
	if err != nil || f == nil {
		return nil, err
	}
	// Whoever gives the lock back deletes the file before. So the one that was opened may be gone,
	// and then its lock keeps nobody out.
	mine, err := f.Stat()
	if err == nil {
		var there os.FileInfo
		if there, err = os.Stat(path); err == nil && os.SameFile(mine, there) {
			return func() {
				_ = os.Remove(path) // an empty file that is left does no harm
				f.Close()
			}, nil
		}
	}
	f.Close()
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return nil, err
}

// withCurve returns the configuration for the renewals of a certificate with certificateCurve in
// it, or nil if it is to stay as it is.
func (a *Agent) withCurve(domain ident.Domain) ([]byte, error) {
	if own, err := a.ownLineage(domain); err != nil || !own {
		return nil, err
	}
	conf, err := os.ReadFile(a.at(renewalConf(domain)))
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	added := false
	for line := range strings.Lines(string(conf)) {
		out.WriteString(line)
		key, value, _ := strings.Cut(line, "=")
		switch strings.TrimSpace(key) {
		case curveOption:
			return nil, nil
		case "key_type":
			if strings.TrimSpace(value) != "ecdsa" || !strings.HasSuffix(line, "\n") {
				return nil, nil
			}
			out.WriteString(curveOption + " = " + certificateCurve + "\n")
			added = true
		}
	}
	if !added {
		return nil, nil
	}
	return []byte(out.String()), nil
}

// keyOptions are the options of certbot for the key of a certificate. What somebody has chosen for
// it with certbot stays when the panel orders it anew, for example with another name.
func (l lineage) keyOptions() []string {
	if l.keyType == "rsa" {
		options := []string{"--key-type", "rsa"}
		if l.rsaSize != "" {
			options = append(options, "--rsa-key-size", l.rsaSize)
		}
		return options
	}
	return []string{"--key-type", "ecdsa", "--elliptic-curve", cmp.Or(l.curve, certificateCurve)}
}

// removeHalfLineage deletes what is left of an order that was killed while certbot
// created its files. certbot would refuse the name for ever.
func (a *Agent) removeHalfLineage(domain ident.Domain) error {
	l, err := a.readLineage(domain)
	if err != nil || l.exists {
		return err
	}
	var errs []error
	for _, path := range lineageFiles(domain) {
		errs = append(errs, os.RemoveAll(a.at(path)))
	}
	return errors.Join(errs...)
}

// lineageFiles are all places where certbot keeps something about a domain, that
// by which it knows of the others last.
func lineageFiles(domain ident.Domain) []string {
	name := lineageName(domain)
	return []string{letsencryptDir + "/live/" + name, letsencryptDir + "/archive/" + name, renewalConf(domain)}
}

// acmeServer returns the address of the ACME server.
func (a *Agent) acmeServer() (string, error) {
	info, err := os.Lstat(a.at(acmeServerFile))
	if errors.Is(err, fs.ErrNotExist) {
		return defaultACME, nil
	}
	if err != nil {
		return "", err
	}
	uid, _ := a.owner(0, 0)
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || !info.Mode().IsRegular() || int(st.Uid) != uid || info.Mode().Perm()&0o022 != 0 {
		return "", &orderError{message: acmeServerFile + " must be a file that only root can change", free: true}
	}
	data, err := os.ReadFile(a.at(acmeServerFile))
	if err != nil {
		return "", err
	}
	address := strings.TrimSpace(string(data))
	if u, err := url.Parse(address); err != nil || u.Scheme != "https" || u.Host == "" || strings.ContainsAny(address, " \t\n") {
		return "", &orderError{message: acmeServerFile + " must have one address that begins with https://", free: true}
	}
	return address, nil
}

//go:embed templates/cert-renewed.sh
var renewalHookScript []byte

func hookFile() file { return file{path: renewalHook, data: renewalHookScript, mode: 0o755} }

// ensureRenewalHook has certbot call the panel after a renewal. The package does
// not ship the file, because sites outlive the panel.
func (a *Agent) ensureRenewalHook(ctx context.Context) error {
	hook := hookFile()
	// What somebody has changed stays: the loop also finds what certbot has renewed.
	if due, err := a.mustWrite(gently(ctx), &hook); err != nil || !due {
		return err
	}
	if err := os.MkdirAll(a.at(filepath.Dir(renewalHook)), 0o755); err != nil {
		return err
	}
	return a.writeFile(hook)
}

// runCertbot orders a certificate for exactly these names. The caller has
// certbotLock.
func (a *Agent) runCertbot(ctx context.Context, domain ident.Domain, names []string, server, email string, replace bool) error {
	if ok, err := a.exists(certbot); err != nil {
		return err
	} else if !ok {
		return &orderError{message: "certbot is not installed on this server", free: true}
	}
	// One that a killed agent has left behind may still run.
	busy := &orderError{message: "certbot is busy with another certificate", free: true}
	if locked, err := a.locked(letsencryptDir + certbotOwnLock); err != nil {
		return err
	} else if locked {
		return busy
	}
	if err := errors.Join(a.removeHalfLineage(domain), a.ensureRenewalHook(ctx)); err != nil {
		return err
	}
	present, err := a.readLineage(domain)
	if err != nil {
		return err
	}
	args := []string{"certonly", "--non-interactive", "--agree-tos"}
	if email != "" {
		args = append(args, "--email="+email) // in one word, whatever it begins with
	} else {
		args = append(args, "--register-unsafely-without-email")
	}
	args = append(args, "--webroot", "--webroot-path", acmeDir, "--cert-name", lineageName(domain), "--server", server,
		// Without a hook: certbot would call the panel, which has the lock that the
		// hook waits for.
		"--keep-until-expiring", "--renew-with-new-domains", "--no-directory-hooks")
	args = append(args, present.keyOptions()...)
	if replace {
		args = append(args, "--force-renewal")
	}
	for _, name := range names {
		args = append(args, "-d", name)
	}
	ctx, cancel := context.WithTimeout(ctx, orderLimit)
	defer cancel()
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: certbot, Args: args})
	output := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
	a.toJournal(ctx, certbotLog, output)
	var exit *sysrun.ExitError
	switch {
	case err == nil:
		return nil
	case strings.Contains(output, "Another instance of Certbot is already running"):
		return busy
	case errors.As(err, &exit):
		return explainCertbot(output)
	case errors.Is(err, context.DeadlineExceeded):
		return &orderError{message: fmt.Sprintf("certbot did not finish within %d minutes", int(orderLimit.Minutes()))}
	}
	return err
}

// toJournal writes text to the journal, one entry per line.
func (a *Agent) toJournal(ctx context.Context, identifier, text string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := a.run.Run(ctx, sysrun.Cmd{Path: systemdCat, Args: []string{"--identifier=" + identifier}, Stdin: strings.NewReader(text + "\n")}); err != nil {
		slog.Warn("cannot write to the journal", "error", err)
	}
}

var (
	challengeFailure = regexp.MustCompile(`(?m)^\s*Domain:\s*(\S+)\s*\n\s*Type:\s*(\S+)\s*\n\s*Detail:\s*(.*)$`)

	// What Let's Encrypt says about its limits is in ratelimits/limiter.go of Boulder, its program, and "Your account" in
	// wfe2/wfe.go. certbot prints it as it is, on a line of its own and without the type of the error.
	limitWords = regexp.MustCompile(`(?m)^.*(?:too many (?:certificates|failed authorizations|new orders|new registrations)\b|Your account is temporarily prevented from requesting certificates\b).*$`)
	retryAfter = regexp.MustCompile(`retry after (\d{4}-\d\d-\d\d \d\d:\d\d:\d\d) UTC`)

	// otherWords is any other answer of the ACME server. If certbot has met an error of its own instead, that begins with the
	// name of a class: "ValueError: ...".
	otherWords = regexp.MustCompile(`(?m)^An unexpected error occurred:\n(.+)$`)
	className  = regexp.MustCompile(`^[\w.]+: `)
)

// explainCertbot turns the output of a failed certbot into a short message. If
// single names are the reason, it returns what is wrong with each.
func explainCertbot(output string) *orderError {
	var reasons []string
	failures := challengeFailure.FindAllStringSubmatch(output, -1)
	names := map[string]string{}
	for _, m := range failures {
		name, detail := m[1], strings.TrimSuffix(tail(m[3]), ".")
		if len(detail) > 300 {
			detail = strings.ToValidUTF8(detail[:300], "") + "..."
		}
		var reason string
		switch m[2] {
		case "dns":
			reason = fmt.Sprintf("Let's Encrypt found no usable DNS record for %s.", name)
		case "connection":
			reason = fmt.Sprintf("Let's Encrypt could not connect to %s on port 80. A firewall, for example that of your provider, may block it.", name)
		case "unauthorized":
			reason = fmt.Sprintf("Let's Encrypt got another answer from %s than this server gives. Another server or a proxy may answer for it.", name)
		case "caa":
			reason = fmt.Sprintf("The CAA record of %s does not allow Let's Encrypt to issue certificates.", name)
		default:
			reason = fmt.Sprintf("Let's Encrypt refused %s: %s.", name, detail)
		}
		names[name] = reason
		reasons = append(reasons, reason)
	}
	if more := len(reasons) - 3; more > 0 {
		reasons = append(reasons[:3], fmt.Sprintf("There are %d more names with a problem.", more))
	}
	if len(reasons) > 0 {
		return &orderError{message: strings.Join(reasons, " "), names: names}
	}
	if words := limitWords.FindString(output); words != "" {
		return refusedByLimit(words)
	}
	return &orderError{message: explainOutput(output)}
}

// refusedByLimit is for what Let's Encrypt says about one of its limits.
func refusedByLimit(words string) *orderError {
	refused := &orderError{message: "Let's Encrypt itself refuses this for now"}
	if m := retryAfter.FindStringSubmatch(words); m != nil {
		if until, err := time.Parse(time.DateTime, m[1]); err == nil {
			refused.until = until
			shown := until.Add(time.Minute - time.Second).Truncate(time.Minute) // never too early
			refused.message += ", until " + shown.Format("2 Jan 2006, 15:04 UTC")
		}
	}
	refused.message += ". Its words: " + quoted(words)
	return refused
}

// quoted makes the words of an ACME server fit into a message. They can end with an address that somebody has to open, so nothing
// stands behind them.
func quoted(words string) string {
	const most = 1500
	if words = tail(words[:min(len(words), most)]); len(words) >= most {
		words += "... All of it is in the journal of the server: journalctl -t " + certbotLog
	}
	return words
}

// explainOutput is for failures that are not about single names.
func explainOutput(output string) string {
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(output, part) })
	}
	switch {
	case has("There were too many requests of a given type"): // what certbot says if the answer has the type alone
		return "Let's Encrypt itself refuses this for now, and does not say until when."
	case has("Cannot issue for", "forbidden by policy", "policy forbids", "rejectedIdentifier", "will not issue certificates for"):
		return "Let's Encrypt does not issue certificates for these names."
	case has("contact email", "invalidContact", "is not a valid e-mail address", "invalid email"):
		return "Let's Encrypt does not accept the e-mail address of the panel. The page Server can change it."
	case has("Max retries exceeded", "Connection refused", "Name or service not known", "Temporary failure in name resolution", "NewConnectionError", "Read timed out"):
		return "This server cannot reach Let's Encrypt."
	case has("internal error", "down for maintenance", "serverInternal"):
		return "Let's Encrypt has a problem of its own at the moment."
	}
	if m := otherWords.FindStringSubmatch(output); m != nil && !className.MatchString(m[1]) {
		return "Let's Encrypt says: " + quoted(m[1])
	}
	return "certbot failed. What it said is in the journal of the server: journalctl -t " + certbotLog
}

// deleteLineage has certbot forget a certificate. The caller has certbotLock.
func (a *Agent) deleteLineage(ctx context.Context, domain ident.Domain) error {
	left := false
	for _, path := range lineageFiles(domain) {
		ok, err := a.exists(path)
		if err != nil {
			return err
		}
		left = left || ok
	}
	if !left {
		return nil
	}
	l, err := a.readLineage(domain)
	if err != nil {
		return err
	}
	if !l.exists {
		if locked, err := a.locked(letsencryptDir + certbotOwnLock); err != nil || locked {
			return errors.Join(err, errors.New("certbot is at work"))
		}
		return a.removeHalfLineage(domain)
	}
	if l.webroot != acmeDir {
		return nil // somebody else has ordered it
	}
	if ok, err := a.exists(certbot); err != nil || !ok {
		return errors.Join(err, errors.New("certbot is not installed"))
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err = a.run.Run(ctx, sysrun.Cmd{Path: certbot, Args: []string{"delete", "--non-interactive", "--cert-name", lineageName(domain)}})
	return withStderr(err)
}
