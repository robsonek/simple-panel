package web

import (
	"bytes"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// manyLanguages makes languages of the files of a real one, texts and documentation, and gives each of them words of its own. Of
// the documentation they have every second page. all are the files of the texts and of the documentation.
func manyLanguages(t *testing.T, count int) (choices []texts.Choice, tags []string, all [2]fs.FS) {
	t.Helper()
	const real = "pl"
	files, pages := fstest.MapFS{}, fstest.MapFS{}
	read := func(from fs.FS, dir string, use func(i int, name string, content []byte)) {
		list, err := fs.ReadDir(from, dir)
		if err != nil {
			t.Fatal(err)
		}
		for i, file := range list {
			if file.IsDir() {
				continue
			}
			content, err := fs.ReadFile(from, path.Join(dir, file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			use(i, file.Name(), content)
		}
	}
	for i := range count {
		tags = append(tags, fmt.Sprintf("%s-x%02d", real, i))
	}
	english := func(into fstest.MapFS, dir string) func(int, string, []byte) {
		return func(_ int, name string, content []byte) { into[path.Join(dir, name)] = &fstest.MapFile{Data: content} }
	}
	read(os.DirFS("texts"), "en", english(files, "en"))
	read(docs.Files, ".", english(pages, "."))
	read(os.DirFS("texts"), real, func(_ int, name string, content []byte) {
		for _, tag := range tags {
			files[path.Join(tag, name)] = &fstest.MapFile{Data: bytes.ReplaceAll(content, []byte(`"title": "`), []byte(`"title": "`+tag+` `))}
		}
	})
	read(docs.Files, real, func(i int, name string, content []byte) {
		for _, tag := range tags {
			if i%2 == 0 || name == docs.NotesFile {
				pages[path.Join(tag, name)] = &fstest.MapFile{Data: content}
			}
		}
	})
	choices, err := texts.ChoicesIn(files)
	if err != nil || len(choices) != count+1 {
		t.Fatalf("%d languages, %v", len(choices), err)
	}
	return choices, tags, [2]fs.FS{files, pages}
}

// used is the memory in use, without what nobody needs any more.
func used() int {
	runtime.GC()
	runtime.GC() // what the first one has only found, such as in a sync.Pool
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int(m.HeapAlloc >> 10)
}

// The panel is to run on a server with little memory and to have more than thirty languages, and nobody gives back what one takes. It
// was 18 MB for each when every language had templates of its own.
func TestALanguageTakesLittleMemory(t *testing.T) {
	const count, most = 8, 500 // KB for each. It is 410 now, and more than 560 without what keeps the documentation small
	englishPages()
	documentation() // which reads docs.Files
	log := slog.New(slog.DiscardHandler)
	choices, tags, files := manyLanguages(t, count)
	defer func(own fs.FS) { docs.Files = own }(docs.Files)
	docs.Files = files[1]
	languages := offers(choices, tags, log) // as the panel does
	made := func(l *spoken) {
		for name := range l.pages {
			// Most of them are an error without their data, but not before the frame of the page is there.
			_, _ = l.make(name, "layout", page{Title: "x"})
		}
	}
	made(englishPages())
	before := used() // with all files, which are a part of the program otherwise
	for _, language := range languages[1:] {
		l := language.ready()
		if l == nil || reflect.ValueOf(l.pages).Pointer() != reflect.ValueOf(englishPages().pages).Pointer() {
			t.Fatalf("%s has templates of its own, or cannot be read", language.Tag)
		}
		made(l)
		translated := 0
		for _, chapter := range l.manual().Chapters {
			for _, page := range chapter.Pages {
				if page.Language == language.Tag {
					translated++
				}
			}
		}
		if translated < 8 || translated > 16 {
			t.Fatalf("%d pages of the documentation are in %s", translated, language.Tag)
		}
	}
	each := (used() - before) / count
	t.Logf("%d KB for each language", each)
	if each > most {
		t.Errorf("a language takes %d KB, want at most %d: does it have anything of its own that all could share?", each, most)
	}
	runtime.KeepAlive(languages)
	runtime.KeepAlive(choices)
	runtime.KeepAlive(files)
}

// All languages are written with the same templates. Nobody may ever get a word in the language of somebody else.
func TestManyLanguagesAtTheSamePage(t *testing.T) {
	p := signedIn(t)
	p.now = func() time.Time { return p.time }
	choices, tags, _ := manyLanguages(t, 5)
	p.languages = offers(choices, tags, p.Log)
	p.handle("GET /test/broken", func(w http.ResponseWriter, r *http.Request) error { // which ends in the middle of the page Jobs
		return p.render(w, r, http.StatusOK, "jobs", texts.Of("jobs.title"), "no such data")
	})
	paths := []string{"/jobs", "/account", "/jobs", "/docs", "/test/broken", "/nothing"}
	ask := func(path, tag string) string {
		r := httptest.NewRequestWithContext(t.Context(), "GET", path, nil)
		r.Header.Set("Accept-Language", tag)
		r.AddCookie(p.cookie)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return fmt.Sprint(w.Code, w.Body)
	}
	alone := map[string]string{}
	for _, l := range p.languages {
		for _, path := range paths {
			alone[path+l.Tag] = ask(path, l.Tag)
			if page := alone[path+l.Tag]; !strings.Contains(page, `<html lang="`+l.Tag+`"`) || l.Tag != "en" && !strings.Contains(page, l.Tag+" ") {
				t.Fatalf("%s in %s: %.300s", path, l.Tag, page)
			}
		}
	}
	if broken := alone["/test/brokenen"]; !strings.HasPrefix(broken, "500") {
		t.Fatalf("the broken page: %.300s", broken)
	}
	var all sync.WaitGroup
	for i := range 12 {
		all.Go(func() {
			for j := range 40 {
				path, tag := paths[(i+j)%len(paths)], p.languages[(i*5+j*7)%len(p.languages)].Tag
				if got := ask(path, tag); got != alone[path+tag] {
					t.Errorf("%s in %s is another page than when nobody else asks for one", path, tag)
				}
			}
		})
	}
	all.Wait()
}

// What comes back to the templates after a page is written has no language, and is an error.
func TestAPageThatIsWrittenHasNoLanguage(t *testing.T) {
	page, err := loadPages(loadStatic()).get("error")
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []any{nil, struct{}{}} { // the second is an error in the middle
		_, _ = page.write(texts.English(), "layout", data)
		if page.in != nil || !page.mu.TryLock() {
			t.Fatal("the page is still being written")
		}
		page.mu.Unlock()
	}
	if err := page.set.ExecuteTemplate(&bytes.Buffer{}, "alert", map[string]any{"kind": "info", "text": texts.Of("error.failed")}); err == nil {
		t.Error("a text was written in no language")
	}
}

// The question whether there is a passkey is for the database, so it is asked before a page is written, and for no page without the
// block that needs the answer.
func TestWhichPagesAskForAPasskey(t *testing.T) {
	var with []string
	for name, content := range templateFiles(t) {
		if !slices.Contains(sharedTemplates, "templates/"+name+".html") && strings.Contains(content, `{{template "confirm-passkey"`) {
			with = append(with, name)
		} else if name != "blocks" && strings.Contains(content, "HasPasskey") {
			t.Errorf("%s asks for a passkey itself", name)
		}
	}
	if slices.Sort(with); !slices.Equal(with, pagesWithPasskey) {
		t.Errorf("pages with the block: %q, and pagesWithPasskey: %q", with, pagesWithPasskey)
	}

	p := sitesPanel(t)
	path := sitePath(p.activeSite("a.example")) + "/access"
	if page := p.get(path); page.StatusCode != 200 {
		t.Fatalf("%d %s", page.StatusCode, page.text())
	}
	db, err := sql.Open("sqlite", p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("ALTER TABLE passkeys RENAME TO gone"); err != nil {
		t.Fatal(err)
	}
	if page := p.get(path); page.StatusCode != http.StatusInternalServerError {
		t.Errorf("nobody knows of a passkey, and the page says nothing: %d", page.StatusCode)
	}
	if page := p.get("/sites"); page.StatusCode != 200 {
		t.Errorf("a page without a field for a code: %d", page.StatusCode)
	}
}
