package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
)

// The SSH keys of a site are in the store of the panel, and every change goes to
// the agent with all of them, as a job of the queue.

const (
	sshVersionField = "ssh_version" // see store.Applied.Version

	sshChanged = "The SSH keys of this site were changed meanwhile, so nothing was done. What you typed is still in the form."
)

// sshTarget is where the user of a site logs in.
type sshTarget struct {
	Host string // a name or an address
	Port int
	User string
}

// sshTargetOf returns how the browser of a request would reach the server over
// SSH: under the name under which it has reached the panel. The domain of the
// site may not lead here yet, or to a proxy that knows no SSH.
func (s *server) sshTargetOf(r *http.Request, site store.Site) sshTarget {
	target := sshTarget{Host: "SERVER", Port: 22, User: site.Spec.User.String()}
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.Trim(host, "[]")
	// The commands are pasted into a shell.
	if address, err := netip.ParseAddr(host); err == nil && address.Zone() == "" {
		target.Host = address.String()
	} else if domain, err := ident.ParseDomain(host); err == nil {
		target.Host = domain.String()
	} else if host == "localhost" {
		target.Host = host
	}
	if status, unknown := s.sshStatus(r.Context()); unknown == "" && status.Port > 0 {
		target.Port = status.Port
	}
	return target
}

func (t sshTarget) command(program, portFlag, options, host string) string {
	if t.Port != 22 {
		program += " " + portFlag + " " + strconv.Itoa(t.Port)
	}
	return program + options + " " + t.User + "@" + host
}

func (t sshTarget) SSH() string { return t.command("ssh", "-p", "", t.Host) }

func (t sshTarget) SFTP() string {
	host := t.Host
	if strings.Contains(host, ":") { // or sftp would take the rest for a path
		host = "[" + host + "]"
	}
	return t.command("sftp", "-P", "", host)
}

// Tunnel leads port 3307 of the user's computer to MariaDB.
func (t sshTarget) Tunnel() string {
	return t.command("ssh", "-p", " -N -L 3307:127.0.0.1:3306", t.Host)
}

// sshForm is the form for a key.
type sshForm struct {
	Name, Key string
	Errors    map[string]string
}

// readSSHForm leaves out private keys. Nobody but its owner may have one, so no page
// may repeat it, whatever else the form is refused for.
func readSSHForm(values url.Values) sshForm {
	f := sshForm{Name: strings.TrimSpace(values.Get("key_name")), Key: strings.TrimSpace(values.Get("public_key")), Errors: map[string]string{}}
	for field, value := range map[string]*string{"key_name": &f.Name, "public_key": &f.Key} {
		if hasPrivateKey(*value) {
			*value = ""
			f.Errors[field] = "This was a private key. It must never leave your computer: anybody who has it can log in as you. Paste the public key, from the file that ends in .pub."
		}
	}
	return f
}

// hasPrivateKey looks for what the files of OpenSSH, OpenSSL and PuTTY begin with.
func hasPrivateKey(s string) bool {
	return strings.Contains(s, "PRIVATE KEY") || strings.Contains(s, "PuTTY-User-Key-File")
}

// parse returns the key of the form, with its comment as the name if it was given
// none. ok is false if the form says at its fields what is wrong.
func (f *sshForm) parse() (key api.SSHKey, ok bool) {
	if len(f.Errors) > 0 {
		return api.SSHKey{}, false
	}
	parsed, err := ident.ParseSSHKey(f.Key)
	switch {
	case f.Key == "":
		f.Errors["public_key"] = "Paste a public key."
	case err != nil:
		f.Errors["public_key"] = sentence(err)
	}
	name := f.Name
	if name == "" && err == nil {
		name = parsed.Comment()
	}
	if err := ident.CheckSSHKeyName(name); name != "" && err != nil {
		f.Errors["key_name"] = sentence(err)
	} else if name == "" && len(f.Errors) == 0 {
		f.Errors["key_name"] = "Enter a name. This key has no comment that could be one."
	}
	return api.SSHKey{Name: name, Key: parsed.Bare()}, len(f.Errors) == 0
}

// sshKeyRow is a key of the list.
type sshKeyRow struct {
	store.SSHKey
	Missing bool // the server does not have it
}

// unlistedKey is a key that only the server has.
type unlistedKey struct {
	ID   string // api.PresentKey.ID
	Name string // see visible
}

func unlistedKeyOf(key api.PresentKey) unlistedKey {
	name := visible([]byte(key.Name))
	if name == "" {
		name = "No name"
	}
	return unlistedKey{visible([]byte(key.ID)), name}
}

