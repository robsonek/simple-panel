package web

import (
	"context"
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
var everyPart = []string{api.UseFiles, api.UseDatabases, api.UseLogs, api.UseRedis}

var partNames = map[string]texts.Text{api.UseFiles: texts.Of("server_disk.part_files"), api.UseDatabases: texts.Of("server_disk.part_databases"), api.UseLogs: texts.Of("server_disk.part_logs"), api.UseRedis: texts.Of("server_disk.part_redis")}

// diskUse asks what one site takes, or everything if site is nil, and has it measured.
func (s *server) diskUse(ctx context.Context, site *ident.Domain) (api.DiskUsage, error) {
	return callAgent[api.DiskUsage](ctx, s, api.OpDiskUsage, api.DiskUsageQuery{Site: site, Measure: true})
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
	case u.AtLeast:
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
	return &status.SiteDisk{Counted: u.Time.UTC().Truncate(time.Second), Bytes: u.Bytes(), AtLeast: u.AtLeast || u.Failed != "",
		FileBytes: u.Parts[api.UseFiles], DatabaseBytes: u.Parts[api.UseDatabases], LogBytes: u.Parts[api.UseLogs], RedisBytes: u.Parts[api.UseRedis]}
}

// sizesOf returns what the list says about the size of each site, and whether that is being measured.
func (s *server) sizesOf(ctx context.Context, sites []store.Site) (sizes map[int64]texts.Text, measuring bool) {
	sizes = map[int64]texts.Text{}
	usage, err := s.diskUse(ctx, nil)
	for _, site := range sites {
		u := useOf(&usage, site.Spec.Domain.String())
		if err != nil || u == nil { // or the server does not have it
			sizes[site.ID] = texts.Of("sites_list.size_unknown")
			continue
		}
		sizes[site.ID] = sizeInList(*u, s.now())
	}
	return sizes, usage.Measuring()
}

// sizeInList is sizeOf for the list of sites, with the day if that is not a recent one.
func sizeInList(u api.DiskUse, now time.Time) texts.Text {
	size, on, old := texts.Size(u.Bytes()), texts.Day(u.Time), now.Sub(u.Time) > day
	switch {
	case u.Time.IsZero() && u.Failed != "":
		return texts.Of("sites_list.size_unknown")
	case u.Time.IsZero():
		return texts.Of("sites_list.size_uncounted")
	case u.AtLeast && old:
		return texts.Of("sites_list.size_at_least_on", "size", size, "day", on)
	case u.AtLeast:
		return texts.Of("sites_list.size_at_least", "size", size)
	case old:
		return texts.Of("sites_list.size_on", "size", size, "day", on)
	}
	return size
}

// sizeLine is what the overview says about it.
func (s *server) sizeLine(ctx context.Context, site store.Site) overviewLine {
	usage, err := s.diskUse(ctx, &site.Spec.Domain)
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
	case u.AtLeast:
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
	return line
}

// siteSize is the same as a part of the page, once more.
func (s *server) siteSize(w http.ResponseWriter, r *http.Request) error {
	site, err := s.siteOf(r)
	if err != nil {
		return err
	}
	return s.renderBlock(w, r, "sites_show", "overview-line", s.sizeLine(r.Context(), site))
}
