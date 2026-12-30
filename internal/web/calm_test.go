package web

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// The four things that the page Server says if all is well. None of them may be there because something is missing.
const (
	calmUpdates   = "Up to date looked "
	calmAutomatic = "Automatic updates: on for everything listed here"
	calmPHP       = "PHP of 1 site, running a.example"
	calmAdvice    = "None right now."
)

// doubt is a value of an answer of the agent that is bad, or says that something is not known.
type doubt struct {
	bad   func(p *serverPanel)
	takes string // which of the four words go then, one after the other, or stays
	says  string // what the page says about it
}

// noDoubt is for a field without such a value, and says why to whoever reads it.
func noDoubt(string) []doubt { return []doubt{} }

func inUpdates(change func(u *api.UpdatesList), takes, says string) doubt {
	return doubt{func(p *serverPanel) { change(&p.updates) }, takes, says}
}

func inSource(change func(s *api.UpdateSource), takes, says string) doubt {
	return doubt{func(p *serverPanel) { change(p.source("nginx")) }, takes, says}
}

func inLast(last api.UpdatesRun, takes, says string) doubt {
	return doubt{func(p *serverPanel) {
		last.Began = p.time.Add(-time.Hour)
		p.updates.Last = &last
	}, takes, says}
}

func inPHP(change func(s *api.ServiceState), says string) doubt {
	return doubt{func(p *serverPanel) { change(&p.services.Services[len(p.services.Services)-1]) }, calmPHP, says}
}

func inSettings(change func(s *api.ServerSettings), says string) doubt {
	return doubt{func(p *serverPanel) { change(&p.settings) }, calmAdvice, says}
}

func inStatus(change func(s *api.ServerStatus), takes, says string) doubt {
	return doubt{func(p *serverPanel) { change(&p.status) }, takes, says}
}

func inMails(change func(n *api.NotifyStatus), takes, says string) doubt {
	return doubt{func(p *serverPanel) { change(&p.notify) }, takes, says}
}

// stays is for what none of the four words is about. The page says it nevertheless.
const stays = "none of them"

const calmLists = calmUpdates + "|" + calmAutomatic

