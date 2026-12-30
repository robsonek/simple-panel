package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// What root is told before another number of backups is kept: how many of them go.

// RetentionPlan is what a change means.
type RetentionPlan struct {
	Now, Then keeping // Now has no days if the file cannot be read
	Places    []RetentionPlace
}

// RetentionPlace is what goes in a place.
type RetentionPlace struct {
	Name string
	// Asks: there are backups of another server, and nothing expires until root has said how many are to be kept. KeepsAll:
	// this server never deletes anything there.
	Asks, KeepsAll bool
	Count          int // of backups
	Oldest         time.Time
	Gone           int
	GoneOldest     time.Time
	Doubt          bool  // it is not certain that the clock of this server is right
	Err            error // why nothing is known about what is there
}

// PlanRetention finds out what a change would do, and changes nothing. A change that says nothing only
// asks how it is now.
func (a *Agent) PlanRetention(ctx context.Context, change RetentionChange) (plan RetentionPlan, err error) {
	if err := a.backupsReady(); err != nil {
		return plan, err
	}
	release, err := a.usePlaces(ctx)
	if err != nil {
		return plan, err
	}
	defer release()
	if change.empty() {
		plan.Now, err = a.retention()
		plan.Then = plan.Now
	} else {
		plan.Now, plan.Then, err = a.change(change)
	}
	if err != nil {
		return plan, err
	}
	repos, err := a.repositories()
	if err != nil {
		return plan, err
	}
	present, err := a.presentSites()
	if err != nil {
		return plan, err
	}
	state, err := a.loadBackupState()
	if err != nil {
		return plan, damagedState(err)
	}
	for _, r := range repos {
		// This comes from the records, before anybody asks the place. If it does not answer, it is the more important
		// that root is asked.
		place := RetentionPlace{Name: r.place, KeepsAll: r.appendOnly(), Asks: !r.appendOnly() && state.waits(r.place, r.id)}
		a.lookAtPlace(ctx, r, state, present, plan.Then, &place)
		if ctx.Err() != nil {
			return plan, ctx.Err()
		}
		plan.Places = append(plan.Places, place)
	}
	return plan, nil
}

func (a *Agent) lookAtPlace(ctx context.Context, r *repository, state *backupState, present func(string) bool, then keeping, place *RetentionPlace) {
	var found contents
	if _, place.Err = a.probe(ctx, r); place.Err != nil {
		return
	}
	if found, place.Err = a.contentsOf(ctx, r, ""); place.Err != nil {
		return
	}
	if place.Count = len(found.good); place.Count > 0 {
		place.Oldest = found.good[0].Time
	}
	if place.KeepsAll {
		return
	}
	place.Asks = a.needsRetention(state, r, found.good) // the backups tell of other servers, too
	certain, err := a.clockCertain(ctx)
	if place.Doubt = !certain; err != nil {
		place.Err = err
		return
	}
	now := a.now()
	going := setOf(expired(found.good, present, now, then))
	if r.remote == nil { // the command itself deletes there, and keeps these
		for _, id := range newestOfEach(found.good, now) {
			delete(going, id)
		}
	}
	for _, snap := range found.good { // the oldest first
		if going[snap.ID] {
			if place.Gone++; place.Gone == 1 {
				place.GoneOldest = snap.Time
			}
		}
	}
}

// presentSites returns a function that reports whether a site is on this server.
func (a *Agent) presentSites() (func(host string) bool, error) {
	domains, err := a.siteDomains()
	return func(host string) bool {
		return slices.ContainsFunc(domains, func(d ident.Domain) bool { return d.String() == host })
	}, err
}

func capital(text string) string { return strings.ToUpper(text[:1]) + text[1:] }

func (p RetentionPlace) where() string {
	if p.Name == api.BackupLocal {
		return "on this server"
	}
	return "in the remote place"
}

// Describe says how it is now.
func (p RetentionPlan) Describe() []string {
	lines := []string{"Backups are kept for " + p.Now.String() + "."}
	for _, place := range p.Places {
		text := "Backups " + place.where()
		if place.Err != nil {
			text += ": it is not known what there is: " + plain(place.Err)
		} else if text += fmt.Sprintf(": %d", place.Count); place.Count > 0 {
			text += ", the oldest from " + place.Oldest.UTC().Format("2 Jan 2006")
		}
		if place.KeepsAll {
			text += ". This server deletes none there"
		} else if place.Asks {
			text += ". " + capital(noRetention)
		}
		lines = append(lines, text+".")
	}
	return lines
}

// Question is what root has to confirm, or "" if nothing goes. If a place does not answer, nobody knows that.
func (p RetentionPlan) Question() string {
	fewer := p.Then.Days < p.Now.Days || p.Then.Weeks < p.Now.Weeks || p.Then.Months < p.Now.Months || p.Now.Days == 0
	text, asks := "Backups are to be kept for "+p.Then.String()+". Until now it is "+p.Now.String()+".", false
	if p.Now.Days == 0 {
		text = "Backups are to be kept for " + p.Then.String() + ". What was kept until now is not known, because the file with it cannot be read."
	}
	for _, place := range p.Places {
		if place.KeepsAll {
			continue
		}
		asks = asks || place.Asks || fewer && (place.Gone > 0 || place.Err != nil)
		text += "\n" + place.going()
	}
	if !asks {
		return ""
	}
	return text
}

// going says how many backups are deleted in a place.
func (p RetentionPlace) going() (text string) {
	if p.Asks {
		text = capital(p.where()) + " are backups from before this place was connected, or of another server, and until now none was deleted. "
	}
	if p.Err != nil {
		return text + "How many are deleted " + p.where() + " is not known: " + plain(p.Err)
	}
	if p.Gone == 0 {
		return text + "None is deleted " + p.where() + "."
	}
	are := map[bool]string{true: "is", false: "are"}[p.Gone == 1]
	text += fmt.Sprintf("%s %s, the oldest from %s, %s deleted for good", counted(p.Gone, "backup"), p.where(), p.GoneOldest.UTC().Format("2 Jan 2006"), are)
	switch {
	case p.Name != api.BackupLocal: // until then there can be new ones that take the place of others
		text += " with the next backup of everything that succeeds"
		if p.Doubt {
			text += " once the clock of this server is synchronized"
		}
		text += ", or some more"
	case p.Doubt: // root can delete them nevertheless, because that is needed on a full disk
		text += " at once, although it is not certain that the clock of this server is right"
	default:
		text += " at once"
	}
	return text + "."
}
