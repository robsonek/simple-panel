package web

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the tab SSH and its questions say about who can log in.

// sshAnswer is what the server has, next to the list of the panel.
type sshAnswer struct {
	api.SSHKeysStatus
	Err error
	// Compared: a difference is not only a matter of time, because nothing is being applied.
	Compared bool
	Applying bool // the keys themselves are
}

func (s *server) askSSH(ctx context.Context, site store.Site, list store.SSHKeyList) sshAnswer {
	state, err := callAgent[api.SSHKeysStatus](ctx, s, api.OpSSHKeysStatus, api.SiteRef{Domain: site.Spec.Domain})
	pending, _ := splitApply(list.Applied)
	return sshAnswer{state, err, err == nil && pending == nil && site.Status() != store.SiteWorking, pending != nil}
}

// missing returns the keys of the list that the server certainly does not have.
func (a sshAnswer) missing(list store.SSHKeyList) (keys []store.SSHKey) {
	for _, key := range list.Keys {
		if a.Compared && !slices.ContainsFunc(a.Keys, func(present api.PresentKey) bool { return present.ID == key.Key.Fingerprint() }) {
			keys = append(keys, key)
		}
	}
	return keys
}

// unlisted returns the keys that only the server has. While something is being applied, that can be a matter of time, but
// they let somebody in.
func (a sshAnswer) unlisted(list store.SSHKeyList) (keys []unlistedKey) {
	for _, key := range a.Keys {
		if !slices.ContainsFunc(list.Keys, func(known store.SSHKey) bool { return known.Key.Fingerprint() == key.ID }) {
			keys = append(keys, unlistedKeyOf(key))
		}
	}
	return keys
}

// unlistedKey is a key that only the server has.
type unlistedKey struct {
	ID   string // api.PresentKey.ID
	Name texts.Text
}

// unlistedKeyOf shows a name that whoever has written the line has chosen.
func unlistedKeyOf(key api.PresentKey) unlistedKey {
	shown := unlistedKey{visible([]byte(key.ID)), texts.Of("sites_ssh.no_name")}
	if name := strings.Join(strings.Fields(visible([]byte(key.Name))), " "); name != "" {
		shown.Name = texts.Verbatim(name)
	}
	return shown
}

// fill adds to the tab what the server has.
func (tab *sshTab) fill(site store.Site, list store.SSHKeyList, answer sshAnswer) {
	user := site.Spec.User.String()
	missing := answer.missing(list)
	for _, key := range list.Keys {
		tab.Keys = append(tab.Keys, sshKeyRow{key, slices.ContainsFunc(missing, func(k store.SSHKey) bool { return k.ID == key.ID })})
	}
	tab.Unlisted, tab.Missing, tab.Compared = answer.unlisted(list), len(missing) > 0, answer.Compared
	if answer.Err != nil {
		tab.Unknown = aboutAgent(answer.Err)
	} else if problem := oneLine(answer.Problem); problem != "" {
		tab.Problem = sentenceEnd(capital(problem))
	}
	tab.Reapply = tab.Failed != nil || tab.Missing || answer.Compared && answer.Repairable
	tab.NotCompared = answer.Err == nil && !answer.Compared && !answer.Applying
	listed := len(tab.Keys)+len(tab.Unlisted) > 0
	tab.Disabled = !site.Spec.Enabled && (listed || tab.Unknown != nil || tab.Problem != "")
	tab.NeedsKey = !listed
	switch {
	case answer.nobody(list):
		tab.Who = texts.Of("sites_ssh.nobody", "user", user)
	case !listed:
		tab.Who = texts.Of("sites_ssh.no_key")
	case answer.Compared && !tab.Missing && answer.Problem == "":
		tab.Who = texts.Of("sites_ssh.who", "user", user)
	default:
		tab.Who = texts.Of("sites_ssh.who_gets_in", "user", user)
	}
}

// nobody reports whether nobody can log in to a site, for certain: the panel has no key, no change is under way, and the server
// has looked and says so.
func (a sshAnswer) nobody(list store.SSHKeyList) bool {
	return a.Compared && a.Closed && len(a.Keys)+len(list.Keys) == 0
}

