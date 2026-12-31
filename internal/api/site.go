package api

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on sites. OpSiteApply takes a SiteApply and brings the server to
// that state, creating the site if needed. OpSiteDelete and OpSiteStatus take a
// SiteRef. Deleting a site that does not exist succeeds.
const (
	OpSiteApply  = "site.apply"
	OpSiteDelete = "site.delete"
	OpSiteStatus = "site.status"

	// OpPHPList takes an empty object and returns a PHPList.
	OpPHPList = "php.list"

	// OpPHPInstall and OpPHPRemove take a PHPRef. A version that a site uses
	// cannot be removed. Installing an installed one and removing one that is not
	// installed succeed.
	OpPHPInstall = "php.install"
	OpPHPRemove  = "php.remove"

	// OpPHPExtensionAdd and OpPHPExtensionRemove take a PHPExtensionRef, of a version that is
	// installed. All sites with this version get or lose the extension, and their PHP is
	// restarted, one after the other. To repeat one does the restarts again.
	OpPHPExtensionAdd    = "php.extension-add"
	OpPHPExtensionRemove = "php.extension-remove"
)

// OpSiteUsage takes a SiteUsageQuery and returns a SiteUsages.
const OpSiteUsage = "site.usage"

// SiteUsageQuery asks what these sites need.
type SiteUsageQuery struct{ Sites []ident.Domain }

// SiteUsages has the answer for each of them, in the same order.
type SiteUsages struct{ Sites []SiteUsage }

// SiteUsage is what all of a site needs together, but for its SSH sessions: PHP, cron jobs, programs and Redis. What
// is not known is below 0. A site for which nothing runs needs nothing.
type SiteUsage struct {
	Domain                  ident.Domain
	MemoryBytes, MemoryMost int64
	Tasks, TasksMost        int64 // processes with their threads
}

// OpSiteCheck takes an empty object and returns a SiteCheck. It is cheap enough for the first page.
const OpSiteCheck = "site.check"

// SiteCheck has all sites of the server, with what an owner has to know at once. OpSiteStatus says
// more about one of them.
type SiteCheck struct {
	Sites []CheckedSite // never nil
}

type CheckedSite struct {
	Domain ident.Domain
	Name   ident.Domain `json:",omitzero"` // what it is called, if that is not Domain
	State  string       // one of those below
	Text   string       // more about it, for SiteRestoring
	// Programs are the names of its programs that run all the time, those that the panel does not know
	// included.
	Programs []ident.ProgramName `json:",omitempty"`
	// ProgramsUnknown: what the agent has recorded about them cannot be read, so Programs is empty.
	ProgramsUnknown bool `json:",omitempty"`
	// Network is what counts on the server for the site. It is nil if that is not known, such as while the site is changed
	// or after a change that was cut off.
	Network *NetworkSpec `json:",omitempty"`
}

// Values of CheckedSite.State. The first one that is true counts.
const (
	SiteComplete   = ""
	SiteBusy       = "busy"       // is being changed, deleted or restored right now
	SiteUnknown    = "unknown"    // what the agent has recorded about it cannot be read
	SiteRestoring  = "restoring"  // a restore was cut off and is not undone yet, so it is off
	SiteDeletion   = "deletion"   // its deletion was cut off
	SiteIncomplete = "incomplete" // it was not completely created
	SiteNoUser     = "no user"    // its system user is gone
	SiteNoFiles    = "no files"   // its directory is gone
	SiteCutOff     = "cut off"    // its last change was
)

// MaxSiteDomain is the length of the longest domain that a site can have. Files are named
// after it, and a file name has at most 255 bytes: the longest one is that of the
// settings of its certificate, "sp-DOMAIN.conf.new", which certbot creates. An alias can be
// as long as any domain.
const MaxSiteDomain = 255 - len("sp-.conf.new")

// The files of a site are in WebDir/<domain>, its logs in SiteLogDir/<domain>.
const (
	WebDir     = "/var/www"
	SiteLogDir = "/var/log/simple-panel/sites"

	// OwnNginxDir has a directory per domain with nginx directives that only root can add. The
	// panel never writes there.
	OwnNginxDir = "/etc/nginx/simple-panel.d"
)

// MaxAliases is how many aliases a site can have.
const MaxAliases = 50

// SiteKind says what answers the requests for a site.
type SiteKind string

const (
	KindPHP    SiteKind = "php"
	KindStatic SiteKind = "static"
	KindProxy  SiteKind = "proxy"
)

