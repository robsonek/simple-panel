package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

//go:embed templates static
var files embed.FS

type menuEntry struct {
	Path    string
	Label   texts.Text
	Section string
}

// menu lists the pages of the main menu. An entry is also current on the pages
// below Section.
var menu = []menuEntry{
	{"/", texts.Of("layout.menu_dashboard"), "/ "}, // no page is below it
	{"/sites", texts.Of("layout.menu_sites"), "/sites/"},
	{"/php", texts.Of("layout.menu_php"), "/php/"},
	{"/firewall", texts.Of("layout.menu_firewall"), "/firewall/"},
	{"/backups", texts.Of("layout.menu_backups"), "/backups/"},
	{"/server", texts.Of("layout.menu_server"), "/server/"},
	{"/jobs", texts.Of("layout.menu_jobs"), "/jobs/"},
}

// page is what the layout gets. Data is for the "content" block of the page.
type page struct {
	Title   any // a text, or a string that is the same in every language
	Path    string
	Session *auth.Session // nil hides the menu
	SSH     []warning     // about who can log in to the server
	NoSSH   []texts.Text  // what is not known about that, and why
	Help    string        // the place in the documentation about this page, or ""
	Version string        // of the panel, only with a session
	Data    any

	hasPasskey   bool
	passkeyError error
}

// pagesWithPasskey can have the block "confirm-passkey", which has to know whether the user has a passkey here. That is asked of the
// database before the page is written, see pageTemplates, and for no other page.
var pagesWithPasskey = []string{"account", "confirm", "server", "sites_access", "sites_tls"}

// HasPasskey says whether the user can confirm something with a passkey here. If nobody knows, that is an error of the page, but only if
// it comes to a field for a code.
func (p page) HasPasskey() (bool, error) { return p.hasPasskey, p.passkeyError }

// PasskeyOptions is what a passkey has to sign for the question on this page, or "" if the script has
// to ask for it.
func (p page) PasskeyOptions() string {
	q, _ := p.Data.(question)
	return q.Options
}

// Shared templates: the frame of every page, and blocks for all pages and for
// those about sites.
var sharedTemplates = []string{"templates/layout.html", "templates/blocks.html", "templates/site_blocks.html"}

// pages has a template set per file in templates/, except the shared ones. Each is made when it is first asked for, and once for all
// languages: the templates of a language of its own would take more memory than all the rest of it, thirty times over.
type pages map[string]func() (*pageTemplates, error)

// pageTemplates are the templates of a page. Those of html/template can neither be told the language of a page when they write it nor be
// copied after that, so their functions look here for it.
type pageTemplates struct {
	set *template.Template

	mu sync.Mutex // held while a page is written, which is into memory: nothing that a template does waits for anybody
	in *texts.Language
}

// write returns a block in a language.
func (p *pageTemplates) write(language *texts.Language, block string, data any) ([]byte, error) {
	var b bytes.Buffer
	err := func() error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.in = language
		defer func() { p.in = nil }() // so whatever comes too late is an error and not in the language of somebody else
		return p.set.ExecuteTemplate(&b, block, data)
	}()
	return b.Bytes(), err
}

func (p pages) get(name string) (*pageTemplates, error) {
	made, ok := p[name]
	if !ok {
		return nil, fmt.Errorf("there is no page %q", name)
	}
	return made()
}

// loadPages makes the pages.
func loadPages(static *staticFiles) pages {
	nowhere := func() *texts.Language { return nil } // each page has functions of its own, which know its language
	shared := template.Must(template.New("").Funcs(functions(static, nowhere)).ParseFS(files, sharedTemplates...))

	all := pages{}
	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		panic(err)
	}
	for _, file := range names {
		if !slices.Contains(sharedTemplates, file) {
			name := strings.TrimSuffix(path.Base(file), ".html")
			all[name] = sync.OnceValues(func() (*pageTemplates, error) {
				own, err := shared.Clone() // which several can do at the same time
				if err != nil {
					return nil, err
				}
				p := &pageTemplates{}
				p.set, err = own.Funcs(functions(static, func() *texts.Language { return p.in })).ParseFS(files, file)
				return p, err
			})
		}
	}
	return all
}

