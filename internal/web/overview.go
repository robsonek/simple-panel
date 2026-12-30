package web

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"path"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The overview of a site: how the site is on the server, and a row for each of its tabs. What a row says comes from what the
// tab itself shows, so the overview has the same words and is never calmer than a tab. TestTheOverviewIsNeverCalmerThanATab
// compares them.

// howBad says how much a row or a line of it needs somebody. The numbers grow with it.
type howBad int

const (
	isCalm    howBad = iota // it is as it should be, for certain
	isComing                // it is about to be so by itself
	isLate                  // the server has not told it in time, which is no reason to worry, and none to call it well
	isUnknown               // nobody can say
	isOdd                   // somebody should look at it
	isBad                   // something does not work
)

// howBadIs tells it from the color that a tab gives to a state. The gray ones are different things: quiet is what they are here.
func howBadIs(class string, quiet howBad) howBad {
	switch class {
	case "status-green":
		return isCalm
	case "status-blue":
		return isComing
	case "status-orange":
		return isOdd
	case "status-red":
		return isBad
	}
	return quiet
}

// overviewLine is something about a tab.
type overviewLine struct {
	statusLabel              // without one, a sign stands there if it needs somebody
	Bad         howBad       // the worst line of a row comes first
	Of          []texts.Text // what of several things it is about, such as the names of programs
	Commands    bool         // these are commands
	Says        []texts.Text // sentences
	List        []string     // what the agent says, each a line
	Above       bool         // it only says that the state of the site above has the reason, so there is nothing to look at
}

// Warns and Broken are for a line without a label.
func (l overviewLine) Warns() bool { return l.Bad > isLate }

func (l overviewLine) Broken() bool { return l.Bad == isBad }

// overviewRow is a tab. Name is what the tab is called.
type overviewRow struct {
	Name  texts.Text
	Path  string
	Lines []overviewLine

	labelled bool // the first line has the word of the tab, and the others are about it
}

func (row *overviewRow) add(is bool, how howBad, says ...texts.Text) {
	if is {
		row.Lines = append(row.Lines, overviewLine{Bad: how, Says: says})
	}
}

func (row *overviewRow) label(how howBad, label statusLabel, says ...texts.Text) {
	row.Lines = append(row.Lines, overviewLine{statusLabel: label, Bad: how, Says: says})
}

// states adds what a tab says about one thing. A sentence that belongs to a calm word stays on the tab.
func (row *overviewRow) states(states []tabState, quiet howBad) {
	for _, state := range states {
		switch how := howBadIs(state.Class, quiet); {
		case state.Label == nil:
			row.add(true, isCalm, state.Text)
		case how == isCalm:
			row.label(isCalm, state.statusLabel)
		default:
			row.label(how, state.statusLabel, state.Text)
		}
	}
}

// among adds how one of several things is. All that are the same way have one line.
func (row *overviewRow) among(how howBad, label statusLabel, name texts.Text) {
	same := func(other texts.Text) bool { return saysTheSame(other, name) }
	for i, line := range row.Lines {
		if line.Bad == how && len(line.Of) > 0 && line.Label != nil && line.Class == label.Class && texts.InEnglish(line.Label) == texts.InEnglish(label.Label) {
			if !slices.ContainsFunc(line.Of, same) { // it is the word of its state already
				row.Lines[i].Of = append(line.Of, name)
			}
			return
		}
	}
	row.Lines = append(row.Lines, overviewLine{statusLabel: label, Bad: how, Of: []texts.Text{name}})
}

// saysTheSame compares two texts by their words. Those are always English ones, so that no language makes two of one or one of two.
func saysTheSame(a, b texts.Text) bool { return texts.InEnglish(a) == texts.InEnglish(b) }

// isSaid reports whether one of the lines says this.
func isSaid(lines []texts.Text, one texts.Text) bool {
	return slices.ContainsFunc(lines, func(line texts.Text) bool { return saysTheSame(line, one) })
}

// lastJob says that the job which was to apply a list of the site has not succeeded, as the tab does.
func (row *overviewRow) lastJob(failed *store.Job) {
	if failed == nil {
		return
	}
	row.add(true, isBad, whatBecameOf(*failed)) // the tab has it in red
}

