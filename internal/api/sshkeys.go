package api

import "github.com/robsonek/simple-panel/internal/ident"

// Operations on the SSH access of sites. A session runs as the user of its site,
// apart from the processes and files of other sites. There are no passwords, so a
// site without a key has no access.
const (
	// OpSSHKeysApply takes an SSHKeysApply with all keys of a site, and removes
	// the others. If one is removed, open sessions of the site end: nobody knows
	// which of them it had opened.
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

// SSHKeysApply has all keys of a site.
type SSHKeysApply struct {
	Site ident.Domain
	User ident.SiteUser // ident.DeriveSiteUser(Site)
	Keys []SSHKey       // at most MaxSSHKeys, each only once
}

// SSHKeysStatus describes the SSH access of a site as it is on the server.
type SSHKeysStatus struct {
	Fingerprints []string // of the keys that the server accepts, see ident.SSHKey
	// Problem says why nobody can log in although there are keys, or from where
	// only, and what to do about it. Otherwise it is empty.
	Problem string
	// Repairable means that OpSSHKeysApply with the same keys mends Problem.
	Repairable bool
}