// functions are those that the templates have. in returns the language of the page that is being written.
func functions(static *staticFiles, in texts.Now) template.FuncMap {
	return template.FuncMap{
		"text":           in.Text,
		"say":            in.HTML,                                                      // what comes from Go, or from a page to a block
		"plain":          func(shown any) (string, error) { return in().Plain(shown) }, // the same where no tag can be
		"language":       func() string { return in().Tag },
		"direction":      func() string { return in().Direction },
		"jobTitle":       jobTitle,
		"comma":          func() string { return in().Comma() }, // between names of which each is a link of its own
		"semicolons":     texts.Semicolons,
		"english":        texts.OnlyEnglish, // for {{say}}: what no language changes, such as a message of the agent
		"static":         static.url,
		"docs":           documentation().Address,
		"menu":           func() any { return menu },
		"current":        func(path, page, section string) bool { return path == page || strings.HasPrefix(path, section) },
		"args":           args,
		"status":         statusOf,
		"siteStatus":     siteStatusOf,
		"siteKinds":      func() []siteKind { return siteKinds },
		"ownNginxFiles":  func(domain ident.Domain) string { return path.Join(api.OwnNginxDir, domain.String(), "*.conf") },
		"siteTabs":       func() any { return siteTabs },
		"kindOf":         kindOf,
		"guideOf":        guideOf,
		"datetime":       func(t time.Time) (string, error) { return in().Time(t) },
		"clock":          func(t time.Time) string { return t.UTC().Format("15:04:05") },
		"machine":        func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"minPassword":    func() int { return auth.MinPassword },
		"size":           func(n int64) (string, error) { return in().Plain(texts.Size(n)) },
		"bytes":          func(n uint64) (string, error) { return in().Plain(texts.Size(int64(min(n, 1<<62)))) },
		"oneReason":      oneReason,
		"oldest":         func(all []siteBackup) time.Time { return all[len(all)-1].Time },
		"number":         func(n uint64) (string, error) { return in().Plain(texts.Count(int64(min(n, 1<<62)))) },
		"percent":        texts.Percent, // for a text, as the next two
		"hundredths":     func(n float64) texts.Text { return texts.Decimal(n, 2) },
		"quoted":         texts.Quoted,
		"megabytes":      func(n int) (string, error) { return in().Plain(texts.Size(int64(n) << 20)) },
		"minus":          func(a, b int) int { return a - b },
		"join":           func(parts []string) string { return strings.Join(parts, ", ") },
		"sourceTitle":    sourceTitle,
		"updateLine":     updateLine,
		"usedOf":         usedOf,
		"nearerToFiles":  nearerToFiles,
		"mostFiles":      func(d api.Disk) uint64 { return d.Files + d.FreeFiles },
		"memoryOf":       func(used, total int) texts.Text { return usedOf(uint64(max(used, 0))<<20, uint64(max(total, 0))<<20) },
		"allUnchecked":   allUnchecked,
		"inOneLine":      inOneLine,
		"capital":        capital,
		"databaseChoice": databaseChoice,
		"networkNames":   blockedNames,
		"maxDBName":      func() int { return ident.MaxDBName },
		"codeField":      func() string { return codeField },
		"codeHint":       func() texts.Text { return texts.Of("common.code_hint") }, // beside every field for a code but that of the login
		"backField":      func() string { return backField },
		"readField":      func() string { return readField },
		"languageField":  func() string { return languageField },
		"passkeyField":   func() string { return confirmPasskeyField },
		"question":       questionParts,
		"asked":          func(lines []texts.Text) (texts.Question, error) { return in().Question(texts.Lines(lines...)) },
	}
}

// args makes a map from pairs of a key and a value, to pass several values to a
// block.
func args(pairs ...any) (map[string]any, error) {
	if len(pairs)%2 != 0 {
		return nil, fmt.Errorf("args: %d arguments, want pairs", len(pairs))
	}
	m := map[string]any{}
	for i := 0; i < len(pairs); i += 2 {
		key, ok := pairs[i].(string)
		if !ok {
			return nil, fmt.Errorf("args: the key %v is not a string", pairs[i])
		}
		m[key] = pairs[i+1]
	}
	return m, nil
}

// statusLabel is a status in words. Label is a text, or a string that is the same in every language.
type statusLabel struct {
	Label any
	Class string
}

func statusOf(s store.JobStatus) statusLabel {
	switch s {
	case store.JobQueued:
		return statusLabel{texts.Of("common.job_queued"), "status-secondary"}
	case store.JobRunning:
		return statusLabel{texts.Of("common.job_running"), "status-blue"}
	case store.JobSucceeded:
		return statusLabel{texts.Of("common.job_succeeded"), "status-green"}
	case store.JobFailed:
		return statusLabel{texts.Of("common.job_failed"), "status-red"}
	case store.JobInterrupted:
		return statusLabel{texts.Of("common.job_interrupted"), "status-orange"}
	}
	return statusLabel{string(s), "status-secondary"}
}

