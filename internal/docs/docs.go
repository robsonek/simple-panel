// Package docs makes HTML of the documentation in docs/, for the panel and for the site that is
// made by internal/docs/site.
//
// The pages can use what CommonMark has, except for HTML, and tables. Links to other pages are
// written as GitHub follows them, such as "backups.md#recovery", and the anchors of the headings
// are those of GitHub, so the files can be read there as well.
//
// The pages in docs/ are English, and those in docs/de/ the same ones in German, see languages.go.
package docs

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"iter"
	"path"
	"slices"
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
	"github.com/robsonek/simple-panel/internal/web/texts"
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
	title texts.Text
	files []string
}

// contents has every page of the documentation, in the order of the navigation.
var contents = []chapter{
	{texts.Of("docs.chapter_first_steps"), []string{overview, "installation.md", "access.md"}},
	{texts.Of("docs.chapter_sites"), []string{"sites.md", "php.md", "databases.md", "redis.md", "certificates.md", "ssh.md", "cron.md", "programs.md", "logs.md"}},
	{texts.Of("docs.chapter_step_by_step"), []string{"wordpress.md", "laravel.md", "deployment.md"}},
	{texts.Of("docs.chapter_backups"), []string{"backups.md", "recovery.md"}},
	{texts.Of("docs.chapter_server"), []string{"server.md", "notifications.md", "status.md", "firewall.md", "own-settings.md", "security.md", "php-without-sury.md"}},
}

// Docs are all pages in one language, with links that fit the place where they are shown.
type Docs struct {
	Chapters []Chapter

	files map[string]*Page
}

// Chapter is a part of the navigation.
type Chapter struct {
	Title template.HTML // which marks an English one among those of another language, as every text does
	Pages []*Page
}

// Page is a page of the documentation.
type Page struct {
	Name     string // "backups" for docs/backups.md, and "" for the overview
	Link     string
	Title    string
	Sections []Section     // the headings below the title
	HTML     template.HTML // or "" after Pack: see Text

	Language  string // in which it is: English also among those of another language that does not have it
	Direction string // ltr or rtl
	// Behind says that the English page has changed since this one was translated, or that nobody has noted from which one it
	// was made.
	Behind bool
	// Added are the anchors that the English page has and this one not yet, because it is behind. Whoever shows the page puts
	// them where it says so, so that no link to them leads to nothing.
	Added []string

	packed  []byte // HTML, compressed
	file    string
	english *Page // from which it was translated, or nil
	source  []byte
	tree    ast.Node
	anchors map[string]bool // also those in Added
	order   []string        // the anchors of its headings
	links   []string        // that the English page had when this one was made from it
}

// Section is a heading that the navigation shows for the present page.
type Section struct{ Anchor, Title string }

// New makes all pages in English. link returns the address of the page with a name. An error is a mistake in
// the pages, which the tests find.
func New(link func(name string) string) (*Docs, error) {
	return load(source.Files, contents, texts.English(), link)
}

// Files has the pages of the program, those of other languages in a directory each.
var Files fs.FS = source.Files

// In is New for another language, with the pages in files. A page that this does not have is there in English. With an error, too,
// there are all pages: it is about the notes, without which all translations count as behind, or about translated pages that cannot be
// shown, which are then English as well.
func In(files fs.FS, language *texts.Language, link func(name string) string) (*Docs, error) {
	return load(files, contents, language, link)
}

// ShareWith takes the pages that are the same in other ones from there, so that the program has them once. It is for the pages of another
// language that are English.
func (d *Docs) ShareWith(other *Docs) {
	for _, c := range d.Chapters {
		for i, page := range c.Pages {
			if same := other.files[page.file]; same != nil && page.Language == same.Language && page.Link == same.Link && page.HTML == same.HTML && len(page.Added) == 0 {
				c.Pages[i], d.files[page.file] = same, same
			}
		}
	}
}