func whatBecameOf(job store.Job) texts.Text {
	if job.Status == store.JobInterrupted {
		return texts.Of("site_blocks.job_cut_off", "title", jobTitle(job.NewJob))
	}
	return texts.Of("site_blocks.job_failed", "title", jobTitle(job.NewJob))
}

// worst is how bad the worst line is.
func (row overviewRow) worst() (worst howBad) {
	for _, line := range row.Lines {
		worst = max(worst, line.Bad)
	}
	return worst
}

// besides is how bad the worst line is that does not only repeat what the overview says above.
func (row overviewRow) besides() (worst howBad) {
	for _, line := range row.Lines {
		if !line.Above {
			worst = max(worst, line.Bad)
		}
	}
	return worst
}

// knownWithoutTheAgent keeps what the panel itself knows to need somebody, such as a job that has failed.
func (row overviewRow) knownWithoutTheAgent() overviewRow {
	row.Lines = slices.DeleteFunc(row.Lines, func(line overviewLine) bool { return line.Bad == isCalm || line.Bad == isLate || line.Bad == isUnknown })
	return row
}

// finish puts the worst line first.
func (row overviewRow) finish() overviewRow {
	if !row.labelled {
		slices.SortStableFunc(row.Lines, func(a, b overviewLine) int { return cmp.Compare(b.Bad, a.Bad) })
	}
	for i := range row.Lines {
		row.Lines[i].Of = atMost(row.Lines[i].Of)
	}
	return row
}

// siteOverview is what the server has of a site, for the block "server-state".
type siteOverview struct {
	serverState
	Rows   []overviewRow
	Beside []texts.Text // which of the rows are not calm, in sentences
}

// siteOnServer asks the agent how a site is. The overview loads it separately, because the agent may take its time.
func (s *server) siteOnServer(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	view, err := s.overviewOf(w, r, site)
	if err != nil {
		return err
	}
	return s.renderBlock(w, r, "sites_show", "server-state", view)
}

func (s *server) overviewOf(w http.ResponseWriter, r *http.Request, site store.Site) (view siteOverview, err error) {
	ctx, answers := askingOnce(r.Context())
	r = r.WithContext(ctx)
	var state api.SiteState
	var stateErr, rowsErr error
	var both sync.WaitGroup
	both.Go(func() {
		state, stateErr = callAgent[api.SiteState](ctx, s, api.OpSiteStatus, api.SiteRef{Domain: site.Spec.Domain})
	})
	both.Go(func() { view.Rows, rowsErr = s.overviewRows(r, site) })
	both.Wait()
	view.serverState = s.describeState(ctx, site, state, stateErr)
	troubles, troublesErr := s.siteTroubles(ctx, site)
	w.Header().Set("Server-Timing", answers.timing())
	if rowsErr != nil {
		return view, rowsErr
	}
	settled := siteSettled(site)
	if !settled {
		view.Repair = nil // the header says what to do
	}
	view.ByHand, view.Warnings = view.Repair != nil && len(state.ByHand) > 0, state.Warnings
	if stateErr == nil && state.Empty && state.Exists && state.Attention == "" && settled {
		view.Next = nextStepsOf(site)
	}
	if stateErr == nil && (!state.Exists || state.Busy) { // nothing of the rest is there, or it is another one in a moment
		view.Rows = nil
		return view, nil
	}
	of := howBadIs(view.Class, isUnknown)
	if isLateAnswer(stateErr) || stateErr == nil && view.Class == "status-secondary" { // the latter is a site that is as before a job
		of = isLate
	}
	if !answers.answered {
		for i := range view.Rows {
			view.Rows[i] = view.Rows[i].knownWithoutTheAgent()
		}
		view.Rows = slices.DeleteFunc(view.Rows, func(row overviewRow) bool { return len(row.Lines) == 0 })
		if view.Beside = []texts.Text{texts.Of("sites_show.nothing_known")}; len(view.Rows) > 0 {
			view.Beside = []texts.Text{texts.Of("sites_show.nothing_else_known")}
		}
	}
	switch {
	case troublesErr == nil && troubles[site.ID] != nil:
		of = view.also(of, *troubles[site.ID])
	case troublesErr != nil && stateErr == nil: // otherwise the page says already that the site was not looked at
		of = view.unchecked(of, troublesErr)
	}
	view.judge(site, of)
	return view, nil
}

