package web

import (
	"bytes"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// manyLanguages makes languages of the files of a real one, texts and documentation, and gives each of them words of its own.
func manyLanguages(t *testing.T, count int) (all []*texts.Language, manual fs.FS) {
	t.Helper()
	const real = "pl"
	files, pages := fstest.MapFS{}, fstest.MapFS{}
	read := func(from fs.FS, into fstest.MapFS, dir string, tags ...string) {
		list, err := fs.ReadDir(from, dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range list {
			name := path.Join(dir, file.Name())
			if file.IsDir() {
				continue
			}
			content, err := fs.ReadFile(from, name)
			if err != nil {
				t.Fatal(err)
			}
			for _, tag := range tags {
				into[path.Join(tag, file.Name())] = &fstest.MapFile{Data: bytes.ReplaceAll(content, []byte(`"title": "`), []byte(`"title": "`+tag+` `))}
			}
		}
	}
	var tags []string
	for i := range count {
		tags = append(tags, fmt.Sprintf("%s-x%02d", real, i))
	}
	read(os.DirFS("texts"), files, "en", "en")
	read(os.DirFS("texts"), files, real, tags...)
	read(docs.Files, pages, ".", ".")
	read(docs.Files, pages, real, tags...)
	// English has no title that begins with a tag, so its notes hold.
	english, err := os.ReadDir("texts/en")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range english {
		if files["en/"+file.Name()].Data, err = os.ReadFile("texts/en/" + file.Name()); err != nil {
			t.Fatal(err)
		}
	}
	choices, err := texts.ChoicesIn(files)
	if err != nil || len(choices) != count+1 {
		t.Fatalf("%d languages, %v", len(choices), err)
	}
	for _, c := range choices[1:] {
		l, err := c.Ready()
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, l)
	}
	return all, pages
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
	const count, most = 6, 1500 // KB for each
	englishPages()
	documentation()
	made := func(l *spoken) {
		for name := range l.pages {
			// Most of them are an error without their data, but not before the frame of the page is there.
			_, _ = l.make(name, "layout", page{Title: "x"})
		}
	}
	made(englishPages())
	before := used()
	languages, pages := manyLanguages(t, count)
	log := slog.New(slog.DiscardHandler)
	var all []*spoken
	for _, language := range languages {
		one := newSpoken(language, englishPages().pages, log)
		manual := translatedDocs(pages, language, log)
		one.manual = func() *docs.Docs { return manual }
		if page := manual.Page("backups"); page.Language != language.Tag {
			t.Fatalf("the documentation of %s is %s", language.Tag, page.Language)
		}
		made(one)
		all = append(all, one)
	}
	languages, pages = nil, nil // the files, which are a part of the program otherwise
	each := (used() - before) / count
	t.Logf("%d KB for each language", each)
	if each > most {
		t.Errorf("a language takes %d KB, want at most %d: does it have anything of its own that all could share?", each, most)
	}
	runtime.KeepAlive(all)
}

// All languages are written with the same templates. Nobody may ever get a word in the language of somebody else.
func TestManyLanguagesAtTheSamePage(t *testing.T) {
	p := signedIn(t)
	p.now = func() time.Time { return p.time }
	languages, _ := manyLanguages(t, 5)
	p.speaks(append([]*texts.Language{texts.English()}, languages...)...)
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