// Pack compresses the pages that are not English. A program with thirty languages keeps all of them, and seldom shows one.
func (d *Docs) Pack() error {
	for _, page := range d.files {
		if page.Language == texts.English().Tag || page.packed != nil {
			continue
		}
		var b bytes.Buffer
		w, err := flate.NewWriter(&b, flate.DefaultCompression)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, string(page.HTML)); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		page.packed, page.HTML = bytes.Clone(b.Bytes()), ""
	}
	return nil
}

// Text returns the HTML of a page, also after Pack.
func (p *Page) Text() (template.HTML, error) {
	if p.packed == nil {
		return p.HTML, nil
	}
	html, err := io.ReadAll(flate.NewReader(bytes.NewReader(p.packed)))
	return template.HTML(html), err // which finish has made
}

func load(files fs.FS, contents []chapter, language *texts.Language, link func(string) string) (*Docs, error) {
	t, wrong := readTranslations(files, language)
	d, err := t.load(contents, link)
	return d, errors.Join(wrong, err)
}

func (t *translations) load(contents []chapter, link func(string) string) (*Docs, error) {
	d := &Docs{files: map[string]*Page{}}
	var wrong []error
	var pages []*Page
	for _, c := range contents {
		title, err := t.language.HTML(c.title)
		if err != nil {
			return nil, err
		}
		chapter := Chapter{Title: title}
		for _, file := range c.files {
			page, err := parseEnglish(t.files, file)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			if other, err := t.parse(page); err != nil {
				wrong = append(wrong, err)
			} else if other != nil && !(other.Behind && misleads(t.names(), page, other)) {
				page = other // nobody is to run a command that the English page has changed or taken out since
			}
			page.Link = link(page.Name)
			chapter.Pages, d.files[file] = append(chapter.Pages, page), page
			pages = append(pages, page)
		}
		d.Chapters = append(d.Chapters, chapter)
	}
	wrong = append(wrong, d.decide(pages)...)
	in, english := newMarkdown(t.language), newMarkdown(texts.English())
	for _, page := range pages {
		markdown := english
		if page.english != nil {
			markdown = in
		}
		if err := d.finish(markdown, page); err != nil {
			return nil, fmt.Errorf("%s: %w", page.file, err)
		}
	}
	for _, page := range pages {
		page.source, page.tree, page.english = nil, nil, nil // only the HTML is needed from now on, and the program keeps it
	}
	return d, errors.Join(wrong...)
}

// decide puts the English page in place of each translation that cannot be shown, and returns why. Only after that is it known where a
// link can lead to: with a translation go the anchors that only it still had, on which another one may have relied.
func (d *Docs) decide(pages []*Page) (wrong []error) {
	for again := true; again; {
		again = false
		for _, page := range pages {
			if page.english == nil {
				continue // finish finds what is wrong with an English page
			}
			if err := d.eachLink(page, func(*ast.Link, string) {}); err != nil {
				wrong = append(wrong, &Mistake{page.file, page.Language, err})
				address := page.Link
				*page = *page.english
				page.Link = address
				again = true
			}
		}
	}
	return wrong
}

func newMarkdown(language *texts.Language) goldmark.Markdown {
	return goldmark.New(
		goldmark.WithExtensions(extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignNone))),
		goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(nodes{language}, 100))),
	)
}

func parseEnglish(files fs.FS, file string) (*Page, error) {
	content, err := fs.ReadFile(files, file)
	if err != nil {
		return nil, err
	}
	return parse(texts.English(), file, content, nil)
}

