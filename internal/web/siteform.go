package web

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/publicsuffix"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// siteKind is a choice of the user: a kind of site, and for PHP also a preset.
type siteKind struct {
	Value string
	Label texts.Text
	Hint  string

	kind   api.SiteKind
	preset string
}

// The values are also in the attributes data-kinds of the form.
var siteKinds = []siteKind{
	{"php", texts.Of("common.kind_php"), "Suits most PHP code.", api.KindPHP, api.PresetGeneral},
	{"wordpress", texts.Verbatim("WordPress"), "Settings that suit WordPress. You upload it yourself: the panel does not install it.", api.KindPHP, api.PresetWordPress},
	{"laravel", texts.Verbatim("Laravel"), "PHP that runs only through index.php.", api.KindPHP, api.PresetLaravel},
	{"static", texts.Of("common.kind_static"), "HTML, images and other files. Nothing is executed.", api.KindStatic, ""},
	{"proxy", texts.Of("common.kind_proxy"), "Passes requests on to a program or another server.", api.KindProxy, ""},
}

// kindFields are the fields that the form shows only for some kinds, by the Value of
// the kind.
var kindFields = map[string][]string{
	"php":       {"php", "public_dir"},
	"wordpress": {"php", "public_dir"},
	"laravel":   {"php", "laravel_dir"},
	"static":    {"public_dir"},
	"proxy":     {"proxy", "any_certificate"},
}

const (
	defaultKind       = "php"
	defaultPublicDir  = "public"
	defaultLaravelDir = "current/public"
)

// defaultLimits apply to a site that starts to use PHP.
var defaultLimits = api.PHPSpec{MemoryMB: 256, UploadMB: 64, MaxExecSec: 60, MaxInputVars: 3000, MaxChildren: 5}

func kindOf(spec api.SiteSpec) siteKind {
	for _, k := range siteKinds {
		if k.kind == spec.Kind && (spec.PHP == nil || k.preset == spec.PHP.Preset) {
			return k
		}
	}
	return siteKind{Label: texts.Verbatim(string(spec.Kind))}
}

// siteForm is what the user entered about a site, or is to edit. The fields that
// a kind of site does not need can hold anything.
type siteForm struct {
	New     bool
	Domain  string // of a new site
	WWW     bool   // of a new site: add the alias that proposedAlias returns
	Aliases string
	Kind    string // Value of a siteKind
	PHP     string

	// Two fields, because their defaults differ and the form must work without
	// JavaScript.
	PublicDir, LaravelDir string

	Proxy          string
	AnyCertificate bool // of the target of a proxy
	Enabled        bool // of an existing site

	Errors     map[string]string // by field
	Hidden     []string          // see noteDifferences
	Versions   []string          // of PHP that are installed, oldest first
	NoVersions string            // why there are none
	// CannotClose says why the network of a new site is open, or is empty.
	CannotClose string
}

func readSiteForm(values url.Values) siteForm {
	return siteForm{
		Domain: values.Get("domain"), WWW: values.Has("www"), Aliases: values.Get("aliases"),
		Kind: values.Get("kind"), PHP: values.Get("php"), Proxy: values.Get("proxy"), AnyCertificate: values.Has("any_certificate"), Enabled: values.Has("enabled"),
		PublicDir: values.Get("public_dir"), LaravelDir: values.Get("laravel_dir"),
	}
}

// formOf returns the form for the settings of a site.
func formOf(spec api.SiteSpec) siteForm {
	form := siteForm{Kind: kindOf(spec).Value, PublicDir: defaultPublicDir, LaravelDir: defaultLaravelDir, Enabled: spec.Enabled}
	names := make([]string, len(spec.Aliases))
	for i, alias := range spec.Aliases {
		names[i] = alias.String()
	}
	form.Aliases = strings.Join(names, "\n")
	switch {
	case spec.Kind == api.KindProxy:
	case form.Kind == "laravel":
		form.LaravelDir = spec.PublicDir.String()
	default:
		form.PublicDir = spec.PublicDir.String()
	}
	if spec.PHP != nil {
		form.PHP = spec.PHP.Version.String()
	}
	if spec.Proxy != nil {
		form.Proxy, form.AnyCertificate = spec.Proxy.String(), spec.AnyCertificate
	}
	return form
}

