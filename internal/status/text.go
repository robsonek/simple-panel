package status

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	notKnown = "not known"
	disabled = "disabled" // Site.State
)

// Print writes the report for somebody who reads it at a terminal.
func (r Report) Print(w io.Writer) {
	var b strings.Builder
	r.print(&b)
	fmt.Fprint(w, Plain(b.String()))
}

func (r Report) print(w io.Writer) {
	about := "This server"
	if r.About != AboutServer {
		about = r.About
	}
	fmt.Fprintf(w, "%s, %s\n%s\n", about, moment(r.Time), r.verdict())
	for _, p := range r.Problems {
		p.print(w)
	}
	if len(r.Unknown) > 0 {
		fmt.Fprint(w, "\nThis could not be found out, so it may need you:\n")
		for _, m := range r.Unknown {
			fmt.Fprintf(w, "  - %s: %s\n", m.What, m.Reason)
		}
	}
	if r.Server != nil {
		r.Server.print(w)
		if len(r.Sites) > 0 {
			fmt.Fprint(w, "\nSites\n")
		}
		width := 0
		for _, site := range r.Sites {
			width = max(width, len(site.Domain))
		}
		for _, site := range r.Sites {
			fmt.Fprintf(w, "  %-*s  %-9s  %s\n", width, site.Domain, site.State, site.brief())
		}
		return
	}
	for _, site := range r.Sites {
		site.print(w)
	}
}

func (r Report) verdict() string {
	open := 0
	for _, p := range r.Problems {
		if !p.Hidden {
			open++
		}
	}
	switch {
	case open == 1:
		return "One thing needs attention:"
	case open > 1:
		return fmt.Sprintf("%d things need attention:", open)
	case r.Server == nil && len(r.Sites) == 0:
		return "Nothing could be found out."
	case r.Status == Unknown:
		return "No problem is known, but not all could be looked at."
	}
	if len(r.Problems) > 0 {
		return "Nothing needs attention but what somebody has hidden:"
	}
	return "Everything that is looked at is in order."
}

func (p Problem) print(w io.Writer) {
	hidden := ""
	if p.Hidden {
		hidden = ", hidden on the dashboard"
	}
	fmt.Fprintf(w, "\n  %s: %s [%s%s]\n", p.Level, p.Title, p.Key, hidden)
	if p.Text != "" {
		fmt.Fprintf(w, "    %s\n", p.Text)
	}
	if p.Command != "" {
		fmt.Fprintf(w, "      %s\n", p.Command)
	}
}

// row writes a name and what belongs to it, one below the other.
func row(w io.Writer, name string, lines ...string) {
	if len(lines) == 0 {
		lines = []string{"none"}
	}
	for i, line := range lines {
		if i > 0 {
			name = ""
		}
		fmt.Fprintf(w, "  %-15s %s\n", name, line)
	}
}

func (s Server) print(w io.Writer) {
	fmt.Fprint(w, "\nServer\n")
	row(w, "Panel", fmt.Sprintf("%s, web interface %s, agent %s", s.Panel, sure(s.Web), sure(s.Agent)))
	if s.Started == nil {
		row(w, "Started", notKnown)
	} else {
		row(w, "Started", moment(*s.Started))
	}
	if len(s.Load) == 3 && s.CPUs != nil {
		row(w, "Load", fmt.Sprintf("%.2f now, %.2f within 5 minutes, %.2f within 15 minutes, processors: %d", s.Load[0], s.Load[1], s.Load[2], *s.CPUs))
	} else {
		row(w, "Load", notKnown)
	}
	if s.MemoryBytes == nil || s.MemoryFree == nil {
		row(w, "Memory", notKnown)
	} else {
		row(w, "Memory", fmt.Sprintf("%s of %s used", Size(*s.MemoryBytes-*s.MemoryFree), Size(*s.MemoryBytes)))
	}
	disks := []string{notKnown}
	if s.Disks != nil {
		disks = nil
		for _, d := range s.Disks {
			disks = append(disks, fmt.Sprintf("%s  %d%% used, %s of %s", d.Path, d.Percent, Size(int64(min(d.UsedBytes, 1<<62))), Size(int64(min(d.TotalBytes, 1<<62)))))
		}
	}
	row(w, "Disks", disks...)
	services := []string{notKnown}
	if s.Services != nil {
		services = nil
		for _, one := range s.Services {
			services = append(services, one.Name+" "+one.State)
		}
		services = []string{strings.Join(services, ", ")}
	}
	row(w, "Services", services...)
	row(w, "Updates", s.updates())
	places := []string{notKnown}
	if s.Backups != nil {
		places = placeLines(s.Backups.Places)
		if s.Backups.Next != nil {
			places = append(places, "the next one "+moment(*s.Backups.Next))
		}
	}
	row(w, "Backups", places...)
	versions := []string{notKnown}
	if s.Versions != nil {
		versions = nil
		for _, name := range slices.Sorted(maps.Keys(s.Versions)) {
			versions = append(versions, name+" "+s.Versions[name])
		}
		versions = []string{strings.Join(versions, ", ")}
	}
	row(w, "Versions", versions...)
	for i, advice := range s.Recommendations {
		if i == 0 {
			fmt.Fprint(w, "\nRecommendations, which are no problems\n")
		}
		fmt.Fprintf(w, "  - %s\n", advice.Title)
		if advice.Command != "" {
			fmt.Fprintf(w, "      %s\n", advice.Command)
			continue
		}
		if len(advice.Names) > 0 {
			fmt.Fprintf(w, "      %s\n", strings.Join(advice.Names, ", "))
		}
		if advice.Text != "" {
			fmt.Fprintf(w, "      %s\n", advice.Text)
		}
	}
}