// also adds what the server says about this site when it is asked about all of them, as the header, the list of sites and the
// dashboard do. That can be of another moment, or the state can be missing. It returns how bad the two are together.
func (view *siteOverview) also(of howBad, trouble siteTrouble) howBad {
	how := howBadIs(trouble.Class, isUnknown)
	if how <= of {
		return of
	}
	calm := !slices.ContainsFunc(view.Rows, func(row overviewRow) bool { return row.Path != diskPath && row.worst() != isCalm })
	if of == isCalm && calm && len(view.Warnings) == 0 {
		view.Text = []texts.Text{texts.Of("sites_show.two_answers")}
	} else {
		view.Text = append(view.Text, texts.Of("sites_show.other_answer", "word", view.wordOf(trouble)))
	}
	view.statusLabel = trouble.statusLabel
	return how
}

// unchecked says that the question about all sites had no answer, which would tell whether the site is there as a whole.
func (view *siteOverview) unchecked(of howBad, err error) howBad {
	how, says := isUnknown, texts.Of("sites_show.not_checked")
	if isLateAnswer(err) {
		how, says = isLate, texts.Of("sites_show.checked_late")
	}
	view.Beside = append(view.Beside, says)
	if how <= of {
		return of
	}
	view.statusLabel = wordFor(how)
	return how
}

func (*siteOverview) wordOf(trouble siteTrouble) texts.Text {
	word, _ := trouble.Label.(texts.Text)
	return word
}

// wordFor is the word on top for what is worse than the state of the site itself.
func wordFor(how howBad) statusLabel {
	return map[howBad]statusLabel{
		isBad:     {texts.Of("sites_show.wrong"), "status-red"},
		isOdd:     {texts.Of("sites_show.needs_look"), "status-orange"},
		isUnknown: {texts.Of("sites_show.not_certain"), "status-orange"},
		isLate:    {texts.Of("sites_show.not_all_told"), "status-secondary"},
		isComing:  {texts.Of("sites_show.under_way"), "status-blue"},
	}[how]
}

// judge gives the overview the word and the color of the worst of the site and its rows. of is how bad the site is, whose own
// word stays unless a row is worse. What a row only repeats from the state of the site does not count: that has its word already.
// "In order" is only there if everything is calm.
func (view *siteOverview) judge(site store.Site, of howBad) {
	how := overviewRow.besides
	if of == isCalm { // then nothing above has the reason, whatever a row says
		how = overviewRow.worst
	}
	which := func(bad howBad) (names []texts.Text) {
		for _, row := range view.Rows {
			if how(row) == bad {
				names = append(names, row.Name)
			}
		}
		return names
	}
	broken, odd, notKnown, late, coming := which(isBad), which(isOdd), which(isUnknown), which(isLate), which(isComing)
	if len(broken) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.broken_tabs", "tabs", broken))
	}
	if len(odd) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.look_at", "tabs", odd))
	}
	if len(notKnown) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.not_known_tabs", "tabs", notKnown))
	}
	if len(late) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.late_tabs", "tabs", late))
	}
	if len(coming) > 0 {
		view.Beside = append(view.Beside, texts.Of("sites_show.not_yet", "tabs", coming))
	}
	worst := isCalm
	for _, row := range view.Rows {
		if row.Path != diskPath { // how much it takes says nothing about how it is
			worst = max(worst, how(row))
		}
	}
	if len(view.Warnings) > 0 && of < isOdd {
		if of = isOdd; worst == isCalm {
			view.statusLabel = statusLabel{texts.Of("sites_show.with_warning"), "status-orange"}
			return
		}
		view.statusLabel = wordFor(isOdd)
	}
	if worst <= of {
		if of == isCalm && !site.Spec.Enabled {
			view.statusLabel = statusLabel{texts.Of("sites_show.off"), "status-secondary"}
		}
		return
	}
	view.statusLabel = wordFor(worst)
}

// askRow fills in a row.
type askRow func(r *http.Request, site store.Site, row *overviewRow) error

