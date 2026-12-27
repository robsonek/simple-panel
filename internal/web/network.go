package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
)

// What a site reaches in the network is a part of its settings, see api.NetworkSpec. Three things can differ: the settings
// of the panel, what the agent has applied last, and whether the rules for it are in place. Only the last two say what
// counts, so the label of the tab is about them, and "Closed" is there only if both are known. The forms follow the
// settings, because those are what a job sends.

// networkNow is what counts on the server.
type networkNow struct {
	statusLabel
	Text    string
	Network *api.NetworkSpec // what the agent has applied last, nil if that is not known
	Differs bool             // it is not what the panel has, and no job is about to change that
	Problem string           // what is wrong with the rules of the server, if that is known
}

// networkOf asks the agent what a site reaches now.
func (s *server) networkOf(ctx context.Context, site store.Site) networkNow {
	domain := site.Spec.Domain
	unknown := func(text string) networkNow {
		return networkNow{statusLabel: statusLabel{"Not known", "status-secondary"}, Text: text}
	}
	sites, err := s.Store.Sites(ctx)
	if err != nil {
		s.Log.Error("cannot ask about the network of a site", "site", domain.String(), "error", err)
		return unknown("The panel could not find out what this site reaches. The reason is in its log.")
	}
	var others api.SiteListQuery
	for _, other := range sites {
		if other.Spec.Domain != domain {
			others.Except = append(others.Except, other.Spec.Domain)
		}
	}
	var list api.SiteList
	var server api.ServerStatus
	var listErr, serverErr error
	var both sync.WaitGroup
	both.Go(func() { list, listErr = callAgent[api.SiteList](ctx, s, api.OpSiteList, others) })
	both.Go(func() { server, serverErr = callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{}) })
	both.Wait()

	i := slices.IndexFunc(list.Sites, func(record api.SiteRecord) bool { return record.Spec.Domain == domain })
	switch {
	case listErr != nil:
		return unknown(agentProblem(listErr) + " So it is not known what this site reaches right now.")
	case i >= 0:
	case slices.Contains(list.Unsettled, domain):
		return unknown("The last change of this site did not finish, or its settings on the server cannot be read, so it is not known what it reaches right now. Its overview says more.")
	case s.absent(ctx, domain):
		return networkNow{statusLabel: statusLabel{"Not on the server", "status-secondary"}, Text: "The server does not have this site."}
	case list.Sites == nil:
		return unknown("The agent has not told what this site reaches right now.")
	default:
		return networkNow{statusLabel: statusLabel{"Being changed", "status-blue"}, Text: "The site is being changed right now."}
	}

	spec := list.Sites[i].Spec
	now := networkNow{Network: &spec.Network, Problem: server.NetworkProblem}
	now.Differs = !sameNetwork(spec.Network, site.Spec.Network) && site.Status() != store.SiteWorking
	const closed = "The settings on the server close the network of this site, but "
	switch {
	case !spec.Network.Closed:
		now.statusLabel = statusLabel{"Open", "status-secondary"}
		now.Text = "This site reaches everything on this server and in its private network, also the application behind another site, past its password."
	case serverErr != nil:
		now.statusLabel = statusLabel{"Not known", "status-secondary"}
		now.Text = closed + "it is not known whether the rules for that are in place. " + agentProblem(serverErr)
	case server.NetworkProblem != "":
		now.statusLabel = statusLabel{"Not certain", "status-orange"}
		now.Text = closed + sentenceEnd(server.NetworkProblem) + " Until that is repaired, it is not certain what the site reaches. The panel tries it again by itself every few minutes, and the dashboard says how to find out more."
	case server.NetworkUnknown:
		now.statusLabel = statusLabel{"Not known", "status-secondary"}
		now.Text = closed + "the agent has not found out yet whether the rules for that are in place. Load this page again in a moment."
	default:
		now.statusLabel = statusLabel{"Closed", "status-green"}
		now.Text = closedText(spec)
	}
	return now
}

// closedText says what a closed site reaches.
func closedText(spec api.SiteSpec) string {
	reaches := []string{"the internet", "its databases", "the websites on this server", "name servers"}
	if ownTarget(spec) {
		reaches = append(reaches, "its own application at "+spec.Proxy.String())
	}
	text := "This site reaches " + enumerate(reaches) + ". Everything else on this server and in private networks is refused"
	if texts := spec.Network.Texts(); len(texts) > 0 {
		return text + ", except for " + enumerate(texts) + "."
	}
	return text + ", so somebody who has broken into the site gets no further."
}

