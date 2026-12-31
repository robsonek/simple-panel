package web

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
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
	Hint  texts.Text

	kind   api.SiteKind
	preset string
}

// The values are also in the attributes data-kinds of the form.
var siteKinds = []siteKind{
	{"php", texts.Of("common.kind_php"), texts.Of("site_blocks.php_hint"), api.KindPHP, api.PresetGeneral},
	{"wordpress", texts.Verbatim("WordPress"), texts.Of("site_blocks.wordpress_hint"), api.KindPHP, api.PresetWordPress},
	{"laravel", texts.Verbatim("Laravel"), texts.Of("site_blocks.laravel_hint"), api.KindPHP, api.PresetLaravel},
	{"static", texts.Of("common.kind_static"), texts.Of("site_blocks.static_hint"), api.KindStatic, ""},
	{"proxy", texts.Of("common.kind_proxy"), texts.Of("site_blocks.proxy_hint"), api.KindProxy, ""},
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

	Errors     map[string]texts.Text // by field
	Hidden     []texts.Text          // see noteDifferences
	Versions   []string              // of PHP that are installed, oldest first
	NoVersions texts.Text            // why there are none
	// CannotClose says why no site can be created at present, or is nil.
	CannotClose texts.Text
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
	f.Errors = map[string]texts.Text{}
	refuse := func(field string, why texts.Text) { f.Errors[field] = why }

	if f.New {
		domain, err := ident.ParseDomain(f.Domain)
		switch {
		case err != nil:
			refuse("domain", ruleText(err))
		case len(domain.String()) > api.MaxSiteDomain:
			refuse("domain", texts.Of("site_blocks.domain_too_long", "n", api.MaxSiteDomain))
		}
		spec.Domain, spec.User = domain, ident.DeriveSiteUser(domain)
	}
	if why := f.fillAliases(spec); why != nil {
		refuse("aliases", why)
	} else if err := (api.AccessSpec{Redirects: spec.Access.Redirects}).Check(spec.Names()); err != nil {
		// What leads to another site would lead to this one with a new alias.
		r := spec.Access.Redirects[err.Index]
		refuse("aliases", texts.Of("site_blocks.redirect_in_the_way", "from", r.From, "to", r.To, "reason", ruleText(err.Reason)))
	}

	i := slices.IndexFunc(siteKinds, func(k siteKind) bool { return k.Value == f.Kind })
	if i < 0 {
		refuse("kind", texts.Of("site_blocks.choose_kind"))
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
		refuse(field, ruleText(err))
	}

	php := defaultLimits
	if spec.PHP != nil {
		php = *spec.PHP
	}
	spec.PHP = nil
	if kind.kind == api.KindPHP {
		php.Preset = kind.preset
		var why texts.Text
		if php.Version, why = f.phpVersion(); why != nil {
			refuse("php", why)
		}
		spec.PHP = &php
	}

	spec.Proxy, spec.AnyCertificate = nil, false
	if kind.kind == api.KindProxy {
		target, err := ident.ParseProxyTarget(strings.TrimSpace(f.Proxy))
		if err != nil {
			refuse("proxy", ruleText(err))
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
	f.Errors = map[string]texts.Text{}
	note := func(field, now, had string) {
		if had = strings.TrimSpace(had); had == now {
			return
		}
		if had == "" {
			f.Errors[field] = texts.Of("site_blocks.you_had_nothing")
		} else {
			f.Errors[field] = texts.Of("site_blocks.you_had", "value", had)
		}
	}
	list := func(names string) string { return strings.Join(strings.Fields(names), ", ") }
	note("aliases", list(f.Aliases), list(typed.Aliases))
	if typed.Enabled != f.Enabled {
		if f.Errors["enabled"] = texts.Of("site_blocks.you_had_disabled"); typed.Enabled {
			f.Errors["enabled"] = texts.Of("site_blocks.you_had_enabled")
		}
	}
	i := slices.IndexFunc(siteKinds, func(k siteKind) bool { return k.Value == typed.Kind })
	if i < 0 {
		return
	}
	kind := siteKinds[i]
	if typed.Kind != f.Kind {
		f.Errors["kind"] = texts.Of("site_blocks.you_had", "value", kind.Label)
	}
	// A field that both kinds have is visible.
	shown := kindFields[f.Kind]
	compare := func(field string, label texts.Text, now, had string) {
		if slices.Contains(shown, field) {
			note(field, now, had)
		} else {
			value := texts.Of("site_blocks.nothing")
			if had = strings.TrimSpace(had); had != "" {
				value = texts.Verbatim(had)
			}
			f.Hidden = append(f.Hidden, texts.Of("site_blocks.setting", "name", label, "value", value))
		}
	}
	for _, field := range kindFields[kind.Value] {
		switch field {
		case "php":
			compare(field, texts.Of("site_blocks.field_php"), f.PHP, typed.PHP)
		case "public_dir":
			compare(field, texts.Of("site_blocks.field_public_dir"), f.PublicDir, typed.PublicDir)
		case "laravel_dir":
			compare(field, texts.Of("site_blocks.field_laravel_dir"), f.LaravelDir, typed.LaravelDir)
		case "proxy":
			compare(field, texts.Of("site_blocks.field_proxy"), f.Proxy, typed.Proxy)
		case "any_certificate":
			switch {
			case !slices.Contains(shown, field) && typed.AnyCertificate:
				f.Hidden = append(f.Hidden, texts.Of("site_blocks.setting", "name", texts.Of("site_blocks.field_any_certificate"), "value", texts.Of("site_blocks.yes")))
			case slices.Contains(shown, field) && typed.AnyCertificate != f.AnyCertificate:
				if f.Errors[field] = texts.Of("site_blocks.you_had_off"); typed.AnyCertificate {
					f.Errors[field] = texts.Of("site_blocks.you_had_on")
				}
			}
		}
	}
}

func (f *siteForm) fillAliases(spec *api.SiteSpec) (why texts.Text) {
	spec.Aliases = nil
	if proposed, ok := f.proposedAlias(); ok && f.WWW {
		spec.Aliases = append(spec.Aliases, proposed)
	}
	for name := range strings.FieldsFuncSeq(f.Aliases, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' }) {
		alias, err := ident.ParseDomain(name)
		if err != nil {
			return ruleText(err)
		}
		if alias != spec.Name() && !slices.Contains(spec.Aliases, alias) {
			spec.Aliases = append(spec.Aliases, alias)
		}
	}
	// An earlier name that somebody enters here shows the site itself again.
	spec.Former = slices.DeleteFunc(slices.Clone(spec.Former), func(name ident.Domain) bool { return slices.Contains(spec.Aliases, name) })
	if len(spec.Aliases)+len(spec.Former) > api.MaxAliases {
		return texts.Of("site_blocks.too_many_names", "n", api.MaxAliases)
	}
	return nil
}

func (f *siteForm) phpVersion() (version ident.PHPVersion, why texts.Text) {
	switch {
	case f.PHP == "":
		return version, texts.Of("site_blocks.choose_php")
	case len(f.Versions) > 0 && !slices.Contains(f.Versions, f.PHP):
		return version, texts.Of("site_blocks.php_not_installed", "version", f.PHP)
	}
	version, err := ident.ParsePHPVersion(f.PHP)
	if err != nil {
		return version, ruleText(err)
	}
	return version, nil
}

// taken notes at its field that a name of the site belongs to another one. It
// returns false for any other error.
func (f *siteForm) taken(err error, spec api.SiteSpec) bool {
	var taken *store.ErrDomainTaken
	if !errors.As(err, &taken) {
		return false
	}
	f.Errors = map[string]texts.Text{f.fieldOf(taken.Name, spec): texts.Of("site_blocks.name_cannot_be_had", "why", ownerOf(taken))}
	return true
}

// fieldOf returns the field of the form that a name of the site comes from.
func (f *siteForm) fieldOf(name ident.Domain, spec api.SiteSpec) string {
	proposed, ok := f.proposedAlias()
	switch {
	case name == spec.Name():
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
	return wwwOf(domain)
}

// wwwOf returns a domain with www. in front of it, if it is not a subdomain.
func wwwOf(domain ident.Domain) (alias ident.Domain, ok bool) {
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
	Label    any // a text, or a string that is the same in every language
	Selected bool
	At       time.Time // a texts.Exact in the label, if it has one: no tag can be in there, and the browser shows it in its own zone
}

// Version is the one that is chosen for the form.
func (f siteForm) Version() string {
	options := f.PHPOptions()
	if i := slices.IndexFunc(options, func(o option) bool { return o.Selected }); i >= 0 {
		return options[i].Value
	}
	return ""
}

// filesLine is what the line says that unfolds the version and the public directory of a new site.
type filesLine struct {
	Kinds  string // for which it is, see app.js
	Chosen bool   // one of them is
	Says   texts.Text
}

// FilesLines returns one for each kind that has these fields.
func (f siteForm) FilesLines() []filesLine {
	version := f.Version()
	line := func(kinds, dir string, php bool) filesLine {
		one := filesLine{Kinds: kinds, Chosen: slices.Contains(strings.Fields(kinds), f.Kind)}
		switch dir = strings.TrimSpace(dir); {
		case php && version != "" && dir != "":
			one.Says = texts.Of("sites_new.files", "version", version, "dir", dir)
		case php && version != "":
			one.Says = texts.Of("sites_new.files_whole", "version", version)
		case dir != "":
			one.Says = texts.Of("sites_new.files_static", "dir", dir)
		default:
			one.Says = texts.Of("sites_new.files_static_whole")
		}
		return one
	}
	return []filesLine{line("php wordpress", f.PublicDir, true), line("laravel", f.LaravelDir, true), line("static", f.PublicDir, false)}
}

// FilesOpen reports whether the version and the public directory of a new site are unfolded: something about them is wrong or
// not as usual.
func (f siteForm) FilesOpen() bool {
	usual := siteForm{New: true, Versions: f.Versions}.Version()
	return f.NoVersions != nil || f.Errors["php"] != nil || f.Errors["public_dir"] != nil || f.Errors["laravel_dir"] != nil ||
		f.PublicDir != defaultPublicDir || f.LaravelDir != defaultLaravelDir || f.Version() != usual
}

// KindOpen reports whether the kinds are unfolded in the settings of a site: something else was chosen, or is wrong with it.
func (f siteForm) KindOpen(present api.SiteSpec) bool {
	return f.Errors["kind"] != nil || f.Kind != kindOf(present).Value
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
		label := texts.Verbatim(selected)
		if len(f.Versions) > 0 {
			label = texts.Of("site_blocks.not_installed", "version", selected)
		}
		options = append(options, option{Value: selected, Label: label, Selected: true})
	}
	for _, v := range f.Versions {
		options = append(options, option{Value: v, Label: v, Selected: v == selected})
	}
	return options
}
