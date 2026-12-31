package demo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// This file makes files of the pages of the panel:
//
//   - What a page loads after a moment is in it from the start. What it would load again and again
//     is gone, and so is htmx.
//   - Links lead to the other files, and those to the documentation to its pages on the site.
//   - Whatever would send something leads to the notice, a page which says that this is a demo. With
//     the script, demo.js shows that as a message instead. Nothing that somebody has typed is sent:
//     the fields have no names.
//   - Each page says at the top that it belongs to a demo.

const (
	noticePage = "nothing.html"

	docsDir = "../"       // from the directory of the demo
	noticed = "data-demo" // demo.js answers a form or a link with this
)

// contentPolicy is that of the panel, without what only counts in a header: a frame of the home
// page shows the demo.
const contentPolicy = "default-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'"

// frame returns "message" or "notice" of frame.html in the language of the demo.
func (v *visitor) frame(part string) (string, error) {
	in, err := template.New("").Funcs(template.FuncMap{"text": v.language.Text}).ParseFS(files, "frame.html")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	err = in.ExecuteTemplate(&b, part, struct{ Installation, Home string }{docsDir + docs.SitePage("installation"), v.home})
	return b.String(), err
}

// keepNotice makes the notice out of the page for an address that does not exist, which has nothing
// but the menu, a sentence and the end of each page.
func (v *visitor) keepNotice(ctx context.Context) error {
	page, err := v.get(ctx, "/nothing", http.StatusNotFound)
	if err != nil {
		return err
	}
	doc, err := html.Parse(bytes.NewReader(page))
	if err != nil {
		return err
	}
	main := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Main })
	title := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Title })
	if main == nil || title == nil {
		return errors.New("the page for an address that does not exist has no content or no title")
	}
	words, err := v.language.Plain(texts.Of("docs.demo_notice"))
	if err != nil {
		return err
	}
	title.FirstChild.Data = words + " · SimplePanel"
	notice, err := v.frame("notice")
	if err != nil {
		return err
	}
	if err := fill(main, notice); err != nil {
		return err
	}
	if err := v.convert(ctx, doc, true); err != nil {
		return err
	}
	return v.write(noticePage, doc)
}

// convert changes a page as the comment at the top says. A hidden one is not for search engines.
func (v *visitor) convert(ctx context.Context, doc *html.Node, hidden bool) error {
	if err := v.loadParts(ctx, doc); err != nil {
		return err
	}
	for _, n := range elements(doc) {
		if goes(n) {
			n.Parent.RemoveChild(n)
			continue
		}
		if err := v.convertElement(ctx, n); err != nil {
			return err
		}
	}
	return v.addFrame(doc, hidden)
}

// loadParts puts into a page what it would load by itself once it is open.
func (v *visitor) loadParts(ctx context.Context, doc *html.Node) error {
	for _, n := range elements(doc) {
		address := attr(n, "hx-get")
		switch trigger := attr(n, "hx-trigger"); {
		case address == "":
		case trigger == "load":
			part, err := v.get(ctx, address, http.StatusOK)
			if err != nil {
				return err
			}
			filled, err := swap(doc, n, string(part))
			if err != nil {
				return err
			}
			for _, place := range filled {
				if err := v.loadParts(ctx, place); err != nil { // that a part loads itself
					return err
				}
			}
		case strings.HasPrefix(trigger, "every "):
			return fmt.Errorf("this page waits for %s, so something in the made-up data has not ended", address)
		}
	}
	return nil
}

// swap puts what an element has loaded where htmx does: into the element itself or its hx-target, and what has an hx-swap-oob
// into the place that this names. It returns these places.
func swap(doc, n *html.Node, part string) (filled []*html.Node, err error) {
	place := func(id string) (*html.Node, error) {
		for at := range doc.Descendants() {
			if name, ok := strings.CutPrefix(id, "#"); ok && attr(at, "id") == name {
				return at, nil
			}
		}
		return nil, fmt.Errorf("a part of the page belongs into %q, which is not there", id)
	}
	target := n
	if id := attr(n, "hx-target"); id != "" {
		if target, err = place(id); err != nil {
			return nil, err
		}
	}
	if err := fill(target, part); err != nil {
		return nil, err
	}
	filled = []*html.Node{target}
	for at := target.FirstChild; at != nil; {
		piece := at
		at = at.NextSibling
		id, elsewhere := strings.CutPrefix(attr(piece, "hx-swap-oob"), "innerHTML:")
		if !elsewhere {
			continue
		}
		other, err := place(id)
		if err != nil {
			return nil, err
		}
		target.RemoveChild(piece)
		empty(other)
		for piece.FirstChild != nil {
			child := piece.FirstChild
			piece.RemoveChild(child)
			other.AppendChild(child)
		}
		filled = append(filled, other)
	}
	return filled, nil
}

// goes reports whether an element has no use in a file.
func goes(n *html.Node) bool {
	switch n.DataAtom {
	case atom.Script:
		return strings.HasSuffix(attr(n, "src"), "/htmx.min.js")
	case atom.Meta:
		return attr(n, "name") == "htmx-config"
	case atom.Input:
		return attr(n, "type") == "hidden"
	case atom.Noscript: // it is about what is loaded later
		return true
	}
	return hasClass(n, "log-auto") // the switch for loading the log again
}