func sure(state string) string {
	if state == NotSure {
		return notKnown
	}
	return state
}

func (s Server) updates() string {
	text := notKnown
	if u := s.Updates; u != nil && u.Looked == nil {
		text = "the server has not looked for any yet"
	} else if u != nil && u.Pending != nil {
		text = fmt.Sprintf("%d pending", *u.Pending)
		if u.Security != nil && *u.Security > 0 {
			text += fmt.Sprintf(", %d of them for the security of Debian", *u.Security)
		}
	}
	switch {
	case s.RebootNeeded == nil:
		text += "; whether a restart is needed is " + notKnown
	case *s.RebootNeeded:
		text += "; the server has to be restarted"
	}
	return text
}

func placeLines(places []Place) (lines []string) {
	names := map[string]string{"local": "on this server", "remote": "remote"}
	for _, p := range places {
		text := "never"
		if p.LastSuccess != nil {
			text = moment(*p.LastSuccess)
		}
		if p.Failed {
			text += ", and the last attempt has failed"
		}
		lines = append(lines, fmt.Sprintf("%s: %s", names[p.Name], text))
	}
	return lines
}

// brief is a site in a list.
func (s Site) brief() string {
	words := []string{s.Kind}
	if s.PHP != nil {
		words = []string{"PHP " + s.PHP.Version}
	}
	if s.State == SiteMissing {
		return strings.Join(append(words, "not on the server any more", s.lastBackup()), ", ")
	}
	if s.MemoryBytes == nil {
		words = append(words, "memory "+notKnown)
	} else {
		words = append(words, Size(*s.MemoryBytes)+" of memory")
	}
	if s.Disk == nil {
		words = append(words, "size "+notKnown)
	} else {
		words = append(words, s.Disk.size()+" on the disk")
	}
	count := func(known bool, n int, one, many string) {
		switch {
		case !known:
			words = append(words, many+" "+notKnown)
		case n == 1:
			words = append(words, "1 "+one)
		case n > 1:
			words = append(words, fmt.Sprintf("%d %s", n, many))
		}
	}
	count(s.Programs != nil, len(s.Programs), "program", "programs")
	count(s.Redis != nil, len(s.Redis), "Redis", "Redis")
	count(s.CronJobs != nil, len(s.CronJobs), "cron job", "cron jobs")
	words = append(words, "network "+s.Network.text())
	if s.State != disabled {
		words = append(words, "certificate "+s.Certificate.text())
	}
	return strings.Join(append(words, s.lastBackup()), ", ")
}

func (s Site) lastBackup() string {
	if s.Backups == nil {
		return "backups " + notKnown
	}
	var newest *time.Time
	for _, p := range s.Backups {
		if p.LastSuccess != nil && (newest == nil || p.LastSuccess.After(*newest)) {
			newest = p.LastSuccess
		}
	}
	switch {
	case newest != nil:
		return "last backup " + moment(*newest)
	case s.State == SiteMissing:
		return "no backup"
	}
	return "no backup yet"
}

