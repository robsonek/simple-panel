package api

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// OpSiteHashPassword takes a SitePassword and returns a SitePasswordHash. It
	// changes nothing: the hash belongs in the AccessSpec of a site. The request has
	// a secret, so it must never go through the job queue.
	OpSiteHashPassword = "site.hash-password"

	// OpSiteCheckTarget takes a SiteTarget and returns a TargetVerdict. OpSiteApply refuses
	// the same targets, unless the site has the target already.
	OpSiteCheckTarget = "site.check-target"

	// OpSiteCloudflare takes a SiteRef and returns a CloudflareNames.
	OpSiteCloudflare = "site.cloudflare"

	// OpSiteCheckName takes a SiteName and returns a NameVerdict: whether a site can be called so. It only asks the DNS and Cloudflare
	// and changes nothing. OpSiteApply finds out the rest, and leaves the site as it is if there is no certificate for the name.
	OpSiteCheckName = "site.check-name"
)

// SiteName is a name that a site is to have. Site is its SiteSpec.Domain.
type SiteName struct{ Site, Name ident.Domain }

// NameVerdict says where a name leads.
type NameVerdict struct {
	State     string       // one of those below
	Owner     string       // for NameTaken: the name of the other site, or "" for the panel
	Addresses []netip.Addr // of the name
	Server    []netip.Addr // the public addresses of this server
}

// Values of NameVerdict.State.
const (
	NameHere         = "here"
	NameNowhere      = "nowhere"       // it has no address
	NameElsewhere    = "elsewhere"     // it leads to another address
	NameCloudflare   = "cloudflare"    // and so perhaps here
	NameNoCloudflare = "no cloudflare" // it leads to Cloudflare, which has no certificate for it
	NameUnknown      = "unknown"       // the DNS gave no answer, or this server does not know its public address
	NameTaken        = "taken"
)

const (
	MaxRedirects  = 100
	MaxBlockedIPs = 500
)

// AccessSpec restricts and redirects requests. The path of the challenges of
// Let's Encrypt is always exempt. A disabled site only observes CloudflareOnly
// and BlockedIPs, and answers everybody else with status 503.
type AccessSpec struct {
	Redirects []Redirect // at most MaxRedirects, each From once

	// MainDomainOnly sends the visitors of all aliases to the domain, with the path
	// and the query.
	MainDomainOnly bool

	// HTTP3 offers HTTP/3 as long as the site has a certificate that browsers trust.
	HTTP3 bool

	// CloudflareOnly closes connections that do not come from Cloudflare.
	CloudflareOnly bool

	BasicAuth  *BasicAuth     // nil if the site has no password
	BlockedIPs []netip.Prefix // at most MaxBlockedIPs, get status 403
}

// Redirect sends the requests for one path elsewhere.
type Redirect struct {
	From string // a path, without a query and not encoded
	To   string // a path or an http or https URL
	Code int    // 301 or 302
}

// BasicAuth is the user name and password that a browser asks for.
type BasicAuth struct {
	User string
	Hash string // from OpSiteHashPassword
}

type SitePassword struct{ Password string }

type SitePasswordHash struct{ Hash string }

// CloudflareNames tells which names of a site do not lead to Cloudflare.
type CloudflareNames struct {
	Elsewhere []NameAddresses
	Unknown   []string // the DNS gave no answer
}

// NameAddresses is where a name leads: nowhere if there are no addresses.
type NameAddresses struct {
	Name      string
	Addresses []netip.Addr
}

// Values of AccessError.Field.
const (
	FieldRedirects = "redirects"
	FieldBlocked   = "blocked"
	FieldUser      = "user"
)

// AccessError says what is wrong with an AccessSpec. Index is that of the entry in
// the list of Field.
type AccessError struct {
	Field  string
	Index  int
	Reason error // for the user
}

func (e *AccessError) Error() string {
	switch e.Field {
	case FieldRedirects:
		return fmt.Sprintf("redirect %d: %v", e.Index+1, e.Reason)
	case FieldBlocked:
		return fmt.Sprintf("blocked address %d: %v", e.Index+1, e.Reason)
	}
	return e.Reason.Error()
}