// parse reads a page. The anchors are those of its headings, or nil if they are made of their words.
func parse(language *texts.Language, file string, content []byte, anchors []string) (*Page, error) {
	page := &Page{file: file, source: content, Language: language.Tag, Direction: language.Direction, anchors: map[string]bool{}}
	if file != overview {
		page.Name = strings.TrimSuffix(file, path.Ext(file))
	}
	page.tree = newMarkdown(language).Parser().Parse(text.NewReader(content))
	titles := 0
	for n := range headings(page.tree) {
		title := textOf(n, content)
		var anchor string
		switch at := len(page.order); {
		case anchors == nil:
			anchor = page.newAnchor(title)
		case at < len(anchors):
			anchor = anchors[at]
			page.anchors[anchor] = true
		}
		page.order = append(page.order, anchor)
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
	if anchors != nil && len(page.order) != len(anchors) {
		return nil, fmt.Errorf("it has %d headings, and the English page that it was made from %d", len(page.order), len(anchors))
	}
	return page, nil
}

// finish puts the right addresses into the links of a page and renders it.
func (d *Docs) finish(markdown goldmark.Markdown, page *Page) error {
	var gone []*ast.Link
	err := d.eachLink(page, func(link *ast.Link, address string) {
		if address == "" {
			gone = append(gone, link)
			return
		}
		link.Destination = []byte(address)
	})
	if err != nil {
		return err
	}
	for _, link := range gone { // only its words stay
		for link.FirstChild() != nil {
			link.Parent().InsertBefore(link.Parent(), link, link.FirstChild())
		}
		link.Parent().RemoveChild(link.Parent(), link)
	}
	var b bytes.Buffer
	if err := markdown.Renderer().Render(&b, page.source, page.tree); err != nil {
		return err
	}
	page.HTML = template.HTML(b.String()) // of files of this program, which have no HTML in them
	return nil
}

// eachLink calls look with each link within the documentation and the address that it leads to, which is empty if that page is gone. It
// returns an error if there is something in the page that no page can have, or a link that leads nowhere.
func (d *Docs) eachLink(page *Page, look func(link *ast.Link, address string)) error {
	return ast.Walk(page.tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.RawHTML, *ast.HTMLBlock:
			return ast.WalkStop, errors.New("there is HTML in it, for example <this>, which has to be in a code span")
		case *ast.Image:
			return ast.WalkStop, errors.New("there is an image in it, which neither the panel nor the site has")
		case *ast.Link:
			if strings.HasPrefix(string(n.Destination), "https://") {
				return ast.WalkContinue, nil
			}
			address, err := d.address(page, string(n.Destination))
			if err != nil {
				return ast.WalkStop, err
			}
			look(n, address)
		}
		return ast.WalkContinue, nil
	})
}

// address returns that of a link in a page. A heading that the English pages have lost since a translation was made is the top of its
// page, and a page that they have lost is "".
func (d *Docs) address(page *Page, link string) (string, error) {
	place := link
	if strings.HasPrefix(place, "#") {
		place = page.file + place
	}
	address, err := d.Address(place)
	if err == nil || !page.Behind || !slices.Contains(page.links, link) {
		return address, err
	}
	file, _, _ := strings.Cut(place, "#")
	if there := d.files[file]; there != nil {
		return there.Link, nil
	}
	return "", nil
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
type nodes struct{ language *texts.Language }

func (n nodes) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	r.Register(ast.KindHeading, n.renderHeading)
	r.Register(extast.KindTable, renderTable)
}

// renderHeading adds a link to itself to a heading, so that its address can be copied.
func (n nodes) renderHeading(w util.BufWriter, content []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	heading := node.(*ast.Heading)
	id, _ := heading.AttributeString("id")
	anchor := id.(string) // set by parse
	if entering {
		_, _ = fmt.Fprintf(w, `<h%d id="%s">`, heading.Level, anchor) // w keeps its first error
		return ast.WalkContinue, nil
	}
	if heading.Level > 1 {
		label, err := n.language.Plain(texts.Of("docs.link_to", "heading", textOf(heading, content)))
		if err != nil {
			return ast.WalkStop, err
		}
		_, _ = fmt.Fprintf(w, ` <a class="anchor" href="#%s" aria-label="%s">#</a>`, anchor, util.EscapeHTML([]byte(label)))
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
