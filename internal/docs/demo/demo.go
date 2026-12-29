// Package demo makes a demo of the panel for the site of the documentation: pages as files, which
// somebody can click through without a server.
//
// No page is written by hand. The handler of the panel itself runs with a database of its own and
// an agent that only gives made-up answers, and Build asks it for every page that the links lead
// to. What a file cannot do is then taken out of the pages or answered by a message, see page.go.
//
// The program that is released must not contain any of this.
package demo

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/jobs"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/rpc/rpctest"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

//go:embed demo.css demo.js frame.html
var files embed.FS

// Build returns all files of the demo by their names. They are for a directory next to the pages
// of the documentation, with the home page above both: docs/demo, docs and the root of the site.
// The same source code gives the same files.
//
// The pages are in this language, also if it is not finished. home is the way from the directory of the demo to the home page.
func Build(ctx context.Context, language *texts.Language, home string) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("/tmp", "sp-demo-") // others are too long for a socket on macOS
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	return build(ctx, dir, language, home)
}

func build(ctx context.Context, dir string, language *texts.Language, home string) (map[string][]byte, error) {
	db, err := store.Open(filepath.Join(dir, "panel.db"))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	cookie, err := tell(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("the past of the demo: %w", err)
	}

	socket := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	server := &agent{db: db}
	go rpctest.Serve(ln, server.answer)

	clock := func() time.Time { return now }
	client := rpc.NewClient(socket)
	var log bytes.Buffer // the handler has answered before anybody reads it
	handler, finish := web.New(web.Deps{
		Store: db, Auth: auth.New(db, clock, strings.NewReader("")), Agent: client, Queue: jobs.New(db, client),
		Log: slog.New(slog.NewTextHandler(&log, nil)), FailedLogins: io.Discard, Now: clock, UnfinishedLanguages: []string{language.Tag},
	})
	defer finish()

	v := &visitor{handler: handler, cookie: cookie, language: language, home: home, files: map[string][]byte{}}
	err = v.visitAll(ctx)
	if err = errors.Join(err, server.failure()); err == nil && log.Len() > 0 {
		err = fmt.Errorf("the panel has logged: %s", log.String())
	}
	if err != nil {
		return nil, err
	}
	return v.files, nil
}

// visitor asks for pages as a browser would, and keeps them.
type visitor struct {
	handler  http.Handler
	cookie   *http.Cookie
	language *texts.Language
	home     string
	files    map[string][]byte
	queue    []string        // addresses of pages that are still to be asked for
	known    map[string]bool // those that are or were in the queue, by the names of their files
}

// visitAll begins at the dashboard and follows every link.
func (v *visitor) visitAll(ctx context.Context) error {
	for _, name := range []string{"demo.css", "demo.js"} {
		content, err := files.ReadFile(name)
		if err != nil {
			return err
		}
		v.files[name] = content
	}
	v.known = map[string]bool{}
	v.link(&url.URL{Path: "/"})
	for len(v.queue) > 0 {
		address := v.queue[0]
		v.queue = v.queue[1:]
		page, err := v.get(ctx, address, http.StatusOK)
		if err != nil {
			return err
		}
		if err := v.keep(ctx, address, page); err != nil {
			return fmt.Errorf("%s: %w", address, err)
		}
	}
	return v.keepNotice(ctx)
}

// keep makes a file of a page.
func (v *visitor) keep(ctx context.Context, address string, page []byte) error {
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	doc, err := html.Parse(bytes.NewReader(page))
	if err != nil {
		return err
	}
	name := fileName(u)
	if err := v.convert(ctx, doc, name != "index.html"); err != nil {
		return err
	}
	return v.write(name, doc)
}

func (v *visitor) write(name string, doc *html.Node) error {
	var b bytes.Buffer
	if err := html.Render(&b, doc); err != nil {
		return err
	}
	v.files[name] = append(b.Bytes(), '\n')
	return nil
}

// link returns the file for a page of the panel, and sees to it that it will be there.
func (v *visitor) link(u *url.URL) string {
	name := fileName(u)
	if !v.known[name] {
		v.known[name] = true
		v.queue = append(v.queue, u.RequestURI())
	}
	return name
}

// fileName is the name of the file for a page: sites-1-cron.html for /sites/1/cron. All of them are
// in one directory, so a link is just this name.
func fileName(u *url.URL) string {
	if u.Path == "/" {
		return "index.html"
	}
	name := strings.ReplaceAll(strings.Trim(u.Path, "/"), "/", "-")
	if u.RawQuery != "" {
		name += "-" + strings.NewReplacer("=", "-", "&", "-").Replace(u.Query().Encode())
	}
	return name + ".html"
}

// asset keeps a static file of the panel. Its name is without the directories and the hash that it
// has there.
func (v *visitor) asset(ctx context.Context, address string) (string, error) {
	name := path.Base(address)
	if _, ok := v.files[name]; ok {
		return name, nil
	}
	content, err := v.get(ctx, address, http.StatusOK)
	if err != nil {
		return "", err
	}
	v.files[name] = content
	return name, nil
}

// get asks the panel for something.
func (v *visitor) get(ctx context.Context, address string, want int) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+panelDomain+address, nil)
	if err != nil {
		return nil, err
	}
	r.RemoteAddr = net.JoinHostPort(addresses[admin], "50000")
	r.AddCookie(v.cookie)
	r.Header.Set("Accept-Language", v.language.Tag)
	w := &recorder{header: http.Header{}, status: http.StatusOK}
	v.handler.ServeHTTP(w, r)
	if w.status != want {
		return nil, fmt.Errorf("the panel answers %s with %d %s", address, w.status, w.header.Get("Location"))
	}
	return w.body.Bytes(), nil
}

// recorder keeps an answer. The one of package httptest would add its flags to the program.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *recorder) Header() http.Header         { return w.header }
func (w *recorder) WriteHeader(status int)      { w.status = status }
func (w *recorder) Write(p []byte) (int, error) { return w.body.Write(p) }