// ownTarget reports whether a closed site reaches the target of its requests without an exception. The agent looks no name
// up for that.
func ownTarget(spec api.SiteSpec) bool {
	if spec.Proxy == nil {
		return false
	}
	target, err := url.Parse(spec.Proxy.String())
	if err != nil {
		return false
	}
	_, err = netip.ParseAddr(target.Hostname())
	return err == nil || target.Hostname() == "localhost"
}

func sameNetwork(a, b api.NetworkSpec) bool {
	return a.Closed == b.Closed && slices.Equal(a.Texts(), b.Texts())
}

// networkInShort says in a few words what a site reaches.
func networkInShort(spec api.NetworkSpec) string {
	switch texts := spec.Texts(); {
	case !spec.Closed:
		return "open"
	case len(texts) == 0:
		return "closed, without exceptions"
	default:
		return "closed, except for " + enumerate(texts)
	}
}

// networkTab is the data of the tab.
type networkTab struct {
	Now          networkNow
	Here, Wanted string   // on the server and in the panel, if they differ
	Settled      bool     // the overview has the button that applies the settings
	Exceptions   []string // of the settings
	Full         bool     // there can be no more
	CannotClose  string   // why, if the site is open

	Port, Network, NetworkPort string // of the forms
	Errors                     map[string]string

	Resend bool   // the forms can be sent again although a job runs
	Locked string // why the forms cannot be used, see lockReason
}

func readNetworkTab(form url.Values) networkTab {
	field := func(name string) string { return strings.TrimSpace(form.Get(name)) }
	return networkTab{Port: field("port"), Network: field("network"), NetworkPort: field("network_port"), Errors: map[string]string{}}
}

func (s *server) renderNetwork(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice string, tab networkTab) error {
	tab.Locked = s.lockReason(r.Context(), site)
	tab.Now = s.networkOf(r.Context(), site)
	tab.Settled = siteSettled(site)
	tab.Exceptions = site.Spec.Network.Texts()
	tab.Full = len(tab.Exceptions) >= api.MaxNetworkExceptions
	if tab.Now.Differs {
		tab.Here, tab.Wanted = networkInShort(*tab.Now.Network), networkInShort(site.Spec.Network)
	}
	if !site.Spec.Network.Closed && tab.Now.Problem != "" {
		tab.CannotClose = cannotClose(tab.Now.Problem)
	}
	return s.renderSite(w, r, status, "sites_network", site, notice, tab)
}

// cannotClose says why no network of a site can be closed at present.
func cannotClose(problem string) string {
	return "This server cannot close the network of a site at present: " + sentenceEnd(problem) + " The page Server says how to find out more."
}

func (s *server) siteNetworkPage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderNetwork(w, r, http.StatusOK, site, "", networkTab{})
}

// networkLine is what the overview says about the network of a site.
type networkLine struct {
	Site int64
	networkNow
}

// siteNetworkLine is a part of the overview that is loaded separately.
func (s *server) siteNetworkLine(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderBlock(w, "sites_show", "network-line", networkLine{site.ID, s.networkOf(r.Context(), site)})
}

// Exceptions says how many the server has.
func (n networkNow) Exceptions() string {
	if n.Network == nil || !n.Network.Closed || len(n.Network.Texts()) == 0 {
		return ""
	}
	return counted(len(n.Network.Texts()), "exception")
}

// networkChange is what a form of the tab does.
type networkChange struct {
	Title    string // of the job
	Question string
	After    api.NetworkSpec
}

// networkPlan says what a form does to the network of a site. It returns a notice if there is nothing to do or it cannot be
// done, and what is wrong with a field in the Errors of the tab.
type networkPlan func(ctx context.Context, site store.Site, tab *networkTab, form url.Values) (change networkChange, notice string)