func (s Site) print(w io.Writer) {
	fmt.Fprint(w, "\nThe site\n")
	row(w, "State", s.State)
	if php := s.PHP; php != nil {
		text := php.Version
		if php.State != nil {
			text += ", " + *php.State
		}
		row(w, "PHP", text, fmt.Sprintf("memory_limit %d MB, uploads up to %d MB, %d seconds, %d input variables, %d requests at the same time",
			php.MemoryMB, php.UploadMB, php.MaxSeconds, php.MaxInputVars, php.MaxRequests))
	}
	if s.State == SiteMissing {
		s.printBackups(w)
		return
	}
	row(w, "Memory", ofLimit(s.MemoryBytes, s.MemoryLimitBytes, Size))
	number := func(n int64) string { return fmt.Sprint(n) }
	row(w, "Processes", ofLimit(s.Tasks, s.TasksLimit, number)+", with their threads")
	row(w, "Disk", s.Disk.lines()...)
	lists := func(name string, known bool, lines []string) {
		if !known {
			lines = []string{notKnown}
		}
		row(w, name, lines...)
	}
	var programs, redis, jobs []string
	for _, p := range s.Programs {
		text := p.Name + "  " + p.State
		if p.Since != nil {
			text += " since " + moment(*p.Since)
		}
		if p.MemoryBytes != nil {
			text += ", " + Size(*p.MemoryBytes)
		}
		if p.Crashes > 0 {
			text += fmt.Sprintf(", ended with an error: %d times", p.Crashes)
		}
		programs = append(programs, text)
	}
	lists("Programs", s.Programs != nil, programs)
	for _, one := range s.Redis {
		text := one.Name + "  " + one.State + ", " + ofLimit(one.UsedBytes, one.LimitBytes, Size)
		if one.Refusing {
			text += ", takes no new data"
		}
		redis = append(redis, text)
	}
	lists("Redis", s.Redis != nil, redis)
	for _, job := range s.CronJobs {
		jobs = append(jobs, job.line())
	}
	lists("Cron jobs", s.CronJobs != nil, jobs)
	network := []string{s.Network.text()}
	if s.Network != nil {
		network = append(network, s.Network.Exceptions...)
	}
	row(w, "Network", network...)
	if s.State == disabled && s.Certificate == nil {
		row(w, "Certificate", "not used while the site is disabled")
	} else {
		row(w, "Certificate", s.Certificate.text())
	}
	s.printBackups(w)
	lists("Differences", s.Differences != nil, s.Differences)
}

func (d *SiteDisk) size() string {
	if d.AtLeast {
		return "at least " + Size(d.Bytes)
	}
	return Size(d.Bytes)
}

func (d *SiteDisk) lines() []string {
	if d == nil {
		return []string{notKnown}
	}
	var parts []string
	for _, part := range []struct {
		name  string
		bytes int64
	}{{"files", d.FileBytes}, {"databases", d.DatabaseBytes}, {"logs", d.LogBytes}, {"Redis", d.RedisBytes}} {
		if part.bytes > 0 {
			parts = append(parts, part.name+" "+Size(part.bytes))
		}
	}
	lines := []string{fmt.Sprintf("%s, counted %s", d.size(), moment(d.Counted))}
	if len(parts) > 0 {
		lines = append(lines, strings.Join(parts, ", "))
	}
	return lines
}

func (s Site) printBackups(w io.Writer) {
	backups := placeLines(s.Backups)
	switch {
	case s.Backups == nil:
		backups = []string{notKnown}
	case s.BackupBytes != nil:
		backups = append(backups, Size(*s.BackupBytes)+" in the last one")
	}
	row(w, "Backups", backups...)
}

func (job CronJob) line() string {
	text := fmt.Sprintf("%d  %s  %s", job.ID, job.Schedule, job.Result)
	if job.Result == CronFailed && job.ExitCode != nil {
		text += fmt.Sprintf(" with exit code %d", *job.ExitCode)
	}
	if job.Started != nil {
		text += ", started " + moment(*job.Started)
	}
	if job.Result == CronSucceeded && !job.Certain {
		text += ", but a start since then may be missing"
	}
	if !job.Enabled {
		text += ", switched off"
	}
	return text
}

func (n *Network) text() string {
	if n == nil {
		return notKnown
	}
	text := "open"
	if n.Closed {
		text = "closed"
	}
	if !n.Certain {
		text += " by its settings"
	}
	switch len(n.Exceptions) {
	case 0:
		return text
	case 1:
		return text + ", 1 exception"
	}
	return fmt.Sprintf("%s, %d exceptions", text, len(n.Exceptions))
}

func (c *Certificate) text() string {
	switch {
	case c == nil:
		return notKnown
	case c.Ends == nil:
		return "missing"
	case !c.Trusted:
		return "until " + moment(*c.Ends) + ", signed by the server itself"
	}
	return "until " + moment(*c.Ends)
}

func ofLimit(n, limit *int64, write func(int64) string) string {
	switch {
	case n == nil:
		return notKnown
	case limit == nil:
		return write(*n)
	}
	return write(*n) + " of " + write(*limit)
}

func moment(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04 UTC") }

// Size writes a number of bytes.
func Size(n int64) string {
	switch {
	case n < 0:
		return "Unknown"
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	}
	size, unit := float64(n)/1024, 0
	for ; size >= 1024 && unit < 3; unit++ {
		size /= 1024
	}
	return fmt.Sprintf("%.1f %s", size, []string{"KB", "MB", "GB", "TB"}[unit])
}