func (v *visitor) convertElement(ctx context.Context, n *html.Node) error {
	n.Attr = slices.DeleteFunc(n.Attr, func(a html.Attribute) bool { return strings.HasPrefix(a.Key, "hx-") })
	switch n.DataAtom {
	case atom.A:
		return v.convertLink(n)
	case atom.Form:
		signOut := attr(n, "action") == "/logout"
		set(n, "method", "get") // a web server for files refuses anything else
		if signOut {
			set(n, "action", v.home)
			return nil
		}
		set(n, "action", noticePage)
		set(n, noticed, "")
		set(n, "novalidate", "") // or an empty field would be the answer
	case atom.Input, atom.Select, atom.Textarea, atom.Button:
		if attr(n, "type") != "radio" { // these know each other by their name
			unset(n, "name")
			unset(n, "form") // which it is a part of from elsewhere on the page
		}
		unset(n, "formaction") // then the form answers
	case atom.Link, atom.Script, atom.Img:
		for _, key := range []string{"src", "href"} {
			if address := attr(n, key); address != "" {
				name, err := v.asset(ctx, address)
				if err != nil {
					return err
				}
				set(n, key, name)
			}
		}
	}
	return nil
}

func (v *visitor) convertLink(n *html.Node) error {
	u, err := url.Parse(attr(n, "href"))
	if err != nil {
		return err
	}
	host := u.Hostname()
	switch {
	case host == "example.com" || strings.HasSuffix(host, ".example.com"), // a site that is made up
		slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == "download" }): // a file of the server
		unset(n, "download")
		set(n, "href", noticePage)
		set(n, noticed, "")
	case u.Host != "" || u.Path == "": // elsewhere, or on the same page
	case !strings.HasPrefix(u.Path, "/"): // from this file, or from a part that is converted already
	default:
		var file string
		if name, ok := strings.CutPrefix(u.Path+"/", "/docs/"); ok {
			file = docsDir + docs.SitePage(strings.TrimSuffix(name, "/"))
		} else {
			file = v.link(&url.URL{Path: u.Path, RawQuery: u.RawQuery})
		}
		if u.Fragment != "" {
			file += "#" + u.EscapedFragment()
		}
		set(n, "href", file)
	}
	return nil
}

// addFrame adds what the demo has on every page.
func (v *visitor) addFrame(doc *html.Node, hidden bool) error {
	head := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Head })
	body := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Body })
	style := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Script })
	title := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Title })
	if style == nil || title == nil || title.FirstChild == nil {
		return errors.New("the page has no script or no title")
	}
	// Whoever finds the page with a search engine sees what it is.
	words, err := v.language.Plain(texts.Of("docs.demo_title", "title", title.FirstChild.Data))
	if err != nil {
		return err
	}
	title.FirstChild.Data = words
	meta := `<meta http-equiv="Content-Security-Policy" content="` + contentPolicy + `">`
	if hidden {
		meta += `<meta name="robots" content="noindex">`
	}
	// The way out. The dashboard is in the menu, so the name of the panel can lead to the home page.
	brand := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.A && attr(n, "class") == "brand" })
	if brand == nil {
		return errors.New("the page has no name of the panel")
	}
	set(brand, "href", v.home)
	message, err := v.frame("message")
	return errors.Join(
		err,
		// The policy only counts for what comes after it.
		insert(head, title, meta),
		insert(head, style, `<link rel="stylesheet" href="demo.css"><script src="demo.js"></script>`),
		insert(body, nil, message),
	)
}

// The rest are tools for a tree of elements.

// elements lists them before anybody changes the tree.
func elements(doc *html.Node) (all []*html.Node) {
	for n := range doc.Descendants() {
		if n.Type == html.ElementNode {
			all = append(all, n)
		}
	}
	return all
}

func find(doc *html.Node, is func(*html.Node) bool) *html.Node {
	for n := range doc.Descendants() {
		if n.Type == html.ElementNode && is(n) {
			return n
		}
	}
	return nil
}

// insert puts HTML into a parent before one of its children, or at the end.
func insert(parent, before *html.Node, text string) error {
	nodes, err := html.ParseFragment(strings.NewReader(text), parent)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		parent.InsertBefore(n, before)
	}
	return nil
}

// fill replaces what is in an element.
func fill(n *html.Node, text string) error {
	empty(n)
	return insert(n, nil, text)
}

func empty(n *html.Node) {
	for n.FirstChild != nil {
		n.RemoveChild(n.FirstChild)
	}
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func set(n *html.Node, key, value string) {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			n.Attr[i].Val = value
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: value})
}

func unset(n *html.Node, key string) {
	n.Attr = slices.DeleteFunc(n.Attr, func(a html.Attribute) bool { return a.Key == key })
}

func hasClass(n *html.Node, class string) bool {
	return slices.Contains(strings.Fields(attr(n, "class")), class)
}
