package web

import (
	"cmp"
	"context"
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
	pages  pages             // the same for all
	manual func() *docs.Docs // made when somebody first reads it
}

func newSpoken(language *texts.Language, pages pages, log *slog.Logger) *spoken {
	return &spoken{language, pages, sync.OnceValue(func() *docs.Docs { return translatedDocs(docs.Files, language, log) })}
}

// offer is a language that somebody can have the panel in.
type offer struct {
	texts.About
	// ready returns the language, or nil if something is wrong with it. That is only found out when somebody first wants it: with
	// many languages, most are never used.
	ready func() *spoken
}

// offers returns those of the choices that are finished, and of the others those that unfinished names, which is the only way to
// one that is not. English is always the first.
func offers(choices []texts.Choice, unfinished []string, log *slog.Logger) (all []offer) {
	for _, tag := range unfinished {
		if !slices.ContainsFunc(choices, func(c texts.Choice) bool { return c.Tag == tag }) {
			log.Warn("the panel does not have this language", "tag", tag)
		}
	}
	all = append(all, offer{texts.English().About, englishPages})
	for _, c := range choices[1:] {
		if c.Finished || slices.Contains(unfinished, c.Tag) {
			all = append(all, offer{c.About, sync.OnceValue(func() *spoken { return makeReady(c, log) })})
		}
	}
	englishPages()
	return all
}

// englishPages has all pages from the start of the panel on, so a broken template is found then and not by a visitor. The tests have
// hundreds of panels, and these pages once.
var englishPages = sync.OnceValue(func() *spoken {
	english := &spoken{texts.English(), loadPages(loadStatic()), documentation}
	for name := range english.pages {
		if _, err := english.pages.get(name); err != nil {
			panic(err)
		}
	}
	return english
})

func makeReady(c texts.Choice, log *slog.Logger) *spoken {
	language, err := c.Ready()
	if err != nil {
		log.Error("this language of the panel cannot be used, so its pages are in English", "language", c.Tag, "error", err)
		return nil
	}
	return newSpoken(language, englishPages().pages, log)
}

// pageLanguage is a header with the language of an open page. htmx sends it when it loads a part of that page, see the layout.
const pageLanguage = "Page-Language"

// speak finds the language for a request once it is known who has sent it. Nothing makes a language for a request that shows
// none, such as one for a static file.
func (s *server) speak(r *http.Request) {
	visitOf(r).spoken = s.languageFor(r)
}

func (s *server) languageFor(r *http.Request) *spoken {
	session, wanted := visitOf(r).session, ""
	if session != nil {
		wanted = session.Language // "" leaves it to the browser
	}
	if session != nil && r.Method == http.MethodGet && r.Header.Get("HX-Request") != "" && s.offered(r.Header.Get(pageLanguage)) {
		// Somebody may have chosen another one in another tab since the page was loaded, and it would be in two languages.
		wanted = r.Header.Get(pageLanguage)
	}
	if !s.offered(wanted) {
		wanted = accepted(strings.Join(r.Header.Values("Accept-Language"), ","), s.tags())
	}
	return s.ready(wanted)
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

// answerAsAsked takes the language of the form out of a request, and has it answered in that one. Its question was read and signed in
// it, and somebody else with a session of the account can have changed the setting since then: as often as he likes, so that
// nobody could ever confirm anything. It counts for this request alone, and only if the panel offers it.
func (s *server) answerAsAsked(r *http.Request) {
	tag := r.PostForm.Get(languageField)
	r.PostForm.Del(languageField)
	if visitOf(r).session != nil && s.offered(tag) {
		visitOf(r).spoken = s.ready(tag)
	}
}

// ready returns a language that is offered. If something is wrong with it, or it is none of them, that is English.
func (s *server) ready(tag string) *spoken {
	if i := slices.IndexFunc(s.languages, func(o offer) bool { return o.Tag == tag }); i > 0 {
		if language := s.languages[i].ready(); language != nil {
			return language
		}
	}
	return s.languages[0].ready()
}

// languageOf returns the language in which a request is answered. It is never nil for a handler, which finds it as it stays until
// the request ends.
func languageOf(r *http.Request) *texts.Language { return visitOf(r).spoken.Language }

// languageIn is languageOf by the context of the request.
func languageIn(ctx context.Context) *texts.Language {
	return ctx.Value(visitKey{}).(*visit).spoken.Language
}

// wish is a language in the header Accept-Language, in small letters, or "*" for any that is not named beside it. With a q of 0,
// it is one that the browser refuses.
type wish struct {
	tag string
	q   float64
}

// names reports whether a wish is about a language, and not only as one of all others.
func (w wish) names(offered string) bool {
	return w.tag != "*" && (offeredFor(w.tag, []string{offered}) != "" || strings.HasPrefix(strings.ToLower(offered), w.tag+"-"))
}

func wishesOf(header string) (wishes []wish) {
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
		if w.tag != "" {
			wishes = append(wishes, w)
		}
	}
	return wishes
}

