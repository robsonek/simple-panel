package web

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// What the sites take of the disk. The agent answers with the numbers that it has, and measures them anew if a page asks
// for that (Measure). Until it has, the page asks for that part again, so that the new numbers take their place by
// themselves.

const (
	diskPath = "/server/disk"

	// grownMuch is the share of the disk that a site has to have grown for a warning to name it.
	grownMuch = 100
)

// everyPart are the parts of a site.
var everyPart = []string{api.UseFiles, api.UseDatabases, api.UsePostgreSQL, api.UseLogs, api.UseRedis}

var partNames = map[string]texts.Text{api.UseFiles: texts.Of("server_disk.part_files"), api.UseDatabases: texts.Verbatim(api.MariaDB.String()), api.UsePostgreSQL: texts.Verbatim(api.PostgreSQL.String()),
	api.UseLogs: texts.Of("server_disk.part_logs"), api.UseRedis: texts.Of("server_disk.part_redis")}

// opened reports whether somebody has opened or loaded a page. Only then the sizes are measured: an open page that asks
// for a part of itself again would otherwise order the next measurement before all sites have had their turn.
func opened(r *http.Request) bool {
	return !strings.HasSuffix(r.URL.Path, "/sizes") && !strings.HasSuffix(r.URL.Path, "/size")
}

func useOf(usage *api.DiskUsage, name string) *api.DiskUse {
	if usage == nil {
		return nil
	}
	i := slices.IndexFunc(usage.Uses, func(u api.DiskUse) bool { return u.Name == name })
	if i < 0 {
		return nil
	}
	return &usage.Uses[i]
}

// sizeOf is the number in words, also if there is none.
func sizeOf(u api.DiskUse) texts.Text {
	switch size := texts.Size(u.Bytes()); {
	case u.Time.IsZero() && u.Failed != "":
		return texts.Of("server_disk.not_known")
	case u.Time.IsZero():
		return texts.Of("server_disk.not_counted")
	case u.Incomplete():
		return texts.Of("server_disk.at_least", "size", size)
	default:
		return size
	}
}

// grownBy says how much more or less it is than some days ago, or is nil if that is hardly anything or not known.
func grownBy(u api.DiskUse) texts.Text {
	switch {
	case u.Days == 0 || max(u.Grown, -u.Grown) < 1<<20:
		return nil
	case u.Grown < 0:
		return texts.Of("server_disk.shrunk", "size", texts.Size(-u.Grown), "n", u.Days)
	}
	return texts.Of("server_disk.grown", "size", texts.Size(u.Grown), "n", u.Days)
}

// siteDisk returns the path of the disk with the sites.
func siteDisk(disks []api.Disk) (path string) {
	for _, d := range disks {
		if (d.Path == "/" || api.WebDir == d.Path || strings.HasPrefix(api.WebDir, d.Path+"/")) && len(d.Path) > len(path) {
			path = d.Path
		}
	}
	return path
}

// fullText is what a disk that is almost full leads to and what to do, and which site on it has grown the most, if one has.
func (h *health) fullText(disk api.Disk) texts.Text {
	if disk.Path != siteDisk(h.Server.Disks) {
		return texts.Of("warnings.make_room_on_disk")
	}
	text := []texts.Text{texts.Of("warnings.disk_full_text")}
	if h.Usage != nil {
		var most api.DiskUse
		for _, u := range h.Usage.Uses {
			if u.IsSite() && u.Grown > most.Grown {
				most = u
			}
		}
		if most.Grown > int64(disk.Total/grownMuch) {
			text = append(text, texts.Of("warnings.grown_most", "site", most.Name, "size", texts.Size(most.Grown), "n", most.Days))
		}
	}
	return texts.Sentences(text...)
}