func siteStatusOf(s store.SiteStatus) statusLabel {
	switch s {
	case store.SiteWorking:
		return statusLabel{texts.Of("common.site_working"), "status-blue"}
	case store.SiteAttention:
		return statusLabel{texts.Of("common.site_attention"), "status-red"}
	case store.SiteActive:
		return statusLabel{texts.Of("common.site_active"), "status-green"}
	case store.SiteDisabled:
		return statusLabel{texts.Of("common.site_disabled"), "status-secondary"}
	}
	return statusLabel{string(s), "status-secondary"}
}

// render sends a page. If it returns an error, it has sent nothing.
// The title is a text, or a string that is the same in every language.
func (s *server) render(w http.ResponseWriter, r *http.Request, status int, name string, title, data any) error {
	p := page{Title: title, Path: r.URL.Path, Session: visitOf(r).session, Data: data}
	if p.Session != nil {
		p.Help = help[name]
	}
	if slices.Contains(pagesWithPasskey, name) {
		p.hasPasskey, p.passkeyError = s.hasPasskey(r)
	} else {
		p.passkeyError = errors.New("the page is not among pagesWithPasskey")
	}
	if p.Session != nil && name != "dashboard" { // which has this among its own warnings, by how bad it is
		ssh, unknown := s.sshStatus(r.Context())
		p.SSH, p.NoSSH = sshWarnings(ssh), sshUnknown(ssh, unknown)
	}
	if p.Session != nil {
		p.Version = s.Version
	}
	return s.execute(w, r, status, name, "layout", p)
}

// renderBlock sends a single block of a page, for htmx.
func (s *server) renderBlock(w http.ResponseWriter, r *http.Request, name, block string, data any) error {
	return s.execute(w, r, http.StatusOK, name, block, data)
}

// execute sends a part of a page in the language of the request.
func (s *server) execute(w http.ResponseWriter, r *http.Request, status int, name, block string, data any) error {
	made, err := visitOf(r).spoken.make(name, block, data)
	if english := s.languages[0].ready(); err != nil && visitOf(r).spoken != english {
		// Whatever is wrong with a translation must not cost the page.
		if instead, no := english.make(name, block, data); no == nil {
			if _, said := s.inEnglish.LoadOrStore(languageOf(r).Tag+" "+name, true); !said {
				s.Log.Error("a page is in English, because it cannot be written in its language", "language", languageOf(r).Tag, "page", name, "error", err)
			}
			made, err = instead, nil
		}
	}
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(made) // unless the visitor has left
	return nil
}

func (l *spoken) make(name, block string, data any) ([]byte, error) {
	page, err := l.pages.get(name)
	if err != nil {
		return nil, err
	}
	made, err := page.write(l.Language, block, data)
	if err != nil {
		return nil, err
	}
	if key := texts.FindUnwritten(made); key != "" {
		return nil, fmt.Errorf("the page %s shows a text without {{say}}: %s", name, key)
	}
	return made, nil
}

// sentence turns the text of an error into a sentence.
func sentence(err error) string { return capital(err.Error()) + "." }

// capital writes the first letter of a text large.
func capital(text string) string {
	if text == "" {
		return "" // DecodeRuneInString has another answer
	}
	first, size := utf8.DecodeRuneInString(text)
	return string(unicode.ToUpper(first)) + text[size:]
}

// staticFiles are the files in static/. Their URLs contain a hash of the
// content, so browsers can keep them forever.
type staticFiles struct {
	urls  map[string]string // by name
	files map[string]staticFile
}

type staticFile struct {
	contentType string
	content     []byte
}

// loadStatic reads them once.
var loadStatic = sync.OnceValue(func() *staticFiles {
	all := &staticFiles{map[string]string{}, map[string]staticFile{}}
	err := fs.WalkDir(files, "static", func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := files.ReadFile(file)
		if err != nil {
			return err
		}
		contentType := mime.TypeByExtension(path.Ext(file))
		if contentType == "" {
			contentType = "text/plain; charset=utf-8"
		}
		name := strings.TrimPrefix(file, "static/")
		url := fmt.Sprintf("/static/%.8x/%s", sha256.Sum256(content), name)
		all.urls[name] = url
		all.files[url] = staticFile{contentType, content}
		return nil
	})
	if err != nil {
		panic(err) // the files are part of the program
	}
	return all
})

// url returns the URL of a file. It panics if there is none, which fails the
// page that asks for it.
func (f *staticFiles) url(name string) string {
	url, ok := f.urls[name]
	if !ok {
		panic(fmt.Sprintf("web: there is no static file %q", name))
	}
	return url
}

func (s *server) serveStatic(w http.ResponseWriter, r *http.Request) error {
	file, ok := s.static.files[r.URL.Path]
	if !ok {
		return store.ErrNotFound
	}
	w.Header().Set("Content-Type", file.contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Del("Vary")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file.content))
	return nil
}