// Check returns the first thing that is wrong with the settings of a site that has
// these names, or nil.
func (s AccessSpec) Check(names []ident.Domain) *AccessError {
	from := map[string]bool{}
	next := map[string]string{} // where the site itself leads on
	for i, r := range s.Redirects {
		target, err := r.check(names)
		switch {
		case i >= MaxRedirects:
			err = ident.Rule("a site can have at most %d redirects", MaxRedirects)
		case err == nil && from[r.From]:
			err = ident.Rule("%s is redirected twice", r.From)
		}
		if err == nil && target != "" {
			// Browsers remember a circle even after it is gone. The paths before this one
			// have none, so this ends.
			circle := []string{r.From}
			for at, ok := target, true; ok && err == nil; at, ok = next[at] {
				if circle = append(circle, at); at == r.From {
					err = ident.Rule("it closes a circle: %s", strings.Join(circle, ", "))
				}
			}
			next[r.From] = target
		}
		if err != nil {
			return &AccessError{FieldRedirects, i, err}
		}
		from[r.From] = true
	}
	blocked := map[netip.Prefix]bool{}
	for i, network := range s.BlockedIPs {
		err := ident.CheckNetwork(network)
		switch {
		case i >= MaxBlockedIPs:
			err = ident.Rule("a site can block at most %d addresses and networks", MaxBlockedIPs)
		case err == nil && blocked[network]:
			err = ident.Rule("%s is given twice", network)
		}
		if err != nil {
			return &AccessError{FieldBlocked, i, err}
		}
		blocked[network] = true
	}
	if family := ident.CoveredFamily(s.BlockedIPs); family != "" {
		return &AccessError{FieldBlocked, len(s.BlockedIPs) - 1, ident.Rule("together these cover every %s address, so nobody with one could open the site", family)}
	}
	if s.BasicAuth != nil {
		if err := s.BasicAuth.check(); err != nil {
			return &AccessError{Field: FieldUser, Reason: err}
		}
	}
	return nil
}

const (
	maxRedirectFrom = 255
	maxRedirectTo   = 500
	challengePath   = "/.well-known/acme-challenge"
)

// These allow-lists have nothing that means something to nginx, not even within
// quotes: no $, quotes, backslashes, braces, semicolons and spaces.
var (
	redirectFrom = regexp.MustCompile(`^/[A-Za-z0-9/._~!*+,=:@&()-]*$`)
	redirectTo   = regexp.MustCompile(`^[A-Za-z0-9/._~!*+,=:@&()?#%\[\]-]+$`)
	badEncoding  = regexp.MustCompile(`%([^0-9A-Fa-f]|.[^0-9A-Fa-f]|.?$)`)
)

// check returns the path of the same site that the redirect leads to, or "" if it leads to
// another one.
func (r Redirect) check(names []ident.Domain) (target string, err error) {
	switch {
	case !strings.HasPrefix(r.From, "/"):
		return "", ident.Rule("the old path must begin with /")
	case strings.ContainsAny(r.From, "?#"):
		return "", ident.Rule("the old path must not have a ? or #; the query of a request does not matter")
	case !redirectFrom.MatchString(r.From):
		return "", ident.Rule("the old path can only have the letters a to z, digits and / . _ ~ ! * + , = : @ & ( ) -")
	case len(r.From) > maxRedirectFrom:
		return "", ident.Rule("the old path is longer than %d characters", maxRedirectFrom)
	case r.From != tidyPath(r.From):
		return "", ident.Rule("the old path must not have //, /./ or /../")
	case r.From == challengePath || strings.HasPrefix(r.From, challengePath+"/"):
		return "", ident.Rule("this path belongs to the certificates of Let's Encrypt")
	case r.Code != 301 && r.Code != 302:
		return "", ident.Rule("the code must be 301 or 302")
	case !redirectTo.MatchString(r.To):
		return "", ident.Rule("the new address must be a path or begin with http:// or https://, without spaces, quotes and $ ; { }. Write other characters encoded, such as %20, and international domains as xn--")
	case len(r.To) > maxRedirectTo:
		return "", ident.Rule("the new address is longer than %d characters", maxRedirectTo)
	case badEncoding.MatchString(r.To):
		return "", ident.Rule("a % in the new address must have two hexadecimal digits after it (0 to 9, A to F), as in %20")
	}
	host, target, err := splitTarget(r.To)
	if err != nil {
		return "", err
	}
	if host != "" && !slices.ContainsFunc(names, func(name ident.Domain) bool { return name.String() == host }) {
		return "", nil
	}
	if target == r.From {
		return "", ident.Rule("it leads to itself")
	}
	return target, nil
}