// diskOf returns what a site takes, for the report, or nil if that is not known.
func (h *health) diskOf(domain ident.Domain) *status.SiteDisk {
	u := useOf(h.Usage, domain.String())
	if u == nil || u.Time.IsZero() {
		return nil
	}
	return &status.SiteDisk{Counted: u.Time.UTC().Truncate(time.Second), Bytes: u.Bytes(), AtLeast: u.Incomplete(),
		FileBytes: u.Parts[api.UseFiles], DatabaseBytes: u.Parts[api.UseDatabases] + u.Parts[api.UsePostgreSQL], LogBytes: u.Parts[api.UseLogs], RedisBytes: u.Parts[api.UseRedis]}
}

// siteSizes is what the list says about the size of each site.
type siteSizes struct {
	Of        map[int64]texts.Text
	Counted   time.Time // see lastCount
	Measuring bool
}

func (s *server) sizesOf(r *http.Request, sites []store.Site) (sizes siteSizes, err error) {
	usage, err := callAgent[api.DiskUsage](r.Context(), s, api.OpDiskUsage, api.DiskUsageQuery{Measure: opened(r)})
	usage.Uses = slices.DeleteFunc(usage.Uses, func(u api.DiskUse) bool { return !u.IsSite() })
	sizes = siteSizes{Of: map[int64]texts.Text{}, Counted: lastCount(usage.Uses), Measuring: usage.Measuring()}
	for _, site := range sites {
		if u := useOf(&usage, site.Spec.Domain.String()); u != nil {
			sizes.Of[site.ID] = sizeInList(*u, sizes.Counted)
		} else { // the agent is silent, or the server does not have it
			sizes.Of[site.ID] = texts.Of("sites_list.size_unknown")
		}
	}
	return sizes, err
}

// sizeInList is sizeOf for the list of sites, with the day if it was counted earlier than the others.
func sizeInList(u api.DiskUse, counted time.Time) texts.Text {
	size, on, old := texts.Size(u.Bytes()), texts.Day(u.Time), u.Time.Before(counted)
	switch {
	case u.Time.IsZero() && u.Failed != "":
		return texts.Of("sites_list.size_unknown")
	case u.Time.IsZero():
		return texts.Of("sites_list.size_uncounted")
	case u.Incomplete() && old:
		return texts.Of("sites_list.size_at_least_on", "size", size, "day", on)
	case u.Incomplete():
		return texts.Of("sites_list.size_at_least", "size", size)
	case old:
		return texts.Of("sites_list.size_on", "size", size, "day", on)
	}
	return size
}

// sizeLine is what the overview says about it.
func (s *server) sizeLine(r *http.Request, site store.Site) (overviewLine, error) {
	usage, err := callAgent[api.DiskUsage](r.Context(), s, api.OpDiskUsage, api.DiskUsageQuery{Site: &site.Spec.Domain, Measure: opened(r)})
	line, u := overviewLine{}, useOf(&usage, site.Spec.Domain.String())
	switch {
	case err != nil:
		line.Says = []texts.Text{texts.Of("sites_show.size_not_known", "reason", aboutAgent(err))}
	case u == nil:
		line.Says = []texts.Text{texts.Of("sites_show.size_not_there")}
	case u.Time.IsZero() && u.Failed != "":
		line.Says = []texts.Text{texts.Of("sites_show.size_failed")}
	case u.Time.IsZero():
		line.Says = []texts.Text{texts.Of("sites_show.size_uncounted")}
	case u.Incomplete():
		line.Says = []texts.Text{texts.Of("sites_show.size_at_least", "size", texts.Size(u.Bytes()), "time", u.Time)}
	default:
		line.Says = []texts.Text{texts.Of("sites_show.size", "size", texts.Size(u.Bytes()), "time", u.Time)}
		if grown := grownBy(*u); grown != nil {
			line.Says = []texts.Text{texts.Commas(append(line.Says, grown))}
		}
	}
	if usage.Measuring() {
		line.Again = sitePathOf(site) + "/size"
	}
	return line, err
}

// siteSize is the same as a part of the page, once more. If the agent is silent, what the page has stays, and it asks again.
func (s *server) siteSize(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	line, err := s.sizeLine(r, site)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return nil //nolint:nilerr // see above
	}
	return s.renderBlock(w, r, "sites_show", "overview-line", line)
}
