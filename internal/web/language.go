package web

import (
	"cmp"
	"html/template"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The language of a page is found once for each request, before anything else looks at it, see languageOf. No address chooses it,
// and no GET stores one.

// spoken is a language with the pages in it. The page of a request, its question and what is confirmed are all in one of them.
type spoken struct {
	*texts.Language
	pages  pages
	manual func() *docs.Docs // made when somebody first reads it
}

func newSpoken(static *staticFiles, language *texts.Language, log *slog.Logger) *spoken {
	return &spoken{language, loadPages(static, language), sync.OnceValue(func() *docs.Docs { return translatedDocs(docs.Files, language, log) })}
}

// offer is a language that somebody can have the panel in.
type offer struct {
	texts.About
	// ready returns the language, or nil if something is wrong with it. That is only found out when somebody first wants it: with
	// many languages, most are never used, and each takes some megabytes.
	ready func() *spoken
}

// offers returns the languages that are finished, and of the others those that unfinished names. English is always the first.
// Whatever is wrong with another one is in the log, and does not keep the panel from starting.
func offers(static *staticFiles, unfinished []string, log *slog.Logger) (all []offer) {
	choices, err := texts.Choices()
	if err != nil {
		log.Error("a language of the panel is left out", "error", err)
	}
	for _, tag := range unfinished {
		if !slices.ContainsFunc(choices, func(c texts.Choice) bool { return c.Tag == tag }) {
			log.Warn("the panel does not have this language", "tag", tag)
		}
	}
	all = append(all, offer{texts.English().About, englishPages})
	for _, c := range choices[1:] {
		if c.Finished || slices.Contains(unfinished, c.Tag) {
			all = append(all, offer{c.About, sync.OnceValue(func() *spoken { return makeReady(static, c, log) })})
		}
	}
	englishPages()
	return all
}

// englishPages has all pages from the start of the panel on, so a broken template is found then and not by a visitor. The tests have
// hundreds of panels, and these pages once.
var englishPages = sync.OnceValue(func() *spoken {
	english := &spoken{texts.English(), loadPages(loadStatic(), texts.English()), documentation}
	for name := range english.pages {
		template.Must(english.pages.get(name))
	}
	return english
})

func makeReady(static *staticFiles, c texts.Choice, log *slog.Logger) *spoken {
	language, err := c.Ready()
	if err != nil {
		log.Error("this language of the panel cannot be used, so its pages are in English", "language", c.Tag, "error", err)
		return nil
	}
	return newSpoken(static, language, log)
}

// pageLanguage is a header with the language of an open page. htmx sends it when it loads a part of that page, see the layout.
const pageLanguage = "Page-Language"

// speak returns the language for a request. setting is that of the account, or "" if it leaves that to the browser or if
// nobody is signed in.
func (s *server) speak(r *http.Request, setting string) *spoken {
	wanted := setting
	if r.Method == http.MethodGet && r.Header.Get("HX-Request") != "" && s.offered(r.Header.Get(pageLanguage)) {
		// Somebody may have chosen another one in another tab since the page was loaded, and it would be in two languages.
		wanted = r.Header.Get(pageLanguage)
	}
	if !s.offered(wanted) {
		wanted = accepted(strings.Join(r.Header.Values("Accept-Language"), ","), s.tags())
	}
	if i := slices.IndexFunc(s.languages, func(o offer) bool { return o.Tag == wanted }); i > 0 {
		if language := s.languages[i].ready(); language != nil {
			return language
		}
	}
	return s.languages[0].ready()
}

func (s *server) offered(tag string) bool {
	return slices.ContainsFunc(s.languages, func(o offer) bool { return o.Tag == tag })
}

func (s *server) tags() []string {
	tags := make([]string, len(s.languages))
	for i, o := range s.languages {
		tags[i] = o.Tag
	}
	return tags
}

// languageOf returns the language in which a request is answered. It is never nil, and stays the same until the request ends.
func languageOf(r *http.Request) *texts.Language { return visitOf(r).spoken.Language }

// accepted returns which of the languages that are offered the header Accept-Language wants most, or "" if it wants none of
// them. The order counts only between languages with the same q.
func accepted(header string, offered []string) string {
	type wish struct {
		tag string
		q   float64
	}
	var wishes []wish
	for one := range strings.SplitSeq(header, ",") {
		if len(wishes) == 50 {
			break // nobody speaks more
		}
		tag, parameters, _ := strings.Cut(one, ";")
		w := wish{strings.ToLower(strings.TrimSpace(tag)), 1}
		if name, value, ok := strings.Cut(parameters, "="); ok && strings.EqualFold(strings.TrimSpace(name), "q") {
			var err error
			if w.q, err = strconv.ParseFloat(strings.TrimSpace(value), 64); err != nil || !(w.q >= 0 && w.q <= 1) { // also NaN
				continue
			}
		}
		if w.tag != "" && w.q > 0 {
			wishes = append(wishes, w)
		}
	}
	slices.SortStableFunc(wishes, func(a, b wish) int { return cmp.Compare(b.q, a.q) })
	for _, w := range wishes {
		if w.tag == "*" {
			return offered[0]
		}
		if tag := offeredFor(w.tag, offered); tag != "" {
			return tag
		}
	}
	return ""
}

// offeredFor returns the language for a tag of a browser: pl for pl-PL, zh-Hant for zh-TW, and if there is nothing nearer,
// pt-BR for pt.
func offeredFor(tag string, offered []string) string {
	tag = usualTag(tag)
	for near := tag; near != ""; near = near[:max(strings.LastIndex(near, "-"), 0)] {
		if i := slices.IndexFunc(offered, func(one string) bool { return strings.EqualFold(one, near) }); i >= 0 {
			return offered[i]
		}
	}
	language, _, _ := strings.Cut(tag, "-")
	if language == "zh" {
		return "" // whoever reads one of the two scripts may not read the other
	}
	if i := slices.IndexFunc(offered, func(one string) bool { return strings.HasPrefix(strings.ToLower(one), language+"-") }); i >= 0 {
		return offered[i]
	}
	return ""
}

// usualTag brings together the names that a language has: browsers name a country where the script is what counts, and some
// languages had another tag before.
func usualTag(tag string) string {
	language, rest, _ := strings.Cut(tag, "-")
	parts := strings.Split(rest, "-")
	has := func(any ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return slices.Contains(any, part) })
	}
	switch language {
	case "zh":
		if has("hant") || has("tw", "hk", "mo") && !has("hans") {
			return "zh-hant"
		}
		return "zh-hans"
	case "sr":
		if has("latn") || has("me") && !has("cyrl") {
			return "sr-latn"
		}
		return "sr-cyrl"
	case "no", "nn":
		return "nb"
	case "iw":
		return "he"
	case "in":
		return "id"
	}
	return tag
}