// accepted returns which of the languages that are offered the header Accept-Language wants most, or "" if it wants none of
// them. The order counts only between languages with the same q. One that is refused is not chosen by way of another wish either.
func accepted(header string, offered []string) string {
	wishes := wishesOf(header)
	offered = slices.DeleteFunc(slices.Clone(offered), func(one string) bool {
		return slices.ContainsFunc(wishes, func(w wish) bool { return w.q == 0 && strings.EqualFold(w.tag, one) })
	})
	slices.SortStableFunc(wishes, func(a, b wish) int { return cmp.Compare(b.q, a.q) })
	for _, w := range wishes {
		switch {
		case w.q == 0:
		case w.tag == "*":
			for _, one := range offered {
				if !slices.ContainsFunc(wishes, func(w wish) bool { return w.names(one) }) {
					return one
				}
			}
		default:
			if tag := offeredFor(w.tag, offered); tag != "" {
				return tag
			}
		}
	}
	return ""
}

// countryOf returns the country of a tag, AO of pt-AO and of pt-Latn-AO-ao1990, or "". It stands behind the language and the
// script, and before everything else.
func countryOf(tag string) string {
	parts := strings.Split(tag, "-")[1:]
	if len(parts) > 0 && len(parts[0]) == 4 {
		parts = parts[1:]
	}
	if len(parts) == 0 || len(parts[0]) != 2 {
		return ""
	}
	return strings.ToUpper(parts[0])
}

// offeredFor returns the language for a tag of a browser: pl for pl-PL, zh-Hant for zh-TW, and if there is nothing nearer,
// pt-BR for pt. Portuguese is written as in Portugal everywhere but in Brazil, so pt-AO gets pt-PT.
func offeredFor(tag string, offered []string) string {
	if language, _, _ := strings.Cut(tag, "-"); language == "nn" && !slices.Contains(offered, "nn") {
		tag = "nb" // which whoever writes the other Norwegian reads as well
	}
	tag = texts.UsualTag(tag)
	for near := tag; near != ""; near = near[:max(strings.LastIndex(near, "-"), 0)] {
		if i := slices.IndexFunc(offered, func(one string) bool { return strings.EqualFold(one, near) }); i >= 0 {
			return offered[i]
		}
	}
	language, _, _ := strings.Cut(tag, "-")
	if country := countryOf(tag); language == "pt" && country != "" && country != "BR" && slices.Contains(offered, "pt-PT") {
		return "pt-PT"
	}
	if language == "zh" {
		return "" // whoever reads one of the two scripts may not read the other
	}
	if i := slices.IndexFunc(offered, func(one string) bool { return strings.HasPrefix(strings.ToLower(one), language+"-") }); i >= 0 {
		return offered[i]
	}
	return ""
}
