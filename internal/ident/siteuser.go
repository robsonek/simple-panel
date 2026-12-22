package ident

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// The longest match is 30 characters, within the 32 Linux allows.
var siteUserPattern = regexp.MustCompile(`^sp_[a-z0-9_]{1,20}_[0-9a-f]{6}$`)

// SiteUser is the name of the system account that owns one site.
type SiteUser struct{ name string }

func ParseSiteUser(s string) (SiteUser, error) {
	if !siteUserPattern.MatchString(s) {
		return SiteUser{}, invalid("site user", s, "expected the form sp_name_1a2b3c")
	}
	return SiteUser{s}, nil
}

// DeriveSiteUser names the account for a domain: a readable prefix of the
// domain and a hash of the whole of it. The zero Domain gives the zero SiteUser.
func DeriveSiteUser(d Domain) SiteUser {
	if d.name == "" {
		return SiteUser{}
	}
	slug := strings.NewReplacer(".", "_", "-", "_").Replace(d.name)
	slug = slug[:min(len(slug), 20)]
	sum := sha256.Sum256([]byte(d.name))
	return SiteUser{"sp_" + slug + "_" + hex.EncodeToString(sum[:3])}
}

func (u SiteUser) String() string { return u.name }

func (u SiteUser) MarshalJSON() ([]byte, error) { return marshalString("site user", u.name) }

func (u *SiteUser) UnmarshalJSON(data []byte) error {
	return unmarshalString(u, data, ParseSiteUser)
}