// Kind returns the type of the key as ssh-keygen calls it.
func (r sshKeyRow) Kind() string { return keyKind(r.Key) }

func keyKind(key ident.SSHKey) string {
	switch kind := key.Type(); {
	case strings.HasPrefix(kind, "sk-ssh-ed25519"):
		return "ED25519-SK"
	case strings.HasPrefix(kind, "sk-ecdsa"):
		return "ECDSA-SK"
	case strings.HasPrefix(kind, "ecdsa"):
		return "ECDSA"
	default:
		return strings.ToUpper(strings.TrimPrefix(kind, "ssh-"))
	}
}

// sshTab is the data of the SSH tab.
type sshTab struct {
	Keys    []sshKeyRow
	Version int64
	Form    sshForm
	Full    bool // no more keys can be added
	Target  sshTarget
	Dir     string // where sessions start
	PHP     string // version of php, "" without PHP

	Unknown    string        // why nothing is known about the server
	Problem    string        // why nobody can log in
	Repairable bool          // applying the keys again mends Problem
	Unlisted   []unlistedKey // that the server has and the list has not
	Locked     string        // why the forms cannot be used
	Pending    *store.Job    // that applies the keys and has not ended
	Failed     *store.Job    // the one that applied them last, if it did not succeed
	Reapply    bool          // applying the keys again would help
	Wait       string        // to poll while Pending
}

// sshSiteOf returns the site that the path names and its keys.
func (s *server) sshSiteOf(r *http.Request) (store.Site, store.SSHKeyList, error) {
	site, err := s.siteOf(r)
	if err != nil {
		return site, store.SSHKeyList{}, err
	}
	list, err := s.Store.SSHKeys(r.Context(), site.ID)
	return site, list, err
}

func (s *server) renderSSH(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.SSHKeyList, notice string, form sshForm) error {
	tab := sshTab{
		Version: list.Version(), Form: form, Full: len(list.Keys) >= api.MaxSSHKeys, Target: s.sshTargetOf(r, site),
		Dir: path.Join(api.WebDir, site.Spec.Domain.String()), Locked: s.listLock(r, site, "SSH keys"),
	}
	if php := site.Spec.PHP; php != nil {
		tab.PHP = php.Version.String()
	}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	tab.Reapply = tab.Failed != nil
	if tab.Pending != nil && r.Method == http.MethodGet {
		tab.Wait = fmt.Sprintf("/sites/%d/ssh/wait?job=%d", site.ID, tab.Pending.ID)
	}
	state, err := callAgent[api.SSHKeysStatus](r.Context(), s, api.OpSSHKeysStatus, api.SiteRef{Domain: site.Spec.Domain})
	// While something is being applied, a difference is only a matter of time.
	compare := err == nil && tab.Pending == nil && site.Status() != store.SiteWorking
	for _, key := range list.Keys {
		missing := compare && !slices.ContainsFunc(state.Keys, func(present api.PresentKey) bool { return present.ID == key.Key.Fingerprint() })
		tab.Keys = append(tab.Keys, sshKeyRow{SSHKey: key, Missing: missing})
		tab.Reapply = tab.Reapply || missing
	}
	if err != nil {
		tab.Unknown = agentProblem(err) + " It is therefore not known which keys the server has."
	} else if state.Problem != "" {
		tab.Problem = sentence(errors.New(strings.TrimSuffix(state.Problem, ".")))
		tab.Repairable = compare && state.Repairable
		tab.Reapply = tab.Reapply || tab.Repairable
	}
	if compare {
		for _, key := range state.Keys {
			if !slices.ContainsFunc(list.Keys, func(k store.SSHKey) bool { return k.Key.Fingerprint() == key.ID }) {
				tab.Unlisted = append(tab.Unlisted, unlistedKeyOf(key))
			}
		}
	}
	return s.renderSite(w, r, status, "sites_ssh", site, notice, tab)
}

func (s *server) siteSSHPage(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.sshSiteOf(r)
	if err != nil {
		return err
	}
	return s.renderSSH(w, r, http.StatusOK, site, list, "", sshForm{})
}