// fill writes the form into spec. It leaves alone what the form does not have,
// such as the limits of PHP. If a field is wrong, it returns false and notes in
// Errors what is wrong with it.
func (f *siteForm) fill(spec *api.SiteSpec) bool {
	f.Errors = map[string]string{}
	refuse := func(field string, err error) { f.Errors[field] = sentence(err) }

	if f.New {
		domain, err := ident.ParseDomain(f.Domain)
		if err == nil && len(domain.String()) > api.MaxSiteDomain {
			err = fmt.Errorf("the domain of a site can have at most %d characters", api.MaxSiteDomain)
		}
		if err != nil {
			refuse("domain", err)
		}
		spec.Domain, spec.User = domain, ident.DeriveSiteUser(domain)
	}
	if err := f.fillAliases(spec); err != nil {
		refuse("aliases", err)
	} else if err := (api.AccessSpec{Redirects: spec.Access.Redirects}).Check(append([]ident.Domain{spec.Domain}, spec.Aliases...)); err != nil {
		// What leads to another site would lead to this one with a new alias.
		r := spec.Access.Redirects[err.Index]
		refuse("aliases", fmt.Errorf("with these names, the redirect from %s to %s cannot stay: %w. Change it in the Access tab first", r.From, r.To, err.Reason))
	}

	i := slices.IndexFunc(siteKinds, func(k siteKind) bool { return k.Value == f.Kind })
	if i < 0 {
		refuse("kind", errors.New("choose what the site is"))
		return false
	}
	kind := siteKinds[i]
	spec.Kind = kind.kind

	var err error
	field, dir := "public_dir", f.PublicDir
	switch {
	case kind.kind == api.KindProxy:
		dir = ""
	case kind.Value == "laravel":
		field, dir = "laravel_dir", f.LaravelDir
	}
	if spec.PublicDir, err = ident.ParsePublicDir(strings.TrimSpace(dir)); err != nil {
		refuse(field, err)
	}

	php := defaultLimits
	if spec.PHP != nil {
		php = *spec.PHP
	}
	spec.PHP = nil
	if kind.kind == api.KindPHP {
		php.Preset = kind.preset
		if php.Version, err = f.phpVersion(); err != nil {
			refuse("php", err)
		}
		spec.PHP = &php
	}

	spec.Proxy, spec.AnyCertificate = nil, false
	if kind.kind == api.KindProxy {
		target, err := ident.ParseProxyTarget(strings.TrimSpace(f.Proxy))
		if err != nil {
			refuse("proxy", err)
		}
		spec.Proxy = &target
		// Without https there is no certificate at all.
		spec.AnyCertificate = f.AnyCertificate && strings.HasPrefix(target.String(), "https://")
	}
	if !f.New {
		spec.Enabled = f.Enabled
	}
	return len(f.Errors) == 0
}

// noteDifferences notes at each field what typed has there instead, or in Hidden if
// the form shows the field only for another kind. It leaves out the fields that do not
// belong to the kind in typed.
func (f *siteForm) noteDifferences(typed siteForm) {
	f.Errors = map[string]string{}
	note := func(field, now, had string) {
		if had = strings.TrimSpace(had); had == now {
			return
		}
		if had == "" {
			f.Errors[field] = "Your form had nothing here."
		} else {
			f.Errors[field] = "Your form had: " + had
		}
	}
	list := func(names string) string { return strings.Join(strings.Fields(names), ", ") }
	note("aliases", list(f.Aliases), list(typed.Aliases))
	if typed.Enabled != f.Enabled {
		f.Errors["enabled"] = "Your form had the site " + map[bool]string{true: "enabled", false: "disabled"}[typed.Enabled] + "."
	}
	i := slices.IndexFunc(siteKinds, func(k siteKind) bool { return k.Value == typed.Kind })
	if i < 0 {
		return
	}
	kind := siteKinds[i]
	if typed.Kind != f.Kind {
		f.Errors["kind"] = "Your form had: " + texts.InEnglish(kind.Label)
	}
	// A field that both kinds have is visible.
	shown := kindFields[f.Kind]
	compare := func(field, label, now, had string) {
		if slices.Contains(shown, field) {
			note(field, now, had)
		} else {
			f.Hidden = append(f.Hidden, label+": "+cmp.Or(strings.TrimSpace(had), "nothing"))
		}
	}
	for _, field := range kindFields[kind.Value] {
		switch field {
		case "php":
			compare(field, "PHP version", f.PHP, typed.PHP)
		case "public_dir":
			compare(field, "Public directory", f.PublicDir, typed.PublicDir)
		case "laravel_dir":
			compare(field, "Public directory of Laravel", f.LaravelDir, typed.LaravelDir)
		case "proxy":
			compare(field, "Forward requests to", f.Proxy, typed.Proxy)
		case "any_certificate":
			switch {
			case !slices.Contains(shown, field) && typed.AnyCertificate:
				f.Hidden = append(f.Hidden, "Accept any certificate: yes")
			case slices.Contains(shown, field) && typed.AnyCertificate != f.AnyCertificate:
				f.Errors[field] = "Your form had this " + map[bool]string{true: "turned on", false: "turned off"}[typed.AnyCertificate] + "."
			}
		}
	}
}