// alongside says for a question what else the job of a change does. It brings all keys of the panel, also one that somebody has
// removed on the server, and finishes the removals of a job that has failed. about is the key that the question is about already.
// letsIn says that it brings a key back, or that nobody knows whether it does.
func (a sshAnswer) alongside(list store.SSHKeyList, about string) (lines []string, letsIn bool) {
	add := func(text texts.Text) { lines = append(lines, point(text)) }
	keys, unknown := a.missing(list), !a.Compared && !a.Applying // what is being applied was confirmed a moment ago
	if unknown {
		keys = list.Keys
	}
	// Each of them, however many: this is what somebody confirms.
	for _, key := range keys {
		name, print := inQuotes(key.Name), key.Key.Fingerprint()
		switch {
		case print == about:
			continue
		case !unknown:
			add(texts.Of("sites_ssh.ask_missing", "name", name, "fingerprint", print))
		default:
			if !letsIn {
				add(texts.Of("sites_ssh.ask_not_known"))
			}
			add(texts.Of("sites_ssh.ask_lets_in", "name", name, "fingerprint", print))
		}
		letsIn = true
	}
	for _, id := range unfinishedRemovals(list) {
		if id == about {
			continue
		}
		if i := slices.IndexFunc(a.Keys, func(key api.PresentKey) bool { return key.ID == id }); i >= 0 {
			add(texts.Of("sites_ssh.ask_unfinished", "name", unlistedKeyOf(a.Keys[i]).quoted(), "fingerprint", visible([]byte(id))))
		} else {
			add(texts.Of("sites_ssh.ask_unfinished_gone", "fingerprint", visible([]byte(id))))
		}
	}
	return lines, letsIn
}

// inQuotes is a name for a question, which has it in quotation marks. Whoever has made the key can have chosen the name, and
// must not end it there and go on with a fingerprint of his own.
func inQuotes(name string) string { return strings.ReplaceAll(name, `"`, "'") }

func (k unlistedKey) quoted() string { return inQuotes(texts.InEnglish(k.Name)) }

// unfinishedRemovals returns the api.PresentKey.ID of what the last job was to remove, if it has not succeeded. The next one does
// that, see Store.ApplySSHKeys, but for keys that are in the list again.
func unfinishedRemovals(list store.SSHKeyList) []string {
	last := list.Apply
	if last == nil || last.Status == store.JobSucceeded {
		return nil
	}
	var request api.SSHKeysApply
	if err := json.Unmarshal(last.Payload, &request); err != nil {
		return nil // then the store makes no job either
	}
	return slices.DeleteFunc(request.Remove, func(id string) bool {
		return slices.ContainsFunc(list.Keys, func(key store.SSHKey) bool { return key.Key.Fingerprint() == id })
	})
}

// applyQuestion says what it does to apply the keys again.
func (a sshAnswer) applyQuestion(site store.Site, list store.SSHKeyList) (question string, letsIn bool) {
	lines := []string{inQuestion(texts.Of("sites_ssh.ask_apply", "site", site.Spec.Domain))}
	stay := len(a.unlisted(list))
	for _, id := range unfinishedRemovals(list) {
		if slices.ContainsFunc(a.unlisted(list), func(key unlistedKey) bool { return key.ID == id }) {
			stay--
		}
	}
	if stay > 0 {
		lines = append(lines, point(texts.Of("sites_ssh.ask_stays", "n", stay)))
	}
	along, letsIn := a.alongside(list, "")
	lines = append(lines, along...)
	switch {
	case len(unfinishedRemovals(list)) > 0:
	case len(list.Keys) == 0 && !a.Compared:
		lines = append(lines, point(texts.Of("sites_ssh.ask_ends_maybe")))
	case len(list.Keys) == 0 && stay == 0:
		lines = append(lines, point(texts.Of("sites_ssh.ask_ends")))
	default:
		lines = append(lines, point(texts.Of("sites_ssh.ask_goes_on")))
	}
	return strings.Join(lines, "\n"), letsIn
}