// LeadsElsewhere reports whether a redirect of a site leads to another name than its domain. An
// alias counts as another one: nobody knows whether its DNS leads to this server.
func (r Redirect) LeadsElsewhere(domain ident.Domain) bool {
	host, _, err := splitTarget(r.To)
	return err != nil || host != "" && host != domain.String()
}

// splitTarget returns the host that a redirect leads to, or "" if that is the site
// itself, and the path as nginx would see it.
func splitTarget(to string) (host, target string, err error) {
	u, err := url.Parse(to)
	switch {
	case err != nil:
		return "", "", ident.Rule("the new address is not valid")
	case strings.HasPrefix(to, "//"):
		return "", "", ident.Rule("the new address must begin with http:// or https:// if it leads to another site")
	case strings.HasPrefix(to, "/"):
		return "", tidyPath(u.Path), nil
	case u.Scheme != "http" && u.Scheme != "https" || u.Host == "":
		return "", "", ident.Rule("the new address must begin with /, http:// or https://")
	case u.User != nil:
		return "", "", ident.Rule("the new address must not have a user name or password")
	}
	port := u.Port()
	if _, err := ident.ParsePort(port); err != nil && port != "" || strings.HasSuffix(u.Host, ":") {
		return "", "", ident.Rule("the port in the new address must be a number from 1 to 65535")
	}
	host = u.Hostname()
	if _, err := netip.ParseAddr(host); err != nil {
		domain, err := ident.ParseDomain(host)
		if err != nil {
			return "", "", err
		}
		host = domain.String()
	}
	if port != "" && port != "80" && port != "443" {
		host += ":" + port // another server
	}
	return host, tidyPath(u.Path), nil
}

// tidyPath does what nginx does to a path before it looks at it.
func tidyPath(p string) string {
	tidy := path.Clean("/" + p)
	if tidy != "/" && (strings.HasSuffix(p, "/") || strings.HasSuffix(p, "/.") || strings.HasSuffix(p, "/..")) {
		tidy += "/"
	}
	return tidy
}

var (
	basicUser = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)

	// passwordHash is SHA-512 crypt with the usual number of rounds. nginx computes
	// it for every request, so nobody may choose another number.
	passwordHash = regexp.MustCompile(`^\$6\$[A-Za-z0-9./]{1,16}\$[A-Za-z0-9./]{86}$`)
)

func (b BasicAuth) check() error {
	if err := CheckSiteUser(b.User); err != nil {
		return err
	}
	if !passwordHash.MatchString(b.Hash) {
		return ident.Rule("the password is not hashed as expected")
	}
	return nil
}

// CheckSiteUser checks the user name that goes with the password of a site.
func CheckSiteUser(user string) error {
	if !basicUser.MatchString(user) {
		return ident.Rule("the user name must have 1 to 64 letters from a to z or A to Z, digits, . _ @ or -")
	}
	return nil
}

const minSitePassword, maxSitePassword = 8, 128

// CheckGatePassword is CheckSitePassword for the password in front of the panel, which needs to be
// longer: nothing but the speed of nginx keeps somebody from guessing it.
func CheckGatePassword(password string) error {
	if len(password) < minGatePassword {
		return ident.Rule("the password must have %d to %d characters", minGatePassword, maxSitePassword)
	}
	return CheckSitePassword(password)
}

const minGatePassword = 12

// CheckSitePassword checks a password for visitors of a site. The error does not
// repeat it. Browsers do not agree on how to send other characters.
func CheckSitePassword(password string) error {
	switch {
	case len(password) < minSitePassword || len(password) > maxSitePassword:
		return ident.Rule("the password must have %d to %d characters", minSitePassword, maxSitePassword)
	case strings.ContainsFunc(password, func(r rune) bool { return r < ' ' || r > '~' }):
		return ident.Rule("the password can only have the letters a to z, digits, spaces and the usual symbols")
	}
	return nil
}