// networkToChange returns the site of a form and what the form does. ok is false if it has answered.
func (s *server) networkToChange(w http.ResponseWriter, r *http.Request, plan networkPlan) (site store.Site, change networkChange, ok bool, err error) {
	if site, err = s.siteOf(r); err != nil {
		return
	}
	tab := readNetworkTab(r.PostForm)
	refuse := func(status int, notice string) (store.Site, networkChange, bool, error) {
		return site, change, false, s.renderNetwork(w, r, status, site, notice, tab)
	}
	switch {
	case versionOf(r) != site.Version():
		return refuse(http.StatusConflict, networkChanged)
	case site.Status() == store.SiteWorking:
		tab.Resend = true
		return refuse(http.StatusConflict, "A job of this site has not ended yet, so nothing was done. Send the form again once it has.")
	case s.lockReason(r.Context(), site) != "":
		return refuse(http.StatusConflict, "")
	}
	change, notice := plan(r.Context(), site, &tab, r.PostForm)
	switch {
	case notice != "":
		return refuse(http.StatusConflict, notice)
	case len(tab.Errors) > 0:
		return refuse(http.StatusUnprocessableEntity, "")
	}
	if err := change.After.Check(); err != nil {
		return refuse(http.StatusUnprocessableEntity, sentence(err)+" Nothing was done.")
	}
	return site, change, true, nil
}

const networkChanged = "This site was changed meanwhile, so nothing was done. This is its current state."

// prepareNetwork checks everything about a change except the code, and says what it does.
func (s *server) prepareNetwork(plan networkPlan) prepare {
	return func(w http.ResponseWriter, r *http.Request) (description string, ok bool, err error) {
		_, change, ok, err := s.networkToChange(w, r, plan)
		return change.Question, ok, err
	}
}

// changeNetwork runs after prepareNetwork. What it stores was made from the version of the site that the question was about,
// and only that version gets it.
func (s *server) changeNetwork(plan networkPlan) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		site, change, ok, err := s.networkToChange(w, r, plan)
		if !ok {
			return err
		}
		changed, err := s.Store.UpdateSite(r.Context(), site.ID, versionOf(r), func(spec *api.SiteSpec) { spec.Network = change.After },
			change.Title, visitOf(r).session.UserID, time.Now())
		if errors.Is(err, store.ErrSiteChanged) { // a moment ago
			if site, err = s.siteOf(r); err != nil {
				return err
			}
			return s.renderNetwork(w, r, http.StatusConflict, site, networkChanged, readNetworkTab(r.PostForm))
		}
		return s.siteJob(w, r, api.OpSiteApply, change.Title, changed, err)
	}
}

// closeNetwork is a networkPlan.
func (s *server) closeNetwork(ctx context.Context, site store.Site, _ *networkTab, _ url.Values) (change networkChange, notice string) {
	name := site.Spec.Domain.String()
	if site.Spec.Network.Closed {
		return change, "The settings of this site close its network already, so nothing was done."
	}
	// Without an answer the agent decides, which closes nothing without the rules.
	if server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{}); err == nil && server.NetworkProblem != "" {
		return change, cannotClose(server.NetworkProblem) + " Nothing was changed."
	}
	stays := "the internet, its databases, the websites on this server and name servers"
	if ownTarget(site.Spec) {
		stays += ", and its own application at " + site.Spec.Proxy.String()
	}
	return networkChange{
		Title: "Close the network of " + name,
		After: api.NetworkSpec{Closed: true},
		Question: strings.Join([]string{
			"This closes the network of " + name + ".",
			"- Stays: " + stays + ".",
			"- Refused from then on: everything else on this server, such as a mail server, SSH, the panel, containers, services that you have set up yourself and the applications behind other sites, and everything in private networks.",
			"- Ends: each connection to one of these that the site has at that moment.",
			"- Try it afterwards: have the site send a mail, such as one for a lost password, and use what needs another server or service.",
			"- If something does not work any more: its log most likely has \"Connection refused\", with an address and a port. Allow just that on the tab Network, or let the site reach everything again.",
		}, "\n"),
	}, ""
}

