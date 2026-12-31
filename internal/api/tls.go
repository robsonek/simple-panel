package api

import (
	"time"

	"github.com/robsonek/simple-panel/internal/ident"
)

// Operations on the certificates of sites.
const (
	// OpTLSIssue takes a SiteRef. It checks where the names of the site lead and,
	// if it can and has to, gets a certificate from Let's Encrypt now. The site
	// must have the mode TLSLetsEncrypt.
	OpTLSIssue = "tls.issue"

	// OpTLSUpload takes a TLSUpload and returns a TLSUploaded. If the certificate
	// is accepted, the site uses it from then on, whatever mode it had. The panel
	// has to store that mode as well. The request has a private key, so it must
	// never go through the job queue.
	OpTLSUpload = "tls.upload"

	// OpTLSCheck takes a TLSUpload and returns a TLSUploaded with the same refusals. It changes
	// nothing, so that a mistake is found before somebody uses up a code for the upload.
	// The same holds for its private key.
	OpTLSCheck = "tls.check"

	// OpTLSList takes an empty object and returns a TLSList.
	OpTLSList = "tls.list"

	// OpTLSStatus takes a SiteRef and returns a TLSState. It only tells what is
	// known, without asking anybody.
	OpTLSStatus = "tls.status"
)

// Values of TLSSpec.Mode, and of Certificate.Source.
const (
	TLSSelfSigned  = "selfsigned"
	TLSLetsEncrypt = "letsencrypt"
	TLSCustom      = "custom" // uploaded, see OpTLSUpload
)

// TLSSpec selects the certificate. As long as there is none of the kind, the site
// uses a self-signed one.
type TLSSpec struct {
	// Mode is one of the constants above. An empty one is TLSSelfSigned.
	Mode string
	// HSTS tells browsers to open the site only over https for 30 days, as long as http leads
	// there, see TLSState.Redirect. There is no way to include other names or to choose the time:
	// nobody can take it back, so a mistake has to end by itself.
	HSTS bool `json:",omitzero"`
}

// TLSUpload has a certificate and its key in PEM format.
type TLSUpload struct {
	Domain      ident.Domain
	Certificate string // with those of its issuers, in any order
	Key         string
}

// TLSUploaded says what became of a TLSUpload.
type TLSUploaded struct {
	// Refusal says why the certificate was not accepted, or is empty. Field is
	// then the field of TLSUpload that is wrong: "certificate" or "key".
	Refusal, Field string

	Certificate Certificate
}

// Certificate describes a certificate. It has nothing secret.
type Certificate struct {
	Source              string // TLSSelfSigned, TLSLetsEncrypt or TLSCustom
	Names               []string
	Issuer              string
	NotBefore, NotAfter time.Time
	Fingerprint         string // SHA-256, as browsers show it
}

// TLSState describes the certificate of a site as it is on the server.
type TLSState struct {
	Mode string // of the last applied SiteSpec
	// Certificate is the one that the site uses, nil if the site does not exist.
	Certificate *Certificate
	// Uploaded is the last one that was uploaded, also if the site does not use it,
	// or nil.
	Uploaded *Certificate
	// UploadsBlocked says why no certificate may be uploaded now, "" if one may. A
	// private key must then not even be sent to the panel.
	UploadsBlocked string
	// Warnings say what is wrong with Certificate although the site works.
	Warnings []string
	// Redirect reports whether http leads to https, at each of Names that is Covered.
	Redirect bool
	Names    []TLSName // all names of the site, the domain first

	// The rest is about Let's Encrypt.

	Checked time.Time // when the DNS was looked at last, zero if never
	Error   string    // why the last order failed, "" if it did not
	Next    time.Time // no order before that unless the user asks for it, may be zero
}

// TLSName is a name of a site.
type TLSName struct {
	Name    string
	Covered bool // by a certificate that is not self-signed
	// Problem is why the name cannot be in a certificate of Let's Encrypt, and
	// Advice what to do about it. Warning is a doubt that does not prevent it.
	Problem, Advice, Warning string
	// NoCloudflare: the name leads to Cloudflare, which has no certificate for it, so nobody can open it with https there. Warning
	// says so as well.
	NoCloudflare bool `json:",omitzero"`
}

// TLSList has the certificates that enabled sites and the panel use now.
type TLSList struct{ Certificates []UsedCertificate }

// UsedCertificate is a certificate that visitors get.
type UsedCertificate struct {
	Site       *ident.Domain // nil for the panel
	NotAfter   time.Time     // zero if there is no certificate that can be read
	SelfSigned bool
	// NotForDomain: it is only for other names of the site, because the domain does not lead here.
	NotForDomain bool `json:",omitzero"`
}
