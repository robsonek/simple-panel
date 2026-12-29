package web

import (
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// documentation has the English pages below /docs, which are part of the program and so fit its version. Those of another language are
// at the same addresses, and have the same places.
var documentation = sync.OnceValue(func() *docs.Docs {
	all, err := docs.New(docsAt("/docs"))
	if err != nil {
		panic(err) // the tests of package docs find this
	}
	return all
})

// englishDocs is where somebody whose panel speaks another language reads the English pages. All links there lead to English ones as
// well, whether there is a translation of a page or not, but for the one that leads back.
const englishDocs = "/docs/en"

var documentationInEnglish = sync.OnceValue(func() *docs.Docs {
	all, err := docs.New(docsAt(englishDocs))
	if err != nil {
		panic(err)
	}
	return all
})

func docsAt(root string) func(name string) string {
	return func(name string) string {
		if name == "" {
			return root
		}
		return root + "/" + name
	}
}

// translatedDocs returns the documentation in another language, and each page in English that it does not have, or whose commands
// are not those of the English page any more.
func translatedDocs(files fs.FS, language *texts.Language, log *slog.Logger) *docs.Docs {
	all, err := docs.In(files, language, docsAt("/docs"))
	if err != nil {
		log.Error("something is wrong with the documentation in this language: these pages are in English, or all are marked as out of date if it is about the notes", "language", language.Tag, "error", err)
	}
	if all == nil {
		return documentation()
	}
	all.ShareWith(documentation())
	if err := all.Pack(); err != nil { // it stays as it is then
		log.Error("the pages of the documentation could not be compressed", "language", language.Tag, "error", err)
	}
	return all
}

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
	// English leads to the English page of a translated one, and Back from the English pages to those of the visit.
	English, Back string
}

func (s *server) docsPage(w http.ResponseWriter, r *http.Request) error {
	all, view := visitOf(r).spoken.manual(), docsView{Version: s.Version}
	inEnglish := languageOf(r).Tag != texts.English().Tag && strings.HasPrefix(r.URL.Path+"/", englishDocs+"/")
	if inEnglish {
		all = documentationInEnglish()
	}
	page := all.Page(r.PathValue("name"))
	if page == nil {
		return store.ErrNotFound
	}
	if inEnglish {
		view.Back = docsAt("/docs")(page.Name)
	} else if page.Language != texts.English().Tag {
		view.English = docsAt(englishDocs)(page.Name)
	}
	view.Chapters, view.Page = all.Chapters, page
	title := texts.Verbatim(page.Title)
	if page.Language != languageOf(r).Tag {
		title = texts.OnlyEnglish(page.Title)
	}
	return s.render(w, r, http.StatusOK, "docs", title, view)
}