// refuseSSHForm answers a form that cannot be used now. It returns false if it
// can.
func (s *server) refuseSSHForm(w http.ResponseWriter, r *http.Request, site store.Site, list store.SSHKeyList) (refused bool, err error) {
	version, err := strconv.ParseInt(r.PostForm.Get(sshVersionField), 10, 64)
	switch {
	case err != nil || version != list.Version():
		return true, s.renderSSH(w, r, http.StatusConflict, site, list, sshChanged, readSSHForm(r.PostForm))
	case s.listLock(r, site, "SSH keys") != "":
		return true, s.renderSSH(w, r, http.StatusConflict, site, list, "", readSSHForm(r.PostForm))
	}
	return false, nil
}

// sshQueued finishes a request that was to change the keys, with what the store
// returned. what tells the audit log about the change.
func (s *server) sshQueued(w http.ResponseWriter, r *http.Request, what string, id int64, err error) error {
	notice := sshChanged
	switch {
	case errors.Is(err, store.ErrTooManySSHKeys):
		notice = fmt.Sprintf("This site has %d keys, the most it can have, so nothing was added.", api.MaxSSHKeys)
	case !errors.Is(err, store.ErrSiteChanged):
		return s.listQueued(w, r, api.OpSSHKeysApply, what, id, err)
	}
	site, list, err := s.sshSiteOf(r)
	if err != nil {
		return err
	}
	return s.renderSSH(w, r, http.StatusConflict, site, list, notice, readSSHForm(r.PostForm))
}

func auditedKey(site store.Site, did string, key api.SSHKey) string {
	return fmt.Sprintf("%s SSH key %s: %s (%s)", site.Spec.Domain, did, key.Name, key.Key.Fingerprint())
}

func sshTitle(site store.Site) string {
	return "Change the SSH keys of " + site.Spec.Domain.String()
}

// newSSHKey reads the form for a new key. ok is false if it has answered.
func (s *server) newSSHKey(w http.ResponseWriter, r *http.Request) (site store.Site, list store.SSHKeyList, key api.SSHKey, ok bool, err error) {
	if site, list, err = s.sshSiteOf(r); err != nil {
		return
	}
	if refused, err := s.refuseSSHForm(w, r, site, list); refused || err != nil {
		return site, list, key, false, err
	}
	form := readSSHForm(r.PostForm)
	key, ok = form.parse()
	if i := slices.IndexFunc(list.Keys, func(k store.SSHKey) bool { return k.Key == key.Key }); ok && i >= 0 {
		form.Errors["public_key"] = fmt.Sprintf("The site has this key already, with the name %s.", list.Keys[i].Name)
		ok = false
	}
	switch {
	case !ok:
		err = s.renderSSH(w, r, http.StatusUnprocessableEntity, site, list, "", form)
	case len(list.Keys) >= api.MaxSSHKeys:
		ok, err = false, s.sshQueued(w, r, "", 0, store.ErrTooManySSHKeys)
	}
	return site, list, key, ok, err
}

// prepareNewKey checks everything about a new key except the code.
func (s *server) prepareNewKey(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, key, ok, err := s.newSSHKey(w, r)
	if !ok {
		return "", false, err
	}
	return fmt.Sprintf("This lets the SSH key %s (%s, %s) in to %s as the user %s.\n"+
		"Whoever has it can change all files of the site, read the passwords in them and run programs, until the key is deleted here. Another password for the panel does not end that.",
		key.Name, keyKind(key.Key), key.Key.Fingerprint(), site.Spec.Domain, site.Spec.User), true, nil
}

// addSSHKey runs after prepareNewKey and with a valid code.
func (s *server) addSSHKey(w http.ResponseWriter, r *http.Request) error {
	site, list, key, ok, err := s.newSSHKey(w, r)
	if !ok {
		return err
	}
	id, err := s.Store.AddSSHKey(r.Context(), site.ID, list.Version(), key, sshTitle(site), visitOf(r).session.UserID, time.Now())
	return s.sshQueued(w, r, auditedKey(site, "added", key), id, err)
}

func (s *server) applySSHKeys(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.sshSiteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseSSHForm(w, r, site, list); refused || err != nil {
		return err
	}
	title := "Apply the SSH keys of " + site.Spec.Domain.String()
	id, err := s.Store.ApplySSHKeys(r.Context(), site.ID, list.Version(), title, visitOf(r).session.UserID, time.Now())
	return s.sshQueued(w, r, title, id, err)
}

