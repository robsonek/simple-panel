package web

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The SSH keys of a site are in the store of the panel, and every change goes to
// the agent with all of them, as a job of the queue.

const (
	sshVersionField = "ssh_version" // see store.Applied.Version
)

var sshChanged = texts.Of("sites_ssh.changed_meanwhile")

// sshTarget is where the user of a site logs in.
type sshTarget struct {
	Host string // a name or an address
	Port int
	User string

	PortUnknown bool // it can be another one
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
	status, unknown := s.sshStatus(r.Context())
	if target.PortUnknown = unknown != nil || status.Port <= 0 || status.OtherPort; status.Port > 0 {
		target.Port = status.Port
	}
	return target
}

// OtherPort reports whether SSH may be at another port than the one that programs take by themselves.
func (t sshTarget) OtherPort() bool { return t.Port != 22 || t.PortUnknown }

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

// Tunnel leads a port of the user's computer to each of these servers.
func (t sshTarget) Tunnel(kinds []kindView) string {
	options := " -N"
	for _, k := range kinds {
		options += " -L " + k.TunnelPort() + ":127.0.0.1:" + k.Port()
	}
	return t.command("ssh", "-p", options, t.Host)
}

// sshForm is the form for a key.
type sshForm struct {
	Name, Key string
	Errors    map[string]texts.Text
}