// Values of PHPSpec.Preset.
const (
	PresetGeneral   = "general"
	PresetWordPress = "wordpress"
	PresetLaravel   = "laravel"
)

// SiteSpec is the complete description of a site.
//
// Domain is the name with which the site was created, and by which the server knows it for good: its directory, user, databases, backups
// and everything else that is named after it stay when it gets another name. So requests say Domain, and people read Name.
type SiteSpec struct {
	Domain    ident.Domain
	User      ident.SiteUser // ident.DeriveSiteUser(Domain)
	Kind      SiteKind
	Main      ident.Domain       `json:",omitzero"` // the present name, if it is not Domain, which is then a name of the site only if one of the next two has it
	Aliases   []ident.Domain     // at most MaxAliases with Former, each used by no other site
	Former    []ident.Domain     `json:",omitempty"` // earlier names, whose visitors are sent to the present one
	PublicDir ident.PublicDir    // ignored for KindProxy
	Enabled   bool               // a disabled site answers with status 503
	PHP       *PHPSpec           // for KindPHP only
	Proxy     *ident.ProxyTarget // for KindProxy only
	// AnyCertificate lets a Proxy to https have a certificate that cannot be verified,
	// such as a self-signed one. nginx then cannot tell the target from an impostor.
	AnyCertificate bool
	Access         AccessSpec
	TLS            TLSSpec
	Network        NetworkSpec `json:",omitzero"`
}

// Name is what the site is called, for visitors and for everybody who reads about it.
func (s SiteSpec) Name() ident.Domain {
	if s.Main != (ident.Domain{}) {
		return s.Main
	}
	return s.Domain
}

// Names returns all names that lead to the site, Name first.
func (s SiteSpec) Names() []ident.Domain {
	return slices.Concat([]ident.Domain{s.Name()}, s.Aliases, s.Former)
}

// SiteApply is a SiteSpec to be applied.
type SiteApply struct {
	SiteSpec
	// Existing: the server has the site, so far as the panel knows. If it has not, because root has
	// deleted it meanwhile, nothing is done: an empty site would come in its place, and with time
	// push its backups out.
	Existing bool `json:",omitempty"`
	// New: the server does not have the site, so far as the panel knows. If it has, with other
	// settings than these, nothing is done: somebody has restored or created it meanwhile, and
	// nobody has confirmed that these take the place of its own. The same settings are a request
	// that is repeated. Without either of the two, a site that is there gets these settings.
	New bool `json:",omitempty"`
	// NoWiderNetwork: nobody was asked what these settings open in the network of the site, because they turn it off or leave
	// it off. If the server refuses the site something there that they allow, it goes on refusing it, see NetworkSpec.Within.
	NoWiderNetwork bool `json:",omitempty"`
	// Before is there if the site gets another name: what the panel takes back if the job fails. If the server has the new name by
	// then, the agent answers with rpc.CodeInForce, and the panel keeps it.
	Before *SiteNames `json:",omitempty"`
}

// SiteNames are the names of a SiteSpec.
type SiteNames struct {
	Main    ident.Domain `json:",omitzero"`
	Aliases []ident.Domain
	Former  []ident.Domain `json:",omitempty"`
}

// AllNames returns what the site is called, for SiteApply.Before.
func (s SiteSpec) AllNames() SiteNames { return SiteNames{s.Main, s.Aliases, s.Former} }

// Called returns the spec with these names.
func (s SiteSpec) Called(names SiteNames) SiteSpec {
	s.Main, s.Aliases, s.Former = names.Main, names.Aliases, names.Former
	return s
}

// Fingerprint is the same for two specs only if they mean the same. What an earlier version did
// not know, or wrote in another way, such as an empty list, makes no difference.
func (s SiteSpec) Fingerprint() string {
	var all any
	data, err := json.Marshal(s)
	if err == nil {
		err = json.Unmarshal(data, &all)
	}
	if err == nil {
		data, err = json.Marshal(withoutEmpty(all)) // which sorts the names
	}
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// withoutEmpty leaves out the fields of objects that have nothing in them.
func withoutEmpty(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for name, field := range v {
			if v[name] = withoutEmpty(field); v[name] == nil {
				delete(v, name)
			}
		}
		if len(v) == 0 {
			return nil
		}
	case []any:
		if len(v) == 0 {
			return nil
		}
		for i, entry := range v {
			v[i] = withoutEmpty(entry)
		}
	case string, bool, float64:
		if v == "" || v == false || v == 0.0 {
			return nil
		}
	}
	return value
}

