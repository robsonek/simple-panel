package api

import "github.com/robsonek/simple-panel/internal/ident"

// Operations on the SSH access of sites. A session runs as the user of its site,
// apart from the processes and files of other sites. There are no passwords, so a
// site without a key has no access.
const (
	// OpSSHKeysApply takes an SSHKeysApply with all keys of a site that the panel knows,
	// and removes those that it names. If it names one, open sessions of the site end, also if the server does not have
	// that key any more: nobody knows which of them it had opened.
	OpSSHKeysApply = "sshkeys.apply"

	// OpSSHKeysStatus takes a SiteRef and returns an SSHKeysStatus.
	OpSSHKeysStatus = "sshkeys.status"
)

// MaxSSHKeys is how many keys a site can have.
const MaxSSHKeys = 50

// SSHKey is a key that may log in as the user of a site.
type SSHKey struct {
	Name string       // for people, see ident.CheckSSHKeyName
	Key  ident.SSHKey // its comment is ignored
}

// SSHKeysApply has all keys of a site that the panel knows. The server can have more, for
// example from before the panel was installed again. Those stay unless Remove names them.
type SSHKeysApply struct {
	Site ident.Domain
	User ident.SiteUser // ident.DeriveSiteUser(Site)
	Keys []SSHKey       // at most MaxSSHKeys, each only once
	// Remove has the PresentKey.ID of keys that go, if they are there. It must be there even if
	// it is empty: a request without it is refused, because it could mean that all others go.
	Remove []string
}

// PresentKey is a key that the server accepts.
type PresentKey struct {
	ID   string // its fingerprint, see ident.SSHKey, or something else for a line that is no key
	Name string // the end of the line, or what is special about it
}

// SSHKeysStatus describes the SSH access of a site as it is on the server.
type SSHKeysStatus struct {
	Keys []PresentKey // that the server accepts
	// Closed means that nobody can log in and nobody is in, for certain: the server has no key, no session is open or was
	// to be ended, and no key that the site has written itself lets anybody in.
	Closed bool
	// Problem says why nobody can log in although there are keys, or from where
	// only, and what to do about it, and that sessions of a removed key may be open. Without a key, it says why the site is
	// not Closed. Otherwise it is empty.
	Problem string
	// Repairable means that OpSSHKeysApply with the same keys mends Problem.
	Repairable bool
}