// readSSHForm leaves out private keys. Nobody but its owner may have one, so no page
// may repeat it, whatever else the form is refused for.
func readSSHForm(values url.Values) sshForm {
	f := sshForm{Name: strings.TrimSpace(values.Get("key_name")), Key: strings.TrimSpace(values.Get("public_key")), Errors: map[string]texts.Text{}}
	for field, value := range map[string]*string{"key_name": &f.Name, "public_key": &f.Key} {
		if hasPrivateKey(*value) {
			*value = ""
			f.Errors[field] = texts.Of("sites_ssh.private_key")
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
		f.Errors["public_key"] = texts.Of("sites_ssh.key_missing")
	case err != nil:
		f.Errors["public_key"] = ruleText(err)
	}
	name := f.Name
	if name == "" && err == nil {
		name = parsed.Comment()
	}
	if err := ident.CheckSSHKeyName(name); name != "" && err != nil {
		f.Errors["key_name"] = ruleText(err)
	} else if name == "" && len(f.Errors) == 0 {
		f.Errors["key_name"] = texts.Of("sites_ssh.name_missing")
	}
	return api.SSHKey{Name: name, Key: parsed.Bare()}, len(f.Errors) == 0
}

// sshKeyRow is a key of the list.
type sshKeyRow struct {
	store.SSHKey
	Missing bool // the server does not have it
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

// sshTab is the data of the SSH tab. See fill for what comes from the server.
type sshTab struct {
	Keys    []sshKeyRow
	Version int64
	Form    sshForm
	Full    bool // no more keys can be added
	Most    int
	Target  sshTarget

	Who         texts.Text    // who can log in
	NeedsKey    bool          // before anybody can, as far as is known
	Unknown     texts.Text    // why nothing is known about the server
	NotCompared bool          // because a job of the site has not ended
	Problem     string        // why nobody can log in, or why that is not certain without a key
	Unlisted    []unlistedKey // that the server has and the list has not
	Compared    bool          // otherwise a key is in Unlisted that a job is about to delete, or puts into the list
	Missing     bool          // the server lacks some of the keys
	Disabled    bool          // the site is, and its keys are not
	Locked      texts.Text    // why the forms cannot be used
	Pending     *store.Job    // that applies the keys and has not ended
	Failed      *store.Job    // the one that applied them last, if it did not succeed
	Reapply     bool          // applying the keys again would help
	Wait        string        // to poll while Pending
	OnlySome    bool          // the firewall lets only some addresses reach SSH
}

// Unfolded reports whether the form for a key is open: it is the next thing to do, or has something in it.
func (tab sshTab) Unfolded() bool {
	return tab.NeedsKey || tab.Form.Name != "" || tab.Form.Key != "" || len(tab.Form.Errors) > 0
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

func (s *server) renderSSH(w http.ResponseWriter, r *http.Request, status int, site store.Site, list store.SSHKeyList, notice texts.Text, form sshForm) error {
	tab := sshTab{
		Version: list.Version(), Form: form, Full: len(list.Keys) >= api.MaxSSHKeys, Most: api.MaxSSHKeys, Target: s.sshTargetOf(r, site),
		Locked: s.listLock(r, site),
	}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	if tab.Pending != nil && r.Method == http.MethodGet {
		tab.Wait = fmt.Sprintf("/sites/%d/ssh/wait?job=%d", site.ID, tab.Pending.ID)
	}
	tab.fill(site, list, s.askSSH(r.Context(), site, list))
	if state, err := s.firewallState(r); err == nil { // the tab says it already if the agent does not answer
		tab.OnlySome = len(state.SSH) > 0
	}
	return s.renderSite(w, r, status, "sites_ssh", site, notice, tab)
}

func (s *server) siteSSHPage(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.sshSiteOf(r)
	if err != nil {
		return err
	}
	return s.renderSSH(w, r, http.StatusOK, site, list, nil, sshForm{})
}

// refuseSSHForm answers a form that cannot be used now. It returns false if it
// can.
func (s *server) refuseSSHForm(w http.ResponseWriter, r *http.Request, site store.Site, list store.SSHKeyList) (refused bool, err error) {
	version, err := strconv.ParseInt(r.PostForm.Get(sshVersionField), 10, 64)
	switch {
	case err != nil || version != list.Version():
		return true, s.renderSSH(w, r, http.StatusConflict, site, list, sshChanged, readSSHForm(r.PostForm))
	case s.listLock(r, site) != nil:
		return true, s.renderSSH(w, r, http.StatusConflict, site, list, nil, readSSHForm(r.PostForm))
	}
	return false, nil
}

// sshQueued finishes a request that was to change the keys, with what the store
// returned. what tells the audit log about the change.
func (s *server) sshQueued(w http.ResponseWriter, r *http.Request, what string, id int64, err error) error {
	notice := sshChanged
	switch {
	case errors.Is(err, store.ErrTooManySSHKeys):
		notice = texts.Of("sites_ssh.no_more", "n", api.MaxSSHKeys)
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
	return fmt.Sprintf("%s SSH key %s: %s (%s)", site.Spec.Name(), did, key.Name, key.Key.Fingerprint())
}

func sshTitle(site store.Site) texts.Text {
	return texts.Of("titles.ssh_change", "site", site.Spec.Name())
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
		form.Errors["public_key"] = texts.Of("sites_ssh.key_twice", "name", list.Keys[i].Name)
		ok = false
	}
	switch {
	case !ok:
		err = s.renderSSH(w, r, http.StatusUnprocessableEntity, site, list, nil, form)
	case len(list.Keys) >= api.MaxSSHKeys:
		ok, err = false, s.sshQueued(w, r, "", 0, store.ErrTooManySSHKeys)
	}
	return site, list, key, ok, err
}

// prepareNewKey checks everything about a new key except the code.
func (s *server) prepareNewKey(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, list, key, ok, err := s.newSSHKey(w, r)
	if !ok {
		return nil, false, err
	}
	print := key.Key.Fingerprint()
	lines := []texts.Text{
		texts.Of("sites_ssh.ask_add", "name", texts.Quoted(key.Name), "kind", keyKind(key.Key), "fingerprint", print, "site", site.Spec.Name(), "user", site.Spec.User),
		texts.Sentences(texts.Of("sites_ssh.ask_add_can"), texts.Of("sites_ssh.ask_add_until")),
	}
	if !site.Spec.Enabled {
		lines = append(lines, texts.Of("sites_ssh.ask_add_disabled"))
	}
	along, _ := s.askSSH(r.Context(), site, list).alongside(list, print)
	return texts.Lines(append(lines, along...)...), true, nil
}

// addSSHKey runs after prepareNewKey and with a valid code.
func (s *server) addSSHKey(w http.ResponseWriter, r *http.Request) error {
	site, list, key, ok, err := s.newSSHKey(w, r)
	if !ok {
		return err
	}
	id, err := s.Store.AddSSHKey(r.Context(), site.ID, list.Version(), key, titled(sshTitle(site)), visitOf(r).session.UserID, time.Now())
	return s.sshQueued(w, r, auditedKey(site, "added", key), id, err)
}

// prepareSSHKeys says what it does to apply the keys again, which can let somebody in and end sessions. It takes a code if a key
// gets in that the server does not have now, or if nobody can say.
func (s *server) prepareSSHKeys(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, list, err := s.sshSiteOf(r)
	if err != nil {
		return nil, false, err
	}
	if refused, err := s.refuseSSHForm(w, r, site, list); refused || err != nil {
		return nil, false, err
	}
	question, letsIn := s.askSSH(r.Context(), site, list).applyQuestion(site, list)
	visitOf(r).needsCode = letsIn
	return question, true, nil
}

// applySSHKeys runs after prepareSSHKeys.
func (s *server) applySSHKeys(w http.ResponseWriter, r *http.Request) error {
	site, list, err := s.sshSiteOf(r)
	if err != nil {
		return err
	}
	if refused, err := s.refuseSSHForm(w, r, site, list); refused || err != nil {
		return err
	}
	title := texts.Of("titles.ssh_apply", "site", site.Spec.Name())
	id, err := s.Store.ApplySSHKeys(r.Context(), site.ID, list.Version(), titled(title), visitOf(r).session.UserID, time.Now())
	return s.sshQueued(w, r, texts.InEnglish(title), id, err)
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
		return site, list, key, false, &statusError{http.StatusNotFound, texts.Of("error.no_ssh_key")}
	}
	refused, err := s.refuseSSHForm(w, r, site, list)
	return site, list, list.Keys[i], !refused && err == nil, err
}

// prepareKeyDeletion checks everything about a deletion except the code.
func (s *server) prepareKeyDeletion(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, list, key, ok, err := s.sshKeyAction(w, r)
	if !ok {
		return nil, false, err
	}
	print := key.Key.Fingerprint()
	line := texts.Sentences(texts.Of("sites_ssh.ask_delete", "name", texts.Quoted(key.Name), "fingerprint", print, "site", site.Spec.Name()), texts.Of("sites_ssh.ask_delete_ends"))
	along, _ := s.askSSH(r.Context(), site, list).alongside(list, print)
	return texts.Lines(append([]texts.Text{line}, along...)...), true, nil
}

// deleteSSHKey runs after prepareKeyDeletion and with a valid code.
func (s *server) deleteSSHKey(w http.ResponseWriter, r *http.Request) error {
	site, list, key, ok, err := s.sshKeyAction(w, r)
	if !ok {
		return err
	}
	id, err := s.Store.DeleteSSHKey(r.Context(), site.ID, list.Version(), key.ID, titled(sshTitle(site)), visitOf(r).session.UserID, time.Now())
	return s.sshQueued(w, r, auditedKey(site, "deleted", key.SSHKey), id, err)
}

// unlistedKeyOn returns the key that a form is to delete and that only the server has. ok is
// false if it has answered.
func (s *server) unlistedKeyOn(w http.ResponseWriter, r *http.Request) (site store.Site, list store.SSHKeyList, key unlistedKey, answer sshAnswer, ok bool, err error) {
	if site, list, err = s.sshSiteOf(r); err != nil {
		return
	}
	if refused, err := s.refuseSSHForm(w, r, site, list); refused || err != nil {
		return site, list, key, answer, false, err
	}
	if answer = s.askSSH(r.Context(), site, list); answer.Err != nil {
		return site, list, key, answer, false, &statusError{http.StatusServiceUnavailable, texts.Of("error.keys_unknown")}
	}
	for _, present := range answer.Keys {
		known := slices.ContainsFunc(list.Keys, func(k store.SSHKey) bool { return k.Key.Fingerprint() == present.ID })
		if present.ID == r.PostForm.Get("key") && !known {
			return site, list, unlistedKeyOf(present), answer, true, nil
		}
	}
	return site, list, key, answer, false, &statusError{http.StatusNotFound, texts.Of("error.key_gone")}
}

// prepareUnlistedKeyDeletion checks everything about a deletion except the code.
func (s *server) prepareUnlistedKeyDeletion(w http.ResponseWriter, r *http.Request) (description texts.Text, ok bool, err error) {
	site, list, key, answer, ok, err := s.unlistedKeyOn(w, r)
	if !ok {
		return nil, false, err
	}
	line := texts.Sentences(texts.Of("sites_ssh.ask_delete_unlisted", "name", key.quoted(), "fingerprint", key.ID, "site", site.Spec.Name()), texts.Of("sites_ssh.ask_delete_ends"))
	along, _ := answer.alongside(list, r.PostForm.Get("key"))
	return texts.Lines(append([]texts.Text{line}, along...)...), true, nil
}

// deleteUnlistedKey runs after prepareUnlistedKeyDeletion and with a valid code.
func (s *server) deleteUnlistedKey(w http.ResponseWriter, r *http.Request) error {
	site, list, key, _, ok, err := s.unlistedKeyOn(w, r)
	if !ok {
		return err
	}
	id, err := s.Store.ApplySSHKeys(r.Context(), site.ID, list.Version(), titled(sshTitle(site)), visitOf(r).session.UserID, time.Now(), r.PostForm.Get("key"))
	return s.sshQueued(w, r, fmt.Sprintf("%s SSH key deleted that only the server had: %s (%s)", site.Spec.Name(), texts.InEnglish(key.Name), key.ID), id, err)
}
