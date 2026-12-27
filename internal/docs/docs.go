// Package docs makes HTML of the documentation in docs/, for the panel and for the site that is
// made by internal/docs/site.
//
// The pages can use what CommonMark has, except for HTML, and tables. Links to other pages are
// written as GitHub follows them, such as "backups.md#recovery", and the anchors of the headings
// are those of GitHub, so the files can be read there as well.
package docs

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"iter"
	"path"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	source "github.com/robsonek/simple-panel/docs"
)

// Site is where the documentation of the newest release can be read without a panel.
const Site = "https://robsonek.github.io/simple-panel/docs/"

// SiteDiskFull is the place there for whoever cannot sign in because the disk is full.
const SiteDiskFull = Site + "backups.html#the-disk-is-full"

// SitePage is the name of a page on that site, by what Page.Name has.
func SitePage(name string) string {
	if name == "" {
		return "index.html"
	}
	return name + ".html"
}

// overview is the page that has no name of its own. GitHub shows it below the list of the files.
const overview = "README.md"

// chapter is a part of the navigation, with the files of its pages.
type chapter struct {
	title string
	files []string
}

// contents has every page of the documentation, in the order of the navigation.
var contents = []chapter{
	{"First steps", []string{overview, "installation.md", "access.md"}},
	{"Sites", []string{"sites.md", "php.md", "databases.md", "redis.md", "certificates.md", "ssh.md", "cron.md", "programs.md", "logs.md"}},
	{"Step by step", []string{"wordpress.md", "laravel.md", "deployment.md"}},
	{"Backups", []string{"backups.md", "recovery.md"}},
	{"The server", []string{"server.md", "notifications.md", "status.md", "firewall.md", "own-settings.md", "security.md", "php-without-sury.md"}},
}

// Docs are all pages, with links that fit the place where they are shown.
type Docs struct {
	Chapters []Chapter

	link  func(name string) string
	files map[string]*Page
}

// Chapter is a part of the navigation.
type Chapter struct {
	Title string
	Pages []*Page
}

// Page is a page of the documentation.
type Page struct {
	Name     string // "backups" for docs/backups.md, and "" for the overview
	Link     string
	Title    string
	Sections []Section // the headings below the title
	HTML     template.HTML

	source  []byte
	tree    ast.Node
	anchors map[string]bool
}

// Section is a heading that the navigation shows for the present page.
type Section struct{ Anchor, Title string }

// New makes all pages. link returns the address of the page with a name. An error is a mistake in
// the pages, which the tests find.
func New(link func(name string) string) (*Docs, error) { return load(source.Files, contents, link) }

func load(files fs.FS, contents []chapter, link func(string) string) (*Docs, error) {
	d := &Docs{link: link, files: map[string]*Page{}}
	markdown := goldmark.New(
		goldmark.WithExtensions(extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignNone))),
		goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(nodes{}, 100))),
	)
	for _, c := range contents {
		pages := make([]*Page, len(c.files))
		for i, file := range c.files {
			page, err := parse(markdown, files, file)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			page.Link = link(page.Name)
			pages[i], d.files[file] = page, page
		}
		d.Chapters = append(d.Chapters, Chapter{c.title, pages})
	}
	// Only now is it known where a link can lead to.
	for file, page := range d.files {
		if err := d.finish(markdown, file, page); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return d, nil
}

func parse(markdown goldmark.Markdown, files fs.FS, file string) (*Page, error) {
	content, err := fs.ReadFile(files, file)
	if err != nil {
		return nil, err
	}
	page := &Page{source: content, anchors: map[string]bool{}}
	if file != overview {
		page.Name = strings.TrimSuffix(file, path.Ext(file))
	}
	page.tree = markdown.Parser().Parse(text.NewReader(content))
	titles := 0
	for n := range headings(page.tree) {
		title := textOf(n, content)
		anchor := page.newAnchor(title)
		n.SetAttributeString("id", anchor)
		switch n.Level {
		case 1:
			titles++
			page.Title = title
		case 2:
			page.Sections = append(page.Sections, Section{anchor, title})
		}
	}
	if first, ok := page.tree.FirstChild().(*ast.Heading); !ok || first.Level != 1 || titles != 1 {
		return nil, errors.New("a page has to begin with its title, and to have only one")
	}
	return page, nil
}

