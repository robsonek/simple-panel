package web

import (
	"net/http"
	"sync"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// documentation has the pages below /docs, which are part of the program and so fit its version.
var documentation = sync.OnceValue(func() *docs.Docs {
	all, err := docs.New(func(name string) string {
		if name == "" {
			return "/docs"
		}
		return "/docs/" + name
	})
	if err != nil {
		panic(err) // the tests of package docs find this
	}
	return all
})

// help is the place in the documentation for each page of the panel, by the name of its template.
// The layout links it.
var help = map[string]string{
	"account":           "access.md#your-account",
	"account_passkey":   "access.md#passkeys",
	"audit":             "server.md#the-audit-log",
	"backups":           "backups.md",
	"backups_restore":   "backups.md#a-site-that-was-deleted",
	"confirm":           "access.md#authentication-codes",
	"dashboard":         "server.md#the-dashboard",
	"firewall":          "firewall.md",
	"job":               "server.md#jobs",
	"jobs":              "server.md#jobs",
	"php":               "php.md",
	"server":            "server.md#the-page-of-the-server",
	"server_disk":       "server.md#what-takes-space-on-the-disk",
	"sites_access":      "sites.md#who-can-open-a-site",
	"sites_backups":     "backups.md#restoring-a-site",
	"sites_cron":        "cron.md",
	"sites_cron_job":    "cron.md#writing-a-schedule",
	"sites_cron_output": "cron.md#what-happened",
	"sites_databases":   "databases.md",
	"sites_list":        "sites.md",
	"sites_logs":        "logs.md",
	"sites_new":         "sites.md#adding-a-site",
	"sites_network":     "sites.md#what-a-site-reaches",
	"sites_php":         "php.md#limits-of-a-site",
	"sites_program":     "programs.md#what-the-states-mean",
	"sites_programs":    "programs.md",
	"sites_redis":       "redis.md",
	"sites_settings":    "sites.md#changing-a-site",
	"sites_show":        "sites.md#the-overview-of-a-site",
	"sites_ssh":         "ssh.md",
	"sites_tls":         "certificates.md",
}

// docsView is the data of a page of the documentation.
type docsView struct {
	Chapters []docs.Chapter
	Page     *docs.Page
	Version  string // of the program, which the pages fit
}

func (s *server) docsPage(w http.ResponseWriter, r *http.Request) error {
	all := documentation()
	page := all.Page(r.PathValue("name"))
	if page == nil {
		return store.ErrNotFound
	}
	return s.render(w, r, http.StatusOK, "docs", texts.OnlyEnglish(page.Title), docsView{all.Chapters, page, s.Version})
}