// doubts has every field of the answers that these words come from. A new field has to be added, after an answer to the
// question what the page says if it is bad.
var doubts = map[reflect.Type]map[string][]doubt{
	reflect.TypeFor[api.UpdatesList](): {
		"Pending": {
			inUpdates(func(u *api.UpdatesList) {
				u.Pending = []api.Update{{Name: "a", From: "1", To: "2", Source: api.SourceDebian}}
			}, calmUpdates, "Debian a: 1 → 2 Install"),
			inUpdates(func(u *api.UpdatesList) {
				u.Pending = []api.Update{{Name: "docker-ce", From: "1", To: "2", Source: api.SourceOther}}
			}, calmLists, "Automatic updates: on, but not for other repositories"),
		},
		"Unknown": {inUpdates(func(u *api.UpdatesList) { u.Unknown = "apt says no" }, calmLists, "The pending updates are not known apt says no.")},
		"Looking": {inUpdates(func(u *api.UpdatesList) { u.Unknown, u.Looking = "apt is still looking", true }, calmLists, "This could not be checked: the pending updates. apt is still looking.")},
		"Kept":    {inUpdates(func(u *api.UpdatesList) { u.Kept = []string{"x"} }, calmLists, "Held back: x")},
		"Held":    {inUpdates(func(u *api.UpdatesList) { u.Kept, u.Held = []string{"x"}, []string{"x"} }, calmLists, "Not for packages that are held back.")},
		"KeptSince": {doubt{func(p *serverPanel) { p.updates.Kept, p.updates.KeptSince = []string{"x"}, p.time.Add(-100*time.Hour) }, calmLists,
			"One of them has been waiting since"}},
		"Unfinished":    {inUpdates(func(u *api.UpdatesList) { u.Unfinished = []string{"x"} }, calmLists, "Packages are only half installed. Whatever needs them may not work: x. It installs no update. Finish the installation")},
		"Unmet":         {inUpdates(func(u *api.UpdatesList) { u.Unmet = true }, calmLists, "Automatic updates: blocked until the installation is finished")},
		"Repair":        {inUpdates(func(u *api.UpdatesList) { u.Unmet, u.Repair = true, []api.Update{{Name: "a", To: "2"}} }, calmLists, "It installs 1 package and nothing else a: 2, new")},
		"RepairProblem": {inUpdates(func(u *api.UpdatesList) { u.Unmet, u.RepairProblem = true, "no idea" }, calmLists, "What else is needed is not known: no idea")},
		"Busy":          {inUpdates(func(u *api.UpdatesList) { u.Busy = true }, calmLists, "Packages are being installed or removed")},
		"Script": {doubt{func(p *serverPanel) {
			p.updates.Busy, p.updates.Script = true, &api.PackageScript{Command: "dpkg", Since: p.time.Add(-2 * time.Hour)}
		}, calmLists, "Work on packages has been going on since"}},
		"Refreshed": {
			inUpdates(func(u *api.UpdatesList) { u.Refreshed = time.Time{} }, calmLists, "Not known The server has not looked for updates yet."),
			inUpdates(func(u *api.UpdatesList) { u.Refreshed = u.Refreshed.Add(-staleLists) }, calmUpdates, "Nothing to install looked 20 Dec 2026"),
		},
		"Tried":        {inUpdates(func(u *api.UpdatesList) { u.Tried = u.Tried.Add(-staleLists) }, calmLists, "Updates have not been looked for since 20 Dec 2026")},
		"Soon":         {inUpdates(func(u *api.UpdatesList) { u.Refreshed, u.Tried, u.Soon = time.Time{}, time.Time{}, true }, calmLists, "Not known yet The server looks for updates in a few minutes.")},
		"Problems":     {inUpdates(func(u *api.UpdatesList) { u.Problems = []api.SourceProblem{{Message: "no key"}} }, calmLists, "Not all lists of packages can be read.")},
		"Sources":      noDoubt("see UpdateSource"),
		"Security":     {inUpdates(func(u *api.UpdatesList) { u.Security = false }, calmAutomatic, "Automatic updates: on, but not for security updates of Debian")},
		"Off":          {inUpdates(func(u *api.UpdatesList) { u.Off = []string{"a timer does not run"} }, calmAutomatic, "The reason: a timer does not run.")},
		"Days":         {inUpdates(func(u *api.UpdatesList) { u.Days = []string{"Mon"} }, calmAutomatic, "Only on Mon.")},
		"Only":         {inUpdates(func(u *api.UpdatesList) { u.Only = []string{"x"} }, calmAutomatic, "Only some packages.")},
		"Left":         {inUpdates(func(u *api.UpdatesList) { u.Left = []string{"x"} }, calmAutomatic, "Some packages are left out.")},
		"Overdue":      {inUpdates(func(u *api.UpdatesList) { u.Overdue = []string{"x"} }, calmLists, "Security updates are waiting.")},
		"OverdueSince": {inUpdates(func(u *api.UpdatesList) { u.Overdue, u.OverdueSince = []string{"x"}, u.Tried }, calmLists, "Security updates of Debian have been waiting since")},
		"Last":         noDoubt("see UpdatesRun"),
	},
	reflect.TypeFor[api.UpdateSource](): {
		"Name":    noDoubt("it only says which one it is"),
		"Host":    {inSource(func(s *api.UpdateSource) { s.Host, s.Altered = "", "/etc/x" }, calmLists, "Not known: nginx.")},
		"Auto":    {inSource(func(s *api.UpdateSource) { s.Auto = false }, calmAutomatic, "Automatic updates of nginx are turned off, but go on")},
		"Really":  {inSource(func(s *api.UpdateSource) { s.Really = false }, calmAutomatic, "Automatic updates: on, but not for nginx")},
		"Pattern": noDoubt("Really says whether there is one"),
		"Altered": {
			inSource(func(s *api.UpdateSource) { s.Altered = "/etc/x" }, calmLists, "The repository of nginx was changed"),
			inSource(func(s *api.UpdateSource) { s.Altered, s.Auto, s.Really = "/etc/x", false, false }, calmLists, "Automatic updates: on, but not for nginx"),
		},
		"KeyEnds": {inSource(func(s *api.UpdateSource) { s.KeyEnds = time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC) }, calmAutomatic, "The key of the repository ends: nginx.")},
		"KeyProblem": {inSource(func(s *api.UpdateSource) {
			s.KeyEnds, s.KeyProblem = time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), "no answer"
		}, calmAutomatic, "has none: no answer.")},
	},
	reflect.TypeFor[api.UpdatesRun](): {
		"Sources": noDoubt("it only says what the last one was about"),
		"Began":   noDoubt("it only says when"),
		"Ended":   {inLast(api.UpdatesRun{}, calmLists, "The last installation of updates was cut off. It began at 23 Dec 2026, 09:01 UTC . Nothing of it is left to finish")},
		"Running": {inLast(api.UpdatesRun{Running: true}, calmLists, "Nothing to install")},
		"Error":   {inLast(api.UpdatesRun{Ended: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), Error: "no room"}, calmLists, "The last installation of updates did not succeed no room.")},
		"Updates": noDoubt("it only says what the last one was about"),
	},
	reflect.TypeFor[api.ServiceList](): {
		"Services":   noDoubt("see ServiceState"),
		"OldUnknown": {doubt{func(p *serverPanel) { p.services.OldUnknown = true }, calmPHP, "PHP of 1 site, running, but it is not known whether it is updated"}},
	},
	reflect.TypeFor[api.ServiceState](): {
		"ServiceRef": noDoubt("it only says which one it is"),
		"State": {
			inPHP(func(s *api.ServiceState) { s.State = api.ServiceStopped }, "PHP of a.example Stopped"),
			inPHP(func(s *api.ServiceState) { s.State = "something new" }, "PHP of a.example Not known"),
		},
		"Since":    noDoubt("a row without it only says less"),
		"Disabled": {inPHP(func(s *api.ServiceState) { s.Disabled = true }, "Running, but turned off After the next restart of the server, it does not run, and the site shows only errors.")},
		"OldSince": {inPHP(func(s *api.ServiceState) { s.OldSince = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC) }, "Running in the old version")},
		"OldReason": {inPHP(func(s *api.ServiceState) {
			s.OldSince, s.OldReason = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), "no room"
		}, "not in force: no room.")},
		"Instead": {inPHP(func(s *api.ServiceState) { s.State, s.Instead = api.ServiceMissing, "x" }, "Replaced by x")},
	},
	reflect.TypeFor[api.ServerSettings](): {
		"MemoryMB":    {inSettings(func(s *api.ServerSettings) { s.MemoryMB = 0 }, "could not be checked: how much memory the server has")},
		"SwapMB":      {inSettings(func(s *api.ServerSettings) { s.SwapMB = -1 }, "could not be checked: the swap"), inSettings(func(s *api.ServerSettings) { s.SwapMB = 0 }, "This server has no swap")},
		"FreeMB":      {inSettings(func(s *api.ServerSettings) { s.SwapMB, s.FreeMB = 0, -1 }, "could not be checked: how much of the disk with / is free")},
		"SwapFile":    noDoubt("it only counts without a swap"),
		"ClockSynced": {inSettings(func(s *api.ServerSettings) { s.ClockSynced = false }, "The clock of this server is not synchronized")},
		"ClockKnown":  {inSettings(func(s *api.ServerSettings) { s.ClockKnown = false }, "could not be checked: whether the clock is right")},
		"ClockSoon":   {inSettings(func(s *api.ServerSettings) { s.ClockKnown, s.ClockSoon = false, true }, "it takes some minutes until the clock is set")},
		"Zone":        noDoubt("the section State says it"),
		"Access": {
			{func(p *serverPanel) { p.settings.Access = nil }, stays, "Password in front of the panel Not known"},
			{func(p *serverPanel) { p.settings.Access = &api.PanelAccess{Unclear: true} }, stays, "It is not certain that nginx does this now"},
		},
		"Database":        {inSettings(func(s *api.ServerSettings) { s.Database = nil }, "could not be checked: the memory of MariaDB"), inSettings(func(s *api.ServerSettings) { s.Database.PoolMB = 128 }, "MariaDB has too little memory")},
		"DatabaseUnknown": {inSettings(func(s *api.ServerSettings) { s.Database, s.DatabaseUnknown = nil, "It hangs." }, "the memory of MariaDB. It hangs.")},
		"Redis":           {inSettings(func(s *api.ServerSettings) { s.Redis = true }, "Redis may be unable to write its data")},
		"Overcommit":      {inSettings(func(s *api.ServerSettings) { s.Redis, s.Overcommit = true, -1 }, "could not be checked: whether Redis gets the memory")},
		"People":          {inSettings(func(s *api.ServerSettings) { s.People = []api.Person{{Name: "ola", UID: 20001}} }, "The account ola (20001) is no site")},
		"PeopleDoubt": {inSettings(func(s *api.ServerSettings) {
			s.People, s.PeopleDoubt = []api.Person{{Name: "ola", UID: 20001}}, "a guard is away"
		}, "closed there: a guard is away.")},
		"Shared":         {inSettings(func(s *api.ServerSettings) { s.Shared = []api.SharedNumber{{Site: domain("a.example")}} }, "An account has the same number as a site")},
		"NumbersOfSites": {inSettings(func(s *api.ServerSettings) { s.NumbersOfSites = true }, "A new account can get a number")},
		"PeopleUnknown":  {inSettings(func(s *api.ServerSettings) { s.PeopleUnknown = true }, "could not be checked: whether an account of a person")},
	},
	reflect.TypeFor[api.SiteCheck](): {
		"Sites": noDoubt("see CheckedSite, and one that the server does not have reaches nothing"),
	},
	reflect.TypeFor[api.CheckedSite](): {
		"Domain":          noDoubt("it only says which one it is"),
		"State":           noDoubt("the dashboard and the page of the site say it, and Network is nil while it is not certain"),
		"Text":            noDoubt("the same"),
		"Programs":        noDoubt("the tab Programs is about them"),
		"ProgramsUnknown": noDoubt("the same"),
		"Network": {
			{func(p *serverPanel) { p.networks["a.example"] = nil }, calmAdvice, "could not be checked: what a.example can reach in the network"},
			{func(p *serverPanel) { p.networks["a.example"] = &api.NetworkSpec{} }, calmAdvice, "1 site reaches everything on this server"},
		},
	},
	reflect.TypeFor[api.NotifyStatus](): {
		"On":       {inMails(func(n *api.NotifyStatus) { n.On = false }, calmAdvice, "You get no mail when something goes wrong")},
		"Broken":   {inMails(func(n *api.NotifyStatus) { n.Broken = true }, stays, "No mails about problems go out Their settings cannot be read.")},
		"Server":   noDoubt("it is shown as it is"),
		"User":     noDoubt("nothing shows it"),
		"From":     noDoubt("it is shown as it is"),
		"To":       noDoubt("it is shown as it is"),
		"Stopped":  {inMails(func(n *api.NotifyStatus) { n.Stopped = true }, stays, "Nobody looks for problems to send a mail about")},
		"LastMail": noDoubt("without it, the row says that there was none"),
		"Failing":  {inMails(func(n *api.NotifyStatus) { n.Failing = "no" }, stays, "The last attempt did not succeed.")},
		"Since":    noDoubt("it only says when, with Long"),
		"Long":     {inMails(func(n *api.NotifyStatus) { n.Failing, n.Long = "no", true }, stays, "No mails about problems go out")},
		"Limited":  {inMails(func(n *api.NotifyStatus) { n.Limited = true }, stays, "for now only urgent ones")},
	},
	reflect.TypeFor[api.ServerStatus](): {
		"SSH":             noDoubt("every page has a bar about it"),
		"MemoryMB":        {inStatus(func(s *api.ServerStatus) { s.MemoryMB = 0 }, stays, "Memory Not known")},
		"FreeMB":          noDoubt("it is not known if MemoryMB is not"),
		"Load":            {inStatus(func(s *api.ServerStatus) { s.Load[0] = -1 }, stays, "Load Not known")},
		"CPUs":            noDoubt("the agent always has it"),
		"Disks":           {inStatus(func(s *api.ServerStatus) { s.Disks = nil }, stays, "could not be checked: the disks"), inStatus(func(s *api.ServerStatus) { s.Disks[0].Percent = 96 }, stays, "The disk with / is 96% full.")},
		"UnknownDisks":    {inStatus(func(s *api.ServerStatus) { s.UnknownDisks = []string{"/x"} }, stays, "Disk with /x Not known")},
		"Boot":            {inStatus(func(s *api.ServerStatus) { s.Boot = "" }, stays, "The server cannot be restarted here at present.")},
		"Started":         {inStatus(func(s *api.ServerStatus) { s.Started = time.Time{} }, stays, "Running for Not known")},
		"Reboot":          {inStatus(func(s *api.ServerStatus) { s.Reboot = &api.RebootNeeded{} }, stays, "The server has to be restarted")},
		"Unguarded":       {inStatus(func(s *api.ServerStatus) { s.Unguarded = []api.Unguarded{{About: api.UnguardedStart, What: "x"}} }, stays, "Sites may not have been kept from all that they should")},
		"ClosedDatabases": noDoubt("the dashboard and the site say it"),
		"ClosedUnknown":   noDoubt("the dashboard says it"),
		"NetworkProblem": {
			inStatus(func(s *api.ServerStatus) { s.NetworkProblem = "no nft" }, calmAdvice, "The rules for what sites reach in the network are missing"),
			inStatus(func(s *api.ServerStatus) { s.NetworkProblem, s.NetworkClosed = "no nft", true }, stays, "The rules for what sites reach in the network are missing"),
		},
		"NetworkUnknown": {inStatus(func(s *api.ServerStatus) { s.NetworkUnknown = true }, calmAdvice, "could not be checked: the rules for what sites reach in the network")},
		"NetworkClosed":  noDoubt("it only counts with NetworkProblem"),
		"NetworkInPlace": {inStatus(func(s *api.ServerStatus) { s.NetworkProblem, s.NetworkInPlace = "x", true }, stays, "It is not known whether sites with a closed network wait for their rules")},
		"NetworkIdle":    {inStatus(func(s *api.ServerStatus) { s.NetworkProblem, s.NetworkInPlace, s.NetworkIdle = "x", true, "a.example" }, stays, "Sites with a closed network do not start")},
		"NetworkLoose":   {inStatus(func(s *api.ServerStatus) { s.NetworkLoose = "a.example" }, stays, "Sites with a closed network could start without their rules")},
		"NetworkWaited":  {inStatus(func(s *api.ServerStatus) { s.NetworkWaited = "a.example" }, stays, "Sites with a closed network did not start with the server")},
		"Panel":          noDoubt("nothing on this page shows it"),
		"Email":          {inStatus(func(s *api.ServerStatus) { s.Email = "" }, stays, "Mail for Let's Encrypt None yet")},
		"EmailUnknown":   {inStatus(func(s *api.ServerStatus) { s.EmailUnknown = true }, stays, "Mail for Let's Encrypt Not known")},
		"EmailPending":   {inStatus(func(s *api.ServerStatus) { s.EmailPending = true }, stays, "Let's Encrypt may still have the earlier e-mail address")},
	},
}