// sshKeyAction reads what a form about one key needs. ok is false if it has
// answered.
func (s *server) sshKeyAction(w http.ResponseWriter, r *http.Request) (site store.Site, list store.SSHKeyList, key store.SSHKey, ok bool, err error) {
	if site, list, err = s.sshSiteOf(r); err != nil {
		return
	}
	id, parseErr := strconv.ParseInt(r.PathValue("key"), 10, 64)
	i := slices.IndexFunc(list.Keys, func(k store.SSHKey) bool { return k.ID == id })
	if parseErr != nil || i < 0 {
		return site, list, key, false, &statusError{http.StatusNotFound, "This SSH key does not exist. It may have been deleted."}
	}
	refused, err := s.refuseSSHForm(w, r, site, list)
	return site, list, list.Keys[i], !refused && err == nil, err
}

// prepareKeyDeletion checks everything about a deletion except the code.
func (s *server) prepareKeyDeletion(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, key, ok, err := s.sshKeyAction(w, r)
	if !ok {
		return "", false, err
	}
	return fmt.Sprintf("This deletes the SSH key %s (%s) of %s, so nobody can log in with it any more. All open SSH sessions of the site end, whoever has opened them.",
		key.Name, key.Key.Fingerprint(), site.Spec.Domain), true, nil
}

// deleteSSHKey runs after prepareKeyDeletion and with a valid code.
func (s *server) deleteSSHKey(w http.ResponseWriter, r *http.Request) error {
	site, list, key, ok, err := s.sshKeyAction(w, r)
	if !ok {
		return err
	}
	id, err := s.Store.DeleteSSHKey(r.Context(), site.ID, list.Version(), key.ID, sshTitle(site), visitOf(r).session.UserID, time.Now())
	return s.sshQueued(w, r, auditedKey(site, "deleted", key.SSHKey), id, err)
}

// unlistedKeyOn returns the key that a form is to delete and that only the server has. ok is
// false if it has answered.
func (s *server) unlistedKeyOn(w http.ResponseWriter, r *http.Request) (site store.Site, list store.SSHKeyList, key unlistedKey, ok bool, err error) {
	if site, list, err = s.sshSiteOf(r); err != nil {
		return
	}
	if refused, err := s.refuseSSHForm(w, r, site, list); refused || err != nil {
		return site, list, key, false, err
	}
	state, err := callAgent[api.SSHKeysStatus](r.Context(), s, api.OpSSHKeysStatus, api.SiteRef{Domain: site.Spec.Domain})
	if err != nil {
		return site, list, key, false, &statusError{http.StatusServiceUnavailable, "The server could not be asked about its SSH keys, so nothing was deleted. Try again in a moment."}
	}
	for _, present := range state.Keys {
		known := slices.ContainsFunc(list.Keys, func(k store.SSHKey) bool { return k.Key.Fingerprint() == present.ID })
		if present.ID == r.PostForm.Get("key") && !known {
			return site, list, unlistedKeyOf(present), true, nil
		}
	}
	return site, list, key, false, &statusError{http.StatusNotFound, "The server does not have this SSH key any more, or the panel knows it by now. Nothing was deleted. Load the page with the keys again."}
}

// prepareUnlistedKeyDeletion checks everything about a deletion except the code.
func (s *server) prepareUnlistedKeyDeletion(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
	site, _, key, ok, err := s.unlistedKeyOn(w, r)
	if !ok {
		return "", false, err
	}
	return fmt.Sprintf("This deletes the SSH key %s (%s) of %s, which only the server has, so nobody can log in with it any more. All open SSH sessions of the site end, whoever has opened them.",
		key.Name, key.ID, site.Spec.Domain), true, nil
}

// deleteUnlistedKey runs after prepareUnlistedKeyDeletion and with a valid code.
func (s *server) deleteUnlistedKey(w http.ResponseWriter, r *http.Request) error {
	site, list, key, ok, err := s.unlistedKeyOn(w, r)
	if !ok {
		return err
	}
	id, err := s.Store.ApplySSHKeys(r.Context(), site.ID, list.Version(), sshTitle(site), visitOf(r).session.UserID, time.Now(), r.PostForm.Get("key"))
	return s.sshQueued(w, r, fmt.Sprintf("%s SSH key deleted that only the server had: %s (%s)", site.Spec.Domain, key.Name, key.ID), id, err)
}

// sshSiteOfJob returns the site whose SSH keys a job was about, or nil.
func (s *server) sshSiteOfJob(r *http.Request, job store.Job) (*store.Site, error) {
	if job.Op != api.OpSSHKeysApply {
		return nil, nil
	}
	var req api.SSHKeysApply
	if err := json.Unmarshal(job.Payload, &req); err != nil {
		return nil, fmt.Errorf("job %d: %w", job.ID, err)
	}
	return s.siteNamed(r.Context(), req.Site)
}
