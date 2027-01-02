package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The agent tells what a site was refused. Whoever is in the site writes these notes, by connecting to whatever he wants to have
// there. So nothing is allowed because of one: the page lists them, and the owner types what the site needs.

// refusalList is what a site was refused lately.
type refusalList struct {
	Unknown bool      // so an empty list says nothing
	Since   time.Time // when the notes began
	Short   bool      // that is later than Days ago
	Days    int
	More    bool // others may be missing
	Rows    []refusalRow
}

type refusalRow struct {
	Name    texts.Text
	NotTCP  string // the protocol, if it is not TCP
	First   time.Time
	Allowed bool // by now, see api.SiteNetwork.Open
}

func refusalsOf(answer api.SiteNetwork, now time.Time) refusalList {
	list := refusalList{Unknown: answer.Since.IsZero(), Since: answer.Since, Short: now.Sub(answer.Since) < api.NetworkRefusedFor, Days: int(api.NetworkRefusedFor / (24 * time.Hour)), More: answer.More}
	for _, note := range answer.Refused {
		name := noteName(note)
		if note.Address == nil {
			name = texts.Of("sites_network.row_port_here", "port", note.Port)
		}
		row := refusalRow{Name: name, First: note.First, Allowed: answer.Open(note)}
		if !slices.Contains(note.Protocols, "tcp") {
			row.NotTCP = "UDP"
		}
		list.Rows = append(list.Rows, row)
	}
	return list
}

// noteName says what a note is about, within a sentence.
func noteName(n api.NetworkNote) texts.Text {
	if n.Address == nil {
		return texts.Of("sites_network.port_here", "port", n.Port)
	}
	return texts.Of("sites_network.address_port", "address", n.Address, "port", n.Port)
}

// newestRefusal is what the overview says about a site, or nil.
func newestRefusal(answer *api.SiteNetwork) *api.NetworkNote {
	if answer != nil {
		for i, note := range answer.Refused {
			if !answer.Open(note) {
				return &answer.Refused[i]
			}
		}
	}
	return nil
}

// atMost cuts a long list of names, which says then how many more there are.
func atMost(names []texts.Text) []texts.Text { return atMostOf(names, 20) }

func atMostOf(names []texts.Text, most int) []texts.Text {
	if more := len(names) - most; more > 0 {
		return append(names[:most:most], texts.Of("sites_network.n_more", "n", more))
	}
	return names
}

// oneLine keeps a text from elsewhere from being more than one line of a question, or from looking like something else.
func oneLine(text string) string { return onOneLine(text, "") }

// ofLanguages are signs that nobody sees and the texts of some languages have: the spaces at which no line ends, such as before
// a French colon, and what parts and joins the letters of Persian and Hindi.
const ofLanguages = "\u00a0\u202f\u200c\u200d"

// ofNotes are those and the marks of a note, see texts.Note.
const ofNotes = ofLanguages + texts.NoteMarks

func onOneLine(text, stays string) string {
	words := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || !unicode.IsPrint(r) && !strings.ContainsRune(stays, r) })
	return strings.Join(words, " ")
}

// agentSays is a message of the agent as a sentence of its own, whoever has chosen a part of it. In another language its translation gets the
// large letter and the full stop as well.
func agentSays(message string) texts.Text {
	return texts.FromAgent(sentenceEnd(capital(oneLine(message))))
}

// agentAnswer explains an error of an operation whose errors are for people.
func agentAnswer(err error) texts.Text {
	var reported *rpc.Error
	if errors.As(err, &reported) && reported.Code != rpc.CodeUnknownOp && reported.Message != "" {
		return agentSays(reported.Message)
	}
	return aboutAgent(err)
}

// exceptionRow is an exception of the settings of the panel, or of the server.
type exceptionRow struct {
	Value   string // of the form that removes it, see api.NetworkSpec.Texts
	Name    texts.Text
	Missing bool // the server does not have it yet
	Extra   bool // only the server has it
}

// exceptionRows lists the exceptions of the panel and of the server, which is nil if it has not told.
func exceptionRows(panel api.NetworkSpec, server *api.NetworkSpec) (rows []exceptionRow) {
	var there api.NetworkSpec
	if server != nil {
		there = *server
	}
	add := func(network api.NetworkSpec, skip []string, extra bool) {
		names := exceptionNames(network)
		for i, port := range network.Ports {
			names[i] = texts.Of("sites_network.row_port_here", "port", port)
		}
		for i, text := range network.Texts() {
			if !slices.Contains(skip, text) {
				rows = append(rows, exceptionRow{Value: text, Name: names[i], Extra: extra, Missing: server != nil && !slices.Contains(there.Texts(), text)})
			}
		}
	}
	add(panel, nil, false)
	add(there, panel.Texts(), true)
	return rows
}

// networkView is the part of the tab that is loaded separately, because the agent may take its time.
type networkView struct {
	store.Site
	Now          networkNow
	Here, Wanted []texts.Text // on the server and in the panel, if they differ
	Settled      bool         // the overview has the button that applies the settings
	Exceptions   []exceptionRow
	Refused      *refusalList
	Allow        bool // more can be allowed here
	Disabled     bool
}

// Overview is the address of the overview of the site.
func (v networkView) Overview() string { return fmt.Sprintf("/sites/%d", v.ID) }