// doubtsElsewhere are about whole answers that are missing.
var doubtsElsewhere = map[string]doubt{
	"settings": {func(p *serverPanel) { p.silent[api.OpServerSettings] = true }, calmAdvice, "could not be checked: the settings of the server"},
	"mails":    {func(p *serverPanel) { p.silent[api.OpNotifyStatus] = true }, calmAdvice, "could not be checked: the notifications by mail"},
	"sites":    {func(p *serverPanel) { p.silent[api.OpSiteCheck] = true }, calmAdvice, "could not be checked: the sites"},
	"services": {func(p *serverPanel) { p.silent[api.OpServiceList] = true }, calmPHP, "could not be checked: the services"},
	"updates":  {func(p *serverPanel) { p.silent[api.OpUpdatesList] = true }, calmLists, "could not be checked: the updates"},
	"state": {func(p *serverPanel) { p.silent[api.OpServerStatus] = true }, calmAdvice,
		"could not be checked: the disks, the load, the memory, and whether the server has to be restarted and the e-mail address for Let's Encrypt."},
}

func calmServer(t *testing.T) *serverPanel {
	t.Helper()
	p := newServerPanel(t)
	site := p.activeSite("a.example")
	p.networks = map[string]*api.NetworkSpec{"a.example": {Closed: true}}
	p.services.Services = append(p.services.Services, api.ServiceState{ServiceRef: api.ServiceRef{Name: api.ServicePHP, Site: &site.Spec.Domain}, State: api.ServiceRuns})
	return p
}