// openNetwork is a networkPlan.
func (s *server) openNetwork(_ context.Context, site store.Site, _ *networkTab, _ url.Values) (change networkChange, notice string) {
	name := site.Spec.Domain.String()
	if !site.Spec.Network.Closed {
		return change, "By its settings, this site reaches everything already, so nothing was done."
	}
	lines := []string{
		"This opens the network of " + name + ". The site, and whoever has broken into it, then reaches everything on this server and in its private networks.",
		"- On this server: also the applications behind other sites, past their passwords, and mail servers, SSH, containers, the panel and everything else that waits for connections, now or later.",
		"- In private networks: every other server and device that this one reaches.",
	}
	if texts := site.Spec.Network.Texts(); len(texts) > 0 {
		lines = append(lines, "- Forgotten: what you have allowed one by one, "+enumerate(texts)+". If you close the network again, it begins without that.")
	}
	return networkChange{Title: "Open the network of " + name, Question: strings.Join(lines, "\n")}, ""
}

const (
	needsNoException = "By its settings, this site reaches everything, so it needs no exception. Nothing was done."
	noMoreExceptions = "This site has 20 exceptions, the most there can be, so nothing was added. Remove one first."
	forWholeSite     = "- For whom: everything that runs in the site, and so also whoever has broken into it."
)

// allowPort is a networkPlan.
func (s *server) allowPort(ctx context.Context, site store.Site, tab *networkTab, _ url.Values) (change networkChange, notice string) {
	before := site.Spec.Network
	if notice = noExceptionFor(before); notice != "" {
		return change, notice
	}
	port, err := ident.ParsePort(tab.Port)
	switch {
	case tab.Port == "":
		tab.Errors["port"] = "Enter a port from 1 to 65535."
	case err != nil:
		tab.Errors["port"] = sentence(err)
	case slices.Contains(before.Ports, port):
		tab.Errors["port"] = "This port is allowed already."
	case slices.Contains([]string{"53", "80", "443"}, port.String()):
		tab.Errors["port"] = "A closed site reaches the websites on this server and looks up names without an exception, so this port needs none."
	default:
		if reason := s.refusedPort(ctx, port); reason != "" {
			tab.Errors["port"] = reason
		}
	}
	if len(tab.Errors) > 0 {
		return change, ""
	}
	name := site.Spec.Domain.String()
	lines := []string{
		fmt.Sprintf("This lets %s reach port %s of this server, over TCP and UDP.", name, port),
		"- What that opens: whatever waits for connections there, now or later, whoever it belongs to. If it is the application of another site, this one gets to it past its password.",
		forWholeSite,
	}
	if port.String() == "3306" {
		lines = append(lines, "- Not needed for: the databases of the site, which it reaches at 127.0.0.1 without an exception.")
	}
	after := before
	after.Ports = append(slices.Clone(before.Ports), port)
	return networkChange{Title: fmt.Sprintf("Allow port %s of this server for %s", port, name), Question: strings.Join(lines, "\n"), After: after}, ""
}

// refusedPort asks the agent whether a port is one that nobody can rely on, and returns why it cannot be allowed then. Such a
// port is no target of a proxy either, for the same reason. Without an answer it returns "": the agent looks again when it
// applies the site.
func (s *server) refusedPort(ctx context.Context, port ident.Port) string {
	target, err := ident.ParseProxyTarget("http://127.0.0.1:" + port.String())
	if err != nil {
		return sentence(err)
	}
	verdict, err := callAgent[api.TargetVerdict](ctx, s, api.OpSiteCheckTarget, api.SiteTarget{Target: target})
	if err != nil || verdict.Refusal == "" {
		return ""
	}
	return sentence(errors.New(verdict.Refusal))
}

// allowNetwork is a networkPlan.
func (s *server) allowNetwork(_ context.Context, site store.Site, tab *networkTab, _ url.Values) (change networkChange, notice string) {
	before := site.Spec.Network
	if notice = noExceptionFor(before); notice != "" {
		return change, notice
	}
	access, ok := tab.access(before)
	if !ok {
		return change, ""
	}
	name := site.Spec.Domain.String()
	opens := "every port of " + access.Text() + ", over TCP and UDP"
	if access.Port != nil {
		opens = access.Text() + ", over TCP and UDP"
	}
	lines := []string{fmt.Sprintf("This lets %s reach %s.", name, opens)}
	if !access.Network.IsSingleIP() {
		lines = append(lines, fmt.Sprintf("- What that opens: every server and device from %s to %s, now or later.", access.Network.Addr(), lastAddress(access.Network)))
	}
	lines = append(lines, forWholeSite, "- Stays closed: this server itself, also at an address of its own in that network. That takes a port of this server.")
	if i := slices.IndexFunc(before.Networks, func(other api.NetworkAccess) bool { return covers(other, access) }); i >= 0 {
		lines = append(lines, "- Changes nothing yet: "+before.Networks[i].Text()+" is allowed already and includes it. It counts once you remove that.")
	}
	after := before
	after.Networks = append(slices.Clone(before.Networks), access)
	return networkChange{Title: "Allow " + access.Text() + " for " + name, Question: strings.Join(lines, "\n"), After: after}, ""
}

