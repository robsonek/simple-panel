package web

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/docs"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	contentSecurityPolicy = "default-src 'self'; img-src 'self' data:; object-src 'none'; frame-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

	maxBody = 64 << 10 // bytes in a request, unless its route has largeForm

	// strangerBody is the same for a request without a session. The largest form is that of a setup link, with a password of 1024 bytes
	// twice, each byte written as three. What a passkey has signed takes up to 5 KiB.
	strangerBody = 8 << 10

	// formTime is how long the browser has to send a form with a session.
	formTime = time.Minute
)

// visit is what is known about a request besides the request itself.
type visit struct {
	addr    netip.Addr
	session *auth.Session // nil on public routes and before the check
	again   bool          // the page of loadAgain has asked for this
	spoken  *spoken       // see languageOf, nil until speak has found it

	// The answer of the agent about all sites, which several parts of a page need.
	checking   sync.Once
	checked    api.SiteCheck
	checkError error

	notTakenOver map[ident.Domain]error // why, see importSites

	// takesOver: the question about a new site says that it takes over one that the server may have.
	takesOver bool
	// network are the exceptions of a site that is taken over, as the question names them.
	network api.NetworkSpec

	asked bool // what the settings open on the server, see opensOnServer
	// bringsNetwork: the question says what the job opens in the network, also of a site that is off, see networkOpens.
	bringsNetwork bool
	question      texts.Text // what somebody has confirmed, or nil if he was asked nothing, see confirms

	naming    *renaming    // what the form for another name does, see renamedSite
	needsCode bool         // although the route only asks, see networkChange.Opens and askedAbout
	firewall  *firewallJob // what an answer about the firewall does, or nil if nobody was asked
}

type visitKey struct{}

// confirms reports whether somebody has confirmed what a request does, by the question that belongs to it now, or nil if there
// is nothing to ask. The server can have changed since prepare has looked at it, and an answer is only for what it was about.
func (v *visit) confirms(question texts.Text) bool {
	return question == nil || v.question != nil && saysTheSame(question, v.question)
}

func visitOf(r *http.Request) *visit { return r.Context().Value(visitKey{}).(*visit) }

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Robots-Tag", "noindex, nofollow") // a search engine can get to the sign-in
	// Confirmation pages use the previous path. A setup link contains a token,
	// so omit its path even on requests for the panel's own styles and scripts.
	if strings.HasPrefix(r.URL.Path, "/setup/") {
		header.Set("Referrer-Policy", "strict-origin")
	} else {
		header.Set("Referrer-Policy", "same-origin")
	}
	header.Set("Cache-Control", "no-store") // static files replace it, and the next one
	header.Set("Vary", "Accept-Language, Cookie")

	addr, err := clientAddr(r)
	if err == nil && throughNginx(r) && s.refuseFromHere(w, r, addr) {
		return
	}
	again := navigates(r) && askedAgain(w, r)
	r = r.WithContext(context.WithValue(r.Context(), visitKey{}, &visit{addr: addr, again: again}))
	defer func() {
		switch v := recover(); v {
		case nil:
		case http.ErrAbortHandler:
			panic(v)
		default:
			s.fail(w, r, fmt.Errorf("panic: %v\n%s", v, debug.Stack()))
		}
	}()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.handler.ServeHTTP(w, r)
}

// throughNginx reports whether a request came over the Unix socket, to which only nginx can connect.
func throughNginx(r *http.Request) bool {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return local != nil && local.Network() == "unix"
}

// clientAddr returns the address of the client. Everybody who can open a TCP
// connection can also send any header, so X-Real-IP counts only on a Unix
// socket, where the peer has no address of its own.
func clientAddr(r *http.Request) (netip.Addr, error) {
	var addr netip.Addr
	if throughNginx(r) {
		values := r.Header.Values("X-Real-IP")
		if len(values) != 1 {
			return addr, fmt.Errorf("%d X-Real-IP headers, the reverse proxy must set exactly one", len(values))
		}
		var err error
		if addr, err = netip.ParseAddr(values[0]); err != nil {
			return addr, fmt.Errorf("X-Real-IP from the reverse proxy: %w", err)
		}
	} else {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return addr, fmt.Errorf("address of the client: %w", err)
		}
		addr = peer.Addr()
	}
	return addr.Unmap().WithZone(""), nil
}

// statusError is an error that the user caused and may read.
type statusError struct {
	status  int
	message texts.Text
}

func (e *statusError) Error() string { return texts.InEnglish(e.message) }