// safely makes an error of a panic. A row is made in a goroutine of its own, where one would end the panel and not only this
// request.
func (ask askRow) safely(name string, r *http.Request, site store.Site, row *overviewRow) (err error) {
	defer func() {
		if problem := recover(); problem != nil {
			err = fmt.Errorf("the row %s: %v\n%s", name, problem, debug.Stack())
		}
	}()
	return ask(r, site, row)
}

// overviewRows has a row for each tab about which the server knows something, in the order of the tabs.
func (s *server) overviewRows(r *http.Request, site store.Site) ([]overviewRow, error) {
	asks := map[string]askRow{
		"sites_tls": s.certificateRow, "sites_php": s.phpRow, "sites_access": s.accessRow, "sites_databases": s.databasesRow,
		"sites_redis": s.redisRow, "sites_cron": s.cronRow, "sites_programs": s.programsRow, "sites_ssh": s.sshRow,
		"sites_network": s.networkRow, "sites_backups": s.backupsRow,
	}
	rows, errs := make([]overviewRow, len(siteTabs)+1), make([]error, len(siteTabs)+1)
	var all sync.WaitGroup
	start := func(i int, name string, ask askRow) {
		all.Go(func() {
			missing := new(unheard)
			errs[i] = ask.safely(name, r.WithContext(context.WithValue(r.Context(), unheardKey{}, missing)), site, &rows[i])
			for at := range rows[i].Lines {
				if line := &rows[i].Lines[at]; line.Bad == isUnknown && missing.onlyLate() {
					if line.Bad = isLate; line.Class == "status-orange" {
						line.Class = "status-secondary"
					}
				}
			}
		})
	}
	for i, tab := range siteTabs {
		if ask := asks[tab.Page]; ask != nil && (!tab.OnlyPHP || site.Spec.PHP != nil) {
			rows[i] = overviewRow{Name: tab.Label, Path: sitePathOf(site) + tab.Path}
			start(i, tab.Page, ask)
		}
	}
	rows[len(siteTabs)] = overviewRow{Name: texts.Of("sites_show.disk"), Path: diskPath}
	start(len(siteTabs), "disk", func(r *http.Request, site store.Site, row *overviewRow) error {
		s.diskRow(r.Context(), site, row)
		return nil
	})
	all.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	rows = slices.DeleteFunc(rows, func(row overviewRow) bool { return row.Name == nil })
	for i := range rows {
		rows[i] = rows[i].finish()
	}
	return rows, nil
}

func (s *server) certificateRow(r *http.Request, site store.Site, row *overviewRow) error {
	tab := tlsTab{}
	s.askTLS(r.Context(), site, &tab)
	quiet := isCalm // self-signed, because somebody has chosen that
	if tab.State.Certificate == nil {
		quiet = isUnknown
	}
	row.states(tab.Now, quiet)
	for i := range row.Lines { // the tab has the reason in red, below the state
		if line := &row.Lines[i]; tab.CanOrder() && tab.State.Error != "" && line.Label != nil && texts.InEnglish(line.Label) == texts.InEnglish(texts.Of("sites_tls.failed")) {
			line.Class, line.Bad, line.Says = "status-red", isBad, []texts.Text{texts.Of("sites_tls.order_failed", "reason", tab.State.Error)}
		}
	}
	row.add(tab.Unstored, isOdd, texts.Of("sites_tls.unstored"))
	row.add(tab.CanOrder() && tab.Orders && tab.Stalled, isOdd, texts.Of("sites_tls.stalled"))
	return nil
}

func (s *server) phpRow(r *http.Request, site store.Site, row *overviewRow) error {
	facts := s.phpFactsOf(r.Context(), site, false)
	facts.Above = true
	quiet := isCalm // it is turned off
	if len(facts.Errors) > 0 {
		quiet = isUnknown
	}
	row.states(phpStates(facts), quiet)
	for i, line := range row.Lines {
		row.Lines[i].Above = len(line.Says) == 1 && (saysTheSame(line.Says[0], texts.Of("sites_php.now_changed_above")) || saysTheSame(line.Says[0], texts.Of("sites_php.now_failed")))
	}
	if support := phpSupport(site.Spec.PHP.Version, s.now()); support.Label != nil {
		row.states([]tabState{support}, isCalm)
	}
	return nil
}