// finish puts the right addresses into the links of a page and renders it.
func (d *Docs) finish(markdown goldmark.Markdown, file string, page *Page) error {
	err := ast.Walk(page.tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.RawHTML, *ast.HTMLBlock:
			return ast.WalkStop, errors.New("there is HTML in it, for example <this>, which has to be in a code span")
		case *ast.Image:
			return ast.WalkStop, errors.New("there is an image in it, which neither the panel nor the site has")
		case *ast.Link:
			address := string(n.Destination)
			if strings.HasPrefix(address, "https://") {
				return ast.WalkContinue, nil
			}
			if strings.HasPrefix(address, "#") {
				address = file + address
			}
			address, err := d.Address(address)
			if err != nil {
				return ast.WalkStop, err
			}
			n.Destination = []byte(address)
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return err
	}
	var b bytes.Buffer
	if err := markdown.Renderer().Render(&b, page.source, page.tree); err != nil {
		return err
	}
	page.HTML = template.HTML(b.String()) // of files of this program, which have no HTML in them
	return nil
}

// Page returns the page with a name, or nil.
func (d *Docs) Page(name string) *Page {
	for _, page := range d.files {
		if page.Name == name {
			return page
		}
	}
	return nil
}

// Address returns that of a place in the documentation, which is written as in a link between the
// files, for example "backups.md#recovery".
func (d *Docs) Address(place string) (string, error) {
	file, anchor, inPage := strings.Cut(place, "#")
	page := d.files[file]
	switch {
	case page == nil:
		return "", fmt.Errorf("there is no page for the link to %s", place)
	case !inPage:
		return page.Link, nil
	case !page.anchors[anchor]:
		return "", fmt.Errorf("the page has no heading for the link to %s", place)
	}
	return page.Link + "#" + anchor, nil
}

// newAnchor makes the anchor of a heading as GitHub does.
func (p *Page) newAnchor(title string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r == ' ':
			return '-'
		case r == '-', r == '_', unicode.IsLetter(r), unicode.IsMark(r), unicode.IsNumber(r):
			return unicode.ToLower(r)
		}
		return -1
	}, title)
	unique := name
	for n := 1; p.anchors[unique]; n++ {
		unique = fmt.Sprintf("%s-%d", name, n)
	}
	p.anchors[unique] = true
	return unique
}

// headings returns those of a page in their order.
func headings(tree ast.Node) iter.Seq[*ast.Heading] {
	return func(yield func(*ast.Heading) bool) {
		_ = ast.Walk(tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) { // it returns no error
			if heading, ok := n.(*ast.Heading); ok && entering && !yield(heading) {
				return ast.WalkStop, nil
			}
			return ast.WalkContinue, nil
		})
	}
}

// textOf returns what a reader sees of a node.
func textOf(n ast.Node, content []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(n ast.Node, entering bool) (ast.WalkStatus, error) { // it returns no error
		if t, ok := n.(*ast.Text); ok && entering {
			b.Write(t.Segment.Value(content))
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

// nodes renders what looks different here than goldmark has it.
type nodes struct{}

func (nodes) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	r.Register(ast.KindHeading, renderHeading)
	r.Register(extast.KindTable, renderTable)
}

// renderHeading adds a link to itself to a heading, so that its address can be copied.
func renderHeading(w util.BufWriter, content []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	heading := node.(*ast.Heading)
	id, _ := heading.AttributeString("id")
	anchor := id.(string) // set by parse
	if entering {
		_, _ = fmt.Fprintf(w, `<h%d id="%s">`, heading.Level, anchor) // w keeps its first error
		return ast.WalkContinue, nil
	}
	if heading.Level > 1 {
		_, _ = fmt.Fprintf(w, ` <a class="anchor" href="#%s" aria-label="Link to: %s">#</a>`, anchor, util.EscapeHTML([]byte(textOf(heading, content))))
	}
	_, _ = fmt.Fprintf(w, "</h%d>\n", heading.Level)
	return ast.WalkContinue, nil
}

// renderTable puts a table into a box, which can be scrolled where it is too wide.
func renderTable(w util.BufWriter, _ []byte, _ ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		_, _ = w.WriteString("<div class=\"table-box\">\n<table class=\"table\">\n")
	} else {
		_, _ = w.WriteString("</table>\n</div>\n")
	}
	return ast.WalkContinue, nil
}