// settingsInShort says how a site is, as far as the tab is about it and other has something else.
func settingsInShort(spec, other api.SiteSpec) []texts.Text {
	has := []texts.Text{networkSettings(spec.Network)}
	if spec.Network.NoTarget {
		has = append(has, texts.Of("sites_network.in_short_no_target"))
	}
	switch {
	case sameTarget(spec.Proxy, other.Proxy):
	case spec.Proxy == nil:
		has = append(has, texts.Of("sites_network.in_short_no_application"))
	default:
		has = append(has, texts.Of("sites_network.in_short_application", "target", spec.Proxy))
	}
	switch {
	case spec.Enabled == other.Enabled:
	case spec.Enabled:
		has = append(has, texts.Of("sites_network.in_short_enabled"))
	default:
		has = append(has, texts.Of("sites_network.in_short_disabled"))
	}
	return has
}

func (s *server) siteNetworkNow(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderBlock(w, r, "sites_network", "network-loaded", s.networkViewOf(r.Context(), site, s.lockReason(r.Context(), site) != nil))
}

// networkViewOf asks the agent.
func (s *server) networkViewOf(ctx context.Context, site store.Site, locked bool) networkView {
	now, answer := s.networkOf(ctx, site)
	view := networkView{Site: site, Now: now, Settled: siteSettled(site), Disabled: locked || site.Status() == store.SiteWorking}
	view.Allow = len(site.Spec.Network.Texts()) < api.MaxNetworkExceptions
	if answer == nil {
		view.Exceptions = exceptionRows(site.Spec.Network, nil)
		return view
	}
	if now.Differs {
		view.Here, view.Wanted = settingsInShort(*now.Applied, site.Spec), settingsInShort(site.Spec, *now.Applied)
	}
	view.Exceptions = exceptionRows(site.Spec.Network, &now.Applied.Network)
	view.Refused = new(refusalsOf(*answer, s.now()))
	return view
}

// asItWasAsked returns what a question has said, from the field of the form that confirms it, or "" if there is nothing. If that
// was in another language, it is worth nothing: the question is asked again then.
func asItWasAsked(ctx context.Context, form url.Values, field string) string {
	tag, words, _ := strings.Cut(form.Get(field), " ")
	if tag != languageIn(ctx).Tag {
		return ""
	}
	return onOneLine(words, ofNotes)
}

// noteForAnswer writes what a question says into a field of its form, with the language before it, and returns the words as
// asItWasAsked will. If they cannot be written it is "": whoever asks then has to put says itself into the question, which is not
// asked because of that.
func noteForAnswer(ctx context.Context, form url.Values, field string, says texts.Text) string {
	language := languageIn(ctx)
	words, err := language.Note(says)
	if err != nil {
		return ""
	}
	form.Set(field, language.Tag+" "+words)
	return onOneLine(words, ofNotes)
}

// unreadField says why the backup could not be read when the question about a restore was asked. The request that confirms
// it does not try that again: it can take a minute, and the code would have ended.
const unreadField = "network_unread"

// restoredNetwork says for the question before a site is brought back what it reaches then. That is in the backup, which has
// to be read for it. cannotClose says why the server cannot take a site at present, if so.
func (s *server) restoredNetwork(ctx context.Context, want siteRestore, form url.Values, cannotClose texts.Text) []texts.Text {
	unread := func(reason texts.Text) (lines []texts.Text) {
		if cannotClose != nil {
			lines = append(lines, texts.Point(texts.Of("backups_restore.ask_in_the_way", "why", cannotClose)))
		}
		return append(lines, texts.Point(texts.Of("backups_restore.ask_network_unknown", "why", reason)))
	}
	if reason := asItWasAsked(ctx, form, unreadField); reason != "" {
		return unread(texts.Said(reason))
	}
	backup, err := callAgentWithin[api.BackupNetwork](ctx, s, s.backupTimeout, api.OpBackupNetwork, want.SiteRestore)
	if err != nil {
		reason := agentAnswer(err)
		if errors.Is(err, context.DeadlineExceeded) {
			reason = texts.Of("backups_restore.not_read_in_time")
		}
		if words := noteForAnswer(ctx, form, unreadField, reason); words != "" {
			reason = texts.Said(words)
		}
		return unread(reason)
	}
	then := api.SiteSpec{Domain: want.Site, Network: backup.Network, Proxy: backup.Target}
	lines := []texts.Text{texts.Point(texts.Of("backups_restore.ask_closed"))}
	if own, _ := ownTarget(then); own != nil {
		lines[0] = texts.Point(texts.Of("backups_restore.ask_closed_proxy", "application", applicationName(then)))
	}
	if cannotClose != nil {
		lines = append(lines, texts.Point(texts.Of("backups_restore.ask_in_the_way", "why", cannotClose)))
	}
	if then.Proxy != nil {
		lines = append(lines, texts.Point(notRestricted(then), texts.Of("backups_restore.ask_requests_again")))
	}
	if allowed := exceptionNames(then.Network); len(allowed) > 0 {
		lines = append(lines, texts.Point(texts.Of("backups_restore.ask_allowed_again", "exceptions", allowed)))
	}
	return lines
}

// patient lets the answer to a request take longer than the server allows otherwise. nginx waits longer still, see panel.conf.tmpl.
func patient(w http.ResponseWriter, limit time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(limit)) // without it, the answer only comes too late
}