func TestNothingIsWellBecauseSomethingIsMissing(t *testing.T) {
	words := []string{calmUpdates, calmAutomatic, calmPHP, calmAdvice}
	wantText(t, "all is well", calmServer(t).get("/server"), words...)
	check := func(name string, one doubt) {
		t.Helper()
		if one.takes == "" || one.says == "" {
			t.Errorf("%s: a doubt that changes nothing, or that the page does not say", name)
		}
		p := calmServer(t)
		one.bad(p)
		page := p.get("/server")
		wantText(t, name, page, one.says)
		for _, word := range words {
			if there := strings.Contains(page.text(), word); there == strings.Contains(one.takes, word) {
				t.Errorf("%s: %q is there: %t: %s", name, word, there, page.text())
			}
		}
		if one.takes == calmAdvice && p.settings.SwapMB > 0 { // no recommendation hides what is not known about others
			p.settings.SwapMB, p.settings.FreeMB = 0, 20000
			wantText(t, name+", with a recommendation", p.get("/server"), one.says)
		}
	}
	for of, fields := range doubts {
		for field := range of.Fields() {
			cases, ok := fields[field.Name]
			if !ok {
				t.Errorf("%s has the new field %s: what does the page say if it is bad?", of, field.Name)
			}
			for _, one := range cases {
				check(of.Name()+"."+field.Name, one)
			}
		}
		for name := range fields {
			if _, ok := of.FieldByName(name); !ok {
				t.Errorf("%s has no field %s any more", of, name)
			}
		}
	}
	for name, one := range doubtsElsewhere {
		check(name, one)
	}
}

// Without the rules nobody can close a site. Whoever has hidden that must not read for ever that something is not known.
func TestHiddenAdviceAboutTheRulesLeavesNoDoubt(t *testing.T) {
	p := calmServer(t)
	p.networks["a.example"], p.status.NetworkProblem = &api.NetworkSpec{}, "no nft"
	if err := p.Store.HideAdvice(t.Context(), networkAdvice, "all-open"); err != nil {
		t.Fatal(err)
	}
	wantText(t, "hidden", p.get("/server"), calmAdvice+" 1 hidden recommendation")
}
