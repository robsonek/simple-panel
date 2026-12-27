package agent

import (
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// Whoever has got into the panel can ask the agent for anything that the panel can, as often as
// he likes. These are limits for what would keep the sites down or the server busy if it were
// done again and again. Nobody who works with the pages meets them.
const (
	requestsPath = "/run/simple-panel-requests.json"

	maxRestarts        = 10 // of one service that runs, within an hour
	maxProgramRestarts = 30 // of one program of a site, within an hour
	maxInstallations   = 20 // of updates, within an hour: there are eight sources
	maxLooks           = 10 // for updates, within an hour
	maxModes           = 20 // changes of a source to manual mode, within an hour
	maxPHP             = 20 // installations and removals of PHP versions, and as many installations of Redis, within an hour
	maxEmails          = 10 // changes of the address that Let's Encrypt has, within an hour
	maxRestores        = 20 // of sites, within an hour: each makes a backup and stops the site
	maxBackupReads     = 60 // for the question before a site is brought back, within an hour: a remote place may cost something
)

// oncePer notes that something is done now, or refuses that if it was done most times within
// the last hour. what is a sentence without its end, such as "nginx.service was restarted".
func (a *Agent) oncePer(what string, most int, instead string) error {
	a.requests.Lock()
	defer a.requests.Unlock()
	var all map[string][]time.Time
	if _, err := a.readJSON(requestsPath, &all); err != nil {
		slog.Error("the numbers of requests cannot be read and start anew", "error", err)
	}
	if all == nil {
		all = map[string][]time.Time{}
	}
	now := a.now().UTC()
	for name, times := range all {
		// A clock that was ahead does not count.
		times = slices.DeleteFunc(times, func(t time.Time) bool { return now.Sub(t) >= time.Hour || t.After(now) })
		if all[name] = times; len(times) == 0 {
			delete(all, name)
		}
	}
	if done := all[what]; len(done) >= most {
		return rpc.Conflict(fmt.Sprintf("%s from the panel %d times within the last hour, which is the most that is possible. The next time is at %s%s", what, len(done), done[0].Add(time.Hour).Format("2 Jan 2006, 15:04 UTC"), instead))
	}
	all[what] = append(all[what], now)
	return a.writeJSON(requestsPath, all)
}