func (s *server) accessRow(r *http.Request, site store.Site, row *overviewRow) error {
	now := s.accessOf(r, site, true)
	how, says := isCalm, []texts.Text(nil)
	certain := len(now.Doubts) == 0 && len(now.Files.Files) == 0
	switch {
	case now.Unknown:
		how, says = isUnknown, []texts.Text{now.Text}
	case certain && now.Class == "status-orange" && len(now.Warnings) == 0:
		how = isUnknown // the reason is among those of Unsure
	case now.Class == "status-orange":
		how, says = isOdd, []texts.Text{now.Text}
	case now.Off:
		says = []texts.Text{now.Text}
	}
	row.labelled = true
	row.label(how, now.statusLabel, says...)
	row.add(len(now.Files.Files) > 0, isOdd, texts.Of("site_blocks.by_hand"))
	for _, one := range now.Doubts {
		row.add(true, isOdd, one)
	}
	for i := range row.Lines { // so far, all of it comes from the state of the site
		row.Lines[i].Above = !certain
	}
	for _, one := range now.Warnings {
		row.add(true, isOdd, one)
	}
	for _, one := range now.Unsure {
		row.add(true, isUnknown, one)
	}
	row.add(len(now.Other) > 0, isOdd, texts.Of("sites_access.differs", "settings", now.Other))
	return nil
}

func (s *server) databasesRow(r *http.Request, site store.Site, row *overviewRow) error {
	tab := databasesTab{}
	if _, err := s.askDatabases(r.Context(), site, &tab); err != nil {
		return err
	}
	row.add(tab.Unlisted != nil, isUnknown, tab.Unlisted)
	row.add(tab.Silent, isOdd, texts.Of("sites_databases.silent"))
	var trouble texts.Text // with direct access
	for _, db := range tab.Rows {
		for _, state := range db.States() {
			row.among(howBadIs(state.Class, isUnknown), state, texts.Verbatim(db.Name.String()))
		}
		if why := directTrouble(db.Database); why != nil { // the same for all of them
			trouble = why
		}
	}
	row.add(trouble != nil, isOdd, trouble)
	if tab.Unlisted == nil {
		row.add(len(tab.Rows) > 0, isCalm, texts.Of("sites_show.databases", "n", len(tab.Rows)))
		row.add(len(tab.Rows) == 0, isCalm, texts.Of("sites_show.no_databases"))
	}
	return nil
}