// PHPSpec configures the PHP-FPM process of a site.
type PHPSpec struct {
	Version      ident.PHPVersion
	Preset       string
	MemoryMB     int // memory_limit, see MemoryMBRange
	UploadMB     int // largest uploaded file, see UploadMBRange
	MaxExecSec   int // max_execution_time, see MaxExecSecRange
	MaxInputVars int // max_input_vars, see MaxInputVarsRange
	MaxChildren  int // requests served at the same time, see MaxChildrenRange
}

// Range is what a setting of PHPSpec can be, Min and Max included.
type Range struct{ Min, Max int }

// Contains reports whether n is in the range.
func (r Range) Contains(n int) bool { return n >= r.Min && n <= r.Max }

// The ranges of the settings of PHPSpec.
var (
	MemoryMBRange     = Range{64, 4096}
	UploadMBRange     = Range{1, 2048}
	MaxExecSecRange   = Range{10, 3600}
	MaxInputVarsRange = Range{1000, 100000}
	MaxChildrenRange  = Range{1, 200}
)

// SiteRef names a site.
type SiteRef struct{ Domain ident.Domain }

// SiteTarget is a target that a site is to have.
type SiteTarget struct{ Target ident.ProxyTarget }

// TargetVerdict says why this server does not accept a target, or is empty.
type TargetVerdict struct{ Refusal string }

// SiteState describes a site as it is on the server.
type SiteState struct {
	// Exists reports whether a SiteSpec was applied and the site not deleted.
	Exists bool
	// Busy reports that the site is being applied or deleted right now. Drift and
	// Attention are then empty, because they would describe a passing moment.
	Busy bool
	// Deleting reports that a deletion has begun and did not finish, so the site
	// can only be deleted. A deletion that was refused at its start leaves it unset.
	Deleting bool
	// Drift lists what differs from the last applied SiteSpec. Applying the site
	// again repairs it.
	Drift []string
	// OfServer are those of Drift and Warnings that are about the server and not about this site alone. The user of the site does not
	// get to read them.
	OfServer []string
	// Applied is SiteSpec.Fingerprint of what was applied last.
	Applied string
	// Attention, if not empty, says why the site needs somebody to act.
	Attention string
	// Empty: the public directory has no files yet, so visitors get an error.
	Empty bool
	// Warnings are sentences about what the owner has to change himself, although the site
	// works now. Applying it again does not help.
	Warnings []string
}

// PHPList is the result of OpPHPList.
type PHPList struct {
	Versions []ident.PHPVersion // installed ones, oldest first
	// Broken are versions of which packages are missing or half done. Installing
	// one again repairs it.
	Broken []ident.PHPVersion
	// Extensions has the packages with extensions that are installed, by version and without the
	// name of that: "mysql" is php8.4-mysql. It is nil if that is not known.
	Extensions map[string][]string
	// Outdated has the sites whose PHP runs without an extension that their version has, by
	// version: they were not restarted since somebody has added it.
	Outdated map[string][]string
	// Ghostscript is on the server. ImageMagick runs it for the PDF files of visitors.
	Ghostscript bool
	// GhostscriptKnown is false if the server could not find that out, or if an earlier agent answers.
	GhostscriptKnown bool
	// Packages has the package of each version of which something is known, by version: of an installed one that on the server,
	// and of another one that which would be installed.
	Packages map[string]PHPPackage
}

// PHPPackage says how new the package of a version of PHP is.
type PHPPackage struct {
	Version string    // such as "8.4.29"
	Built   time.Time // zero if that is not known
}

// PHPRef names a PHP version.
type PHPRef struct{ Version ident.PHPVersion }

// PHPExtensionRef names an extension of a PHP version.
type PHPExtensionRef struct {
	Version   ident.PHPVersion
	Extension ident.PHPExtension
}

// StatusSocket is where the user of a site connects to learn how the site is, see "simple-panel status".
func StatusSocket(user string) string { return "/run/sp-status-" + user + ".sock" }

// PanelStatus is the command that root and the service behind StatusSocket run as the user of the panel, with what is
// to be told: "server", "site DOMAIN", or "own DOMAIN" for the user of that site.
const PanelStatus = "panel-status"

// ReloadSocket is where the user of a site connects to have its PHP reloaded, see "simple-panel site reload".
func ReloadSocket(user string) string { return "/run/sp-reload-" + user + ".sock" }