func (f *siteForm) fillAliases(spec *api.SiteSpec) error {
	spec.Aliases = nil
	if proposed, ok := f.proposedAlias(); ok && f.WWW {
		spec.Aliases = append(spec.Aliases, proposed)
	}
	for name := range strings.FieldsFuncSeq(f.Aliases, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' }) {
		alias, err := ident.ParseDomain(name)
		if err != nil {
			return err
		}
		if alias != spec.Domain && !slices.Contains(spec.Aliases, alias) {
			spec.Aliases = append(spec.Aliases, alias)
		}
	}
	if len(spec.Aliases) > api.MaxAliases {
		return fmt.Errorf("a site can have at most %d aliases", api.MaxAliases)
	}
	return nil
}

func (f *siteForm) phpVersion() (ident.PHPVersion, error) {
	switch {
	case f.PHP == "":
		return ident.PHPVersion{}, errors.New("choose a PHP version")
	case len(f.Versions) > 0 && !slices.Contains(f.Versions, f.PHP):
		return ident.PHPVersion{}, fmt.Errorf("PHP %s is not installed on this server", f.PHP)
	}
	return ident.ParsePHPVersion(f.PHP)
}

// taken notes at its field that a name of the site belongs to another one. It
// returns false for any other error.
func (f *siteForm) taken(err error, spec api.SiteSpec) bool {
	var taken *store.ErrDomainTaken
	if !errors.As(err, &taken) {
		return false
	}
	f.Errors = map[string]string{f.fieldOf(taken.Name, spec): taken.Error() + "."} // begins with a name, so no sentence
	return true
}

// fieldOf returns the field of the form that a name of the site comes from.
func (f *siteForm) fieldOf(name ident.Domain, spec api.SiteSpec) string {
	proposed, ok := f.proposedAlias()
	switch {
	case name == spec.Domain:
		return "domain"
	case ok && f.WWW && name == proposed:
		return "www"
	}
	return "aliases"
}

// proposedAlias returns the www. name of a new site. A subdomain gets none, as
// nobody expects www.shop.example.com.
func (f *siteForm) proposedAlias() (alias ident.Domain, ok bool) {
	domain, err := ident.ParseDomain(f.Domain)
	if err != nil {
		return ident.Domain{}, false
	}
	registrable, err := publicsuffix.EffectiveTLDPlusOne(domain.String())
	if err != nil || registrable != domain.String() {
		return ident.Domain{}, false
	}
	alias, err = ident.ParseDomain("www." + registrable)
	return alias, err == nil
}

// ProposedAlias is proposedAlias for the page, "" if there is none.
func (f siteForm) ProposedAlias() string {
	alias, _ := f.proposedAlias()
	return alias.String()
}

// Subdomain reports whether the domain is complete and gets no www. name.
func (f siteForm) Subdomain() bool {
	_, err := ident.ParseDomain(f.Domain)
	return err == nil && f.ProposedAlias() == ""
}

type option struct {
	Value    string
	Label    any // a text, or a string as long as the page has not moved into the files
	Selected bool
}

// PHPOptions returns the versions to choose from. A site keeps its version on
// offer even if it is not installed, or not known to be.
func (f siteForm) PHPOptions() []option {
	selected := f.PHP
	if (f.New || selected == "") && !slices.Contains(f.Versions, selected) && len(f.Versions) > 0 {
		selected = f.Versions[len(f.Versions)-1]
		if v := ident.DefaultPHP().String(); slices.Contains(f.Versions, v) {
			selected = v
		}
	}
	var options []option
	if !f.New && selected != "" && !slices.Contains(f.Versions, selected) {
		label := selected
		if len(f.Versions) > 0 {
			label += " (not installed)"
		}
		options = append(options, option{selected, label, true})
	}
	for _, v := range f.Versions {
		options = append(options, option{v, v, v == selected})
	}
	return options
}