func (s *server) redisRow(r *http.Request, site store.Site, row *overviewRow) error {
	list, err := s.Store.Redis(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab := newRedisTab(list)
	state, silent := s.redisStatusOf(r.Context(), site.Spec.Domain)
	leaving, _, _ := tab.learn(site, list, state, silent)
	if silent != nil {
		row.add(true, isUnknown, texts.Of("sites_redis.unknown", "reason", aboutAgent(silent)))
	}
	row.lastJob(tab.Failed)
	row.add(tab.Failed == nil && tab.Reapply, isBad, texts.Of("sites_redis.not_as_listed"))
	row.add(tab.Pending != nil, isComing, tab.Waits)
	for _, one := range slices.Concat(tab.Instances, leaving, tab.Unlisted) {
		how := howBadIs(one.State.Class, isComing)
		if silent != nil {
			how = isUnknown
		}
		row.among(how, one.State, texts.Verbatim(one.Name.String()))
	}
	for _, one := range tab.Unlisted {
		label := texts.Of("sites_redis.only_on_server")
		if one.Going {
			label = texts.Of("sites_redis.not_removed")
		}
		row.among(isOdd, statusLabel{label, "status-orange"}, texts.Verbatim(one.Name.String()))
	}
	row.add(len(row.Lines) == 0, isCalm, texts.Of("sites_show.no_redis"))
	return nil
}

func (s *server) cronRow(r *http.Request, site store.Site, row *overviewRow) error {
	list, err := s.Store.CronJobs(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab := newCronTab(site, list, cronForm{})
	tab.ask(r.Context(), s, site)
	switch {
	case tab.Off == nil:
	case tab.Rests && !site.Spec.Enabled:
		row.add(true, isCalm, tab.Off)
	default:
		row.add(true, isBad, tab.Off)
	}
	if tab.Problem != "" {
		row.add(true, isBad, texts.OnlyEnglish(sentenceEnd(oneLine(tab.Problem))))
	}
	row.add(tab.Unknown != nil, isUnknown, tab.Unknown)
	row.lastJob(tab.Failed)
	row.add(tab.Failed == nil && tab.Lacking, isBad, texts.Of("sites_cron.lacking"))
	if len(tab.Drift) > 0 {
		row.Lines = append(row.Lines, overviewLine{Bad: isBad, Says: []texts.Text{texts.Of("sites_cron.drift")}, List: tab.Drift})
	}
	if len(tab.Shared) > 0 {
		row.Lines = append(row.Lines, overviewLine{Bad: isOdd, Says: []texts.Text{texts.Of("sites_cron.drift_shared")}, List: tab.Shared})
	}
	row.add(tab.Pending != nil, isComing, texts.Of("sites_cron.waits"))
	for _, job := range slices.Concat(tab.Jobs, tab.Unlisted) {
		row.cronJob(job)
	}
	for _, job := range tab.Unlisted {
		row.among(isOdd, statusLabel{texts.Of("sites_cron.only_on_server"), "status-orange"}, texts.Verbatim(job.Shown))
	}
	for i := range row.Lines {
		row.Lines[i].Commands = true
	}
	n := len(tab.Jobs) + len(tab.Unlisted)
	row.add(n > 0, isCalm, texts.Of("sites_show.cron_jobs", "n", n))
	row.add(tab.None, isCalm, texts.Of("sites_show.no_cron_jobs"))
	row.add(len(row.Lines) == 0, isUnknown, texts.Of("sites_cron.none_listed"))
	return nil
}

// cronJob adds what is not as usual about a job. That one runs, or has not run yet, is.
func (row *overviewRow) cronJob(job cronRow) {
	if job.Run == nil {
		return
	}
	switch how := howBadIs(job.Run.Outcome.Class, isCalm); {
	case how > isComing:
		row.among(how, job.Run.Outcome, texts.Verbatim(job.Shown))
	case job.Run.Outcome.Class == "status-secondary" && len(job.Run.Notes) > 0: // it is not known whether it should have run since
		line := overviewLine{statusLabel: job.Run.Outcome, Bad: isUnknown, Of: []texts.Text{texts.Verbatim(job.Shown)}}
		for _, note := range job.Run.Notes {
			line.Says = append(line.Says, note.Text)
		}
		row.Lines = append(row.Lines, line)
	}
	for _, note := range job.Run.Now {
		if note.Warn {
			row.Lines = append(row.Lines, overviewLine{Bad: isOdd, Of: []texts.Text{texts.Verbatim(job.Shown)}, Says: []texts.Text{note.Text}})
		}
	}
}

func (s *server) programsRow(r *http.Request, site store.Site, row *overviewRow) error {
	all := sitePrograms{site: site}
	if err := s.readPrograms(r.Context(), &all); err != nil {
		return err
	}
	cron, err := s.Store.CronJobs(r.Context(), site.ID)
	if err != nil {
		return err
	}
	if all.silent != nil {
		row.add(true, isUnknown, texts.Of("sites_programs.unknown", "reason", aboutAgent(all.silent)))
	}
	row.add(!site.Spec.Enabled, isCalm, texts.Of("sites_programs.disabled")) // somebody has wanted that, see AGENTS.md
	pending, failed := splitApply(all.list.Applied)
	row.lastJob(failed)
	row.add(failed == nil && all.lacking(), isBad, texts.Of("sites_programs.not_as_listed"))
	row.add(pending != nil, isComing, texts.Of("sites_programs.waits"))
	listed, unlisted := s.programRows(all)
	for _, one := range slices.Concat(listed, unlisted) {
		how := howBadIs(one.Facts.State.Class, isCalm)
		if all.silent != nil {
			how = isUnknown
		}
		row.among(how, one.Facts.State, texts.Verbatim(one.Name.String()))
	}
	for _, one := range unlisted {
		label := texts.Of("sites_programs.only_on_server")
		if one.Going {
			label = texts.Of("sites_programs.word_not_deleted")
		}
		row.among(isOdd, statusLabel{label, "status-orange"}, texts.Verbatim(one.Name.String()))
	}
	if queue := sameQueue(all, programForm{}, cron.Jobs); len(queue) > 0 {
		row.add(true, isOdd, texts.Of("sites_programs.same_queue", "n", len(queue), "cron", sitePathOf(site)+"/cron"))
	}
	row.add(all.silent == nil && all.count()+len(all.list.Going) == 0, isCalm, texts.Of("sites_show.no_programs"))
	return nil
}

func (s *server) sshRow(r *http.Request, site store.Site, row *overviewRow) error {
	list, err := s.Store.SSHKeys(r.Context(), site.ID)
	if err != nil {
		return err
	}
	tab := sshTab{}
	tab.Pending, tab.Failed = splitApply(list.Applied)
	answer := s.askSSH(r.Context(), site, list)
	tab.fill(site, list, answer)
	if tab.Unknown != nil {
		row.add(true, isUnknown, texts.Of("sites_ssh.unknown", "reason", tab.Unknown))
	}
	row.lastJob(tab.Failed)
	if tab.Problem != "" {
		row.add(true, isBad, texts.OnlyEnglish(tab.Problem))
	}
	row.add(tab.Missing, isBad, texts.Of("sites_ssh.missing"))
	row.add(tab.Disabled, isOdd, texts.Of("sites_ssh.disabled"))
	row.add(tab.Pending != nil, isComing, texts.Of("sites_ssh.applying"))
	for _, key := range tab.Keys {
		if key.Missing {
			row.among(isOdd, statusLabel{texts.Of("sites_ssh.not_on_server"), "status-orange"}, texts.Verbatim(key.Name))
		}
	}
	for _, key := range tab.Unlisted {
		row.among(isOdd, statusLabel{texts.Of("sites_ssh.only_server"), "status-orange"}, key.Name)
	}
	n := len(tab.Keys) + len(tab.Unlisted)
	row.add(n > 0, isCalm, texts.Of("sites_show.ssh_keys", "n", n))
	if row.add(n == 0, isCalm, tab.Who); n == 0 && !answer.nobody(list) {
		row.Lines[len(row.Lines)-1].Bad = isUnknown // only the server can say that nobody gets in
	}
	return nil
}

func (s *server) networkRow(r *http.Request, site store.Site, row *overviewRow) error {
	now, answer := s.networkOf(r.Context(), site)
	how, says := howBadIs(now.Class, isUnknown), []texts.Text(nil)
	if how != isCalm {
		says = append(says, now.Text)
	} else if n := len(now.Network.Texts()); n > 0 {
		says = append(says, texts.Of("sites_show.exceptions", "n", n))
	}
	row.labelled = true
	row.label(how, now.statusLabel, says...)
	for _, reason := range []string{now.Reason, now.Warning} {
		if reason != "" {
			row.add(true, isOdd, texts.OnlyEnglish(reason))
		}
	}
	if answer != nil && now.Differs {
		row.add(now.Waits, isComing, texts.Of("sites_network.differs_waits"))
		row.add(!now.Waits && site.Spec.Enabled, isOdd, texts.Of("sites_network.differs_stays"))
		row.add(!now.Waits && !site.Spec.Enabled, isOdd, texts.Of("sites_network.differs_off"))
	}
	if refused := newestRefusal(answer); refused != nil {
		row.add(true, isCalm, texts.Of("sites_show.refused", "what", refused.Name, "time", refused.First))
	}
	return nil
}

func (s *server) backupsRow(r *http.Request, site store.Site, row *overviewRow) error {
	tab := backupsTab{}
	list, _ := s.askBackups(r.Context(), site, &tab) // tab.Unknown says it
	switch {
	case tab.Unknown != nil:
		row.add(true, isUnknown, tab.Unknown)
		return nil
	case !list.Ready:
		row.add(true, isBad, texts.Of("backups.bar_no_backups"))
		return nil
	}
	for _, place := range tab.Places {
		line := overviewLine{statusLabel: place.statusLabel, Bad: howBadIs(place.Class, isComing), Of: []texts.Text{place.Title}}
		if line.Says = place.Beside; line.Bad > isComing {
			line.Says = place.Says
		}
		row.Lines = append(row.Lines, line)
	}
	row.add(len(tab.Places) == 0, isUnknown, texts.Of("sites_backups.none_yet"))
	if tab.NoNext.Label != nil {
		var says []texts.Text
		if tab.Next != nil {
			says = append(says, tab.Next)
		}
		row.label(howBadIs(tab.NoNext.Class, isUnknown), tab.NoNext, says...)
	}
	for _, kept := range tab.Kept {
		if kept.Asks {
			row.label(isOdd, statusLabel{texts.Of("backups.nobody_said"), "status-orange"}, texts.Of("backups.nothing_deleted_there"))
		}
	}
	if last := tab.Restored; last != nil && howBadIs(last.Class, isCalm) != isCalm {
		over, err := s.betterSince(r.Context(), *last, list, site)
		if err != nil {
			return err
		}
		says := []texts.Text{texts.Of("sites_show.last_restore", "time", last.Began)}
		if last.Error != "" {
			says = append(says, oneReason(last.Error))
		}
		if !over {
			row.label(howBadIs(last.Class, isOdd), last.statusLabel, says...)
		}
	}
	row.add(runsFor(list, false), isComing, texts.Of("sites_backups.running"))
	return nil
}

// betterSince reports whether the site was saved, or a job of it has succeeded, after a restore that did not succeed. The one
// that a restore makes first of all does not count. A job that fails afterwards does not bring the old failure back.
func (s *server) betterSince(ctx context.Context, last lastRestore, list api.BackupList, site store.Site) (bool, error) {
	at := last.Ended
	if at.IsZero() {
		at = last.Began
	}
	if site.Job.Status == store.JobSucceeded && site.Job.FinishedAt.After(at) ||
		slices.ContainsFunc(list.Snapshots, func(snap api.BackupSnapshot) bool { return snap.Reason == "" && snap.Time.After(at) }) {
		return true, nil
	}
	return s.Store.SiteAppliedAfter(ctx, site.Spec.Domain, at)
}

// diskRow says how much the site takes. The page Disk space has the parts, and why a number is only "at least".
func (s *server) diskRow(ctx context.Context, site store.Site, row *overviewRow) {
	usage, err := s.diskUse(ctx, &site.Spec.Domain)
	i := slices.IndexFunc(usage.Sites, func(use api.SiteUse) bool { return use.Domain == site.Spec.Domain })
	switch {
	case err != nil:
		row.add(true, isCalm, texts.Of("sites_show.size_not_known", "reason", aboutAgent(err)))
	case i < 0:
		row.add(true, isCalm, texts.Of("sites_show.size_not_there"))
	default:
		row.add(true, isCalm, sizeOnOverview((&health{}).spaceOf(usage.Sites[i], everyPart, s.now())))
	}
}

// sizeOnOverview is Size with the day of the count.
func sizeOnOverview(of siteSpace) texts.Text {
	switch {
	case of.Last == nil && of.Failed != "":
		return texts.Of("sites_show.size_failed")
	case of.Last == nil:
		return texts.Of("sites_show.size_uncounted")
	case of.AtLeast:
		return texts.Of("sites_show.size_at_least", "size", texts.Size(of.Amount.Bytes), "time", of.Last.Time)
	}
	return texts.Of("sites_show.size", "size", texts.Size(of.Amount.Bytes), "time", of.Last.Time)
}

// overviewTab is what the overview has without the agent.
type overviewTab struct {
	Dir, Public, Logs string
	Now               *siteOverview // what the page loads afterwards otherwise
	AtOnce            string        // the address of the page with it, for a browser without a script
}

func (s *server) sitePage(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderOverview(w, r, http.StatusOK, site, nil)
}

func (s *server) renderOverview(w http.ResponseWriter, r *http.Request, status int, site store.Site, notice texts.Text) error {
	domain := site.Spec.Domain.String()
	tab := overviewTab{
		Dir: path.Join(api.WebDir, domain), Public: path.Join(api.WebDir, domain, site.Spec.PublicDir.String()), Logs: path.Join(api.SiteLogDir, domain),
		AtOnce: sitePathOf(site) + "?now=1",
	}
	if r.Method == http.MethodGet && r.Form.Has("now") && site.Status() != store.SiteWorking {
		now, err := s.overviewOf(w, r, site)
		if err != nil {
			return err
		}
		tab.Now = &now
	}
	return s.renderSite(w, r, status, "sites_show", site, notice, tab)
}