// fail answers a request with an error page. Only a statusError shows its text;
// the details of an unexpected error go to the log.
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if visitOf(r).spoken == nil {
		s.speak(r) // it has not come as far as to its handler
	}
	var known *statusError
	var full *store.FullError
	more := "" // the address of a page about it
	switch {
	case errors.Is(err, auth.ErrNoSession):
		toLogin(w, r)
		return
	case errors.As(err, &known):
	case errors.Is(err, store.ErrNotFound):
		known = &statusError{http.StatusNotFound, texts.Of("error.no_page")}
	case r.Context().Err() != nil:
		return // the client has left, which is also the likely reason of err
	case errors.As(err, &full):
		s.Log.Error("the disk is full", "route", r.Pattern, "error", err)
		text := texts.Of("error.disk_full")
		if full.Freed {
			text = texts.Of("error.disk_full_freed")
		}
		known = &statusError{http.StatusInsufficientStorage, text}
		more = "/docs/backups#the-disk-is-full"
		if visitOf(r).session == nil {
			more = docs.SiteDiskFull // that of the panel needs a session
		}
	default:
		// Not the path: that of a setup link is secret.
		s.Log.Error("request failed", "route", r.Pattern, "error", err)
		known = &statusError{http.StatusInternalServerError, texts.Of("error.failed")}
	}
	err = s.render(w, r, known.status, "error", errorTitle(known.status), errorPage{known.message, more})
	if err != nil {
		s.Log.Error("error page", "error", err)
		http.Error(w, known.Error(), known.status)
	}
}

// errorTitle says in short what the status of an error means for whoever sees it.
func errorTitle(status int) texts.Text {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return texts.Of("error.title_not_accepted")
	case http.StatusForbidden:
		return texts.Of("error.title_refused")
	case http.StatusNotFound:
		return texts.Of("error.title_not_found")
	case http.StatusConflict:
		return texts.Of("error.title_not_done")
	case http.StatusInternalServerError:
		return texts.Of("error.title_failed")
	case http.StatusServiceUnavailable:
		return texts.Of("error.title_not_now")
	case http.StatusInsufficientStorage:
		return texts.Of("error.title_disk_full")
	}
	return texts.Of("error.title_other")
}

// errorPage is the data of an error page. More is the address of a page about it, or "".
type errorPage struct {
	Text texts.Text
	More string
}

func toLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") != "" {
		// htmx would follow a redirect and put the login page into the fragment.
		w.Header().Set("HX-Redirect", "/login")
		return
	}
	if !loadAgain(w, r) {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
}

// againPage loads its own address once more. It is all that somebody without a session gets at any
// address, so it tells nothing about the panel. The link is for browsers that do not reload.
//
// The address must be there: without it, Chrome loads nothing if the one in its bar has a "#". What
// comes after that is lost, because no browser sends it.
const againPage = `<!doctype html>
<html lang="%s" dir="%s">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="0; url=%s">
<title>%s</title>
<p>%s</p>
<p><a href="">%s</a></p>
</html>
`

// loadAgain answers a request without a session that the browser has sent for something outside of
// the panel, and returns false if it is no such request. The cookie of the session is SameSite=Strict,
// so there may be a session nevertheless: the cookie is missing if somebody follows a link on another
// site, and in Safari also if he goes back to the panel from there. What the page then asks for comes
// from the panel, and has the cookie if there is one. It is not answered in this way again: a browser
// says that it comes from the panel, and if one does not, it still has againCookie.
func loadAgain(w http.ResponseWriter, r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	if r.Method != http.MethodGet || !navigates(r) || site == "" || site == "same-origin" || visitOf(r).again {
		return false
	}
	http.SetCookie(w, againMark(10))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	language := languageOf(r)
	say := func(text texts.Text) string {
		words, err := language.Plain(text)
		if err != nil {
			words = texts.InEnglish(text) // which says so if it cannot be written either
		}
		return html.EscapeString(words)
	}
	_, _ = fmt.Fprintf(w, againPage, language.Tag, language.Direction, html.EscapeString(r.URL.RequestURI()),
		say(texts.Of("layout.one_moment")), say(texts.Of("layout.loads_again")), say(texts.Of("layout.load_again"))) // whoever has left does not need it
	return true
}

// navigates reports whether a request is for a page and not for a part of one.
func navigates(r *http.Request) bool { return r.Header.Get("Sec-Fetch-Mode") == "navigate" }

// againCookie marks for some seconds that somebody has got againPage. It says nothing else.
const againCookie = "__Host-again"

func againMark(seconds int) *http.Cookie {
	return &http.Cookie{Name: againCookie, Value: "1", Path: "/", MaxAge: seconds, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// askedAgain reports whether a request has that cookie, which counts only once.
func askedAgain(w http.ResponseWriter, r *http.Request) bool {
	if _, err := r.Cookie(againCookie); err != nil {
		return false
	}
	http.SetCookie(w, againMark(-1))
	return true
}