// access reads the exception for a network. ok is false if the tab says at a field what is wrong.
func (tab *networkTab) access(before api.NetworkSpec) (access api.NetworkAccess, ok bool) {
	network, err := ident.ParseNetwork(tab.Network)
	switch {
	case tab.Network == "":
		tab.Errors["network"] = "Enter an address or a network, such as 10.0.0.5 or 10.0.0.0/24."
	case errors.Is(err, ident.ErrEverybody):
		tab.Errors["network"] = "This is every address there is. To allow all of that, let the site reach everything."
	case err != nil:
		tab.Errors["network"] = sentence(err)
	default:
		access.Network = network
		if err := access.Check(); err != nil {
			tab.Errors["network"] = sentence(err)
		}
	}
	if tab.NetworkPort != "" {
		port, err := ident.ParsePort(tab.NetworkPort)
		if err != nil {
			tab.Errors["network_port"] = sentence(err)
		}
		access.Port = &port
	}
	if len(tab.Errors) == 0 && slices.ContainsFunc(before.Networks, func(other api.NetworkAccess) bool { return other.Text() == access.Text() }) {
		tab.Errors["network"] = access.Text() + " is allowed already."
	}
	return access, len(tab.Errors) == 0
}

func noExceptionFor(network api.NetworkSpec) string {
	switch {
	case !network.Closed:
		return needsNoException
	case len(network.Texts()) >= api.MaxNetworkExceptions:
		return noMoreExceptions
	}
	return ""
}

// covers reports whether whole opens all that part opens.
func covers(whole, part api.NetworkAccess) bool {
	if whole.Port != nil && (part.Port == nil || *whole.Port != *part.Port) {
		return false
	}
	return whole.Network.Bits() <= part.Network.Bits() && whole.Network.Contains(part.Network.Addr())
}

func lastAddress(network netip.Prefix) netip.Addr {
	address := network.Addr().AsSlice()
	for bit := network.Bits(); bit < 8*len(address); bit++ {
		address[bit/8] |= 0x80 >> (bit % 8)
	}
	last, _ := netip.AddrFromSlice(address) // it has the length of an address
	return last
}

// removeException is a networkPlan.
func (s *server) removeException(_ context.Context, site store.Site, _ *networkTab, form url.Values) (change networkChange, notice string) {
	before, name := site.Spec.Network, site.Spec.Domain.String()
	texts := before.Texts()
	i := slices.Index(texts, form.Get("exception"))
	if i < 0 {
		return change, "This site does not have this exception any more, so nothing was done."
	}
	after := before
	var part *api.NetworkAccess
	if i < len(before.Ports) {
		after.Ports = slices.Delete(slices.Clone(before.Ports), i, i+1)
	} else {
		part = &before.Networks[i-len(before.Ports)]
		after.Networks = slices.Delete(slices.Clone(before.Networks), i-len(before.Ports), i-len(before.Ports)+1)
	}
	left := "nothing else"
	if rest := after.Texts(); len(rest) > 0 {
		left = enumerate(rest)
	}
	lines := []string{
		fmt.Sprintf("From then on, %s does not reach %s any more.", name, texts[i]),
		"- Ends: each connection there that the site has at that moment. What needs it gets \"Connection refused\".",
		"- Still allowed one by one: " + left + ".",
	}
	if part != nil {
		if by := slices.IndexFunc(after.Networks, func(other api.NetworkAccess) bool { return covers(other, *part) }); by >= 0 {
			lines[0] = fmt.Sprintf("This removes the exception for %s. The site still reaches all of it, because %s is allowed as well.", texts[i], after.Networks[by].Text())
			lines = slices.Delete(lines, 1, 2)
		}
	}
	return networkChange{Title: "No longer allow " + texts[i] + " for " + name, Question: strings.Join(lines, "\n"), After: after}, ""
}
