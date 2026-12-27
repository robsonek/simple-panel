package web

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/store"
)

const (
	codeField = "confirm_code" // the code that confirms an operation
	backField = "confirm_back" // where the user came from
	readField = "confirm_read" // which question the user has read, see questionID

	// confirmPasskeyField is what the browser has signed in place of a code. A script fills it in. It is
	// beginPasskey if the script asks what has to be signed, and askQuestion if it wants the page with the
	// question. Neither of these ever confirms or does anything, or counts as an attempt.
	confirmPasskeyField = "confirm_passkey"
	beginPasskey        = "begin"
	askQuestion         = "ask"

	// codeHint is beside every field for a code but that of the login.
	codeHint = "From your authenticator app, or one of your recovery codes. Each code works once, and a new one comes every 30 seconds."
)

// confirm checks and uses up the code of a request to a route that needs one, or the signature of a
// passkey in its place, and takes it out of the form. Unless the request is confirmed, it has
// answered with a page that asks for the code, or returns an error. For a route that only asks,
// whoever has read the question has confirmed it.
func (s *server) confirm(w http.ResponseWriter, r *http.Request, rt route) (confirmed bool, err error) {
	var description string
	if rt.prepare != nil {
		var ok bool
		if description, ok, err = rt.prepare(w, r); !ok || err != nil {
			return false, err
		}
	}
	code, signed := r.PostForm.Get(codeField), r.PostForm.Get(confirmPasskeyField)
	back := localPath(r.PostForm.Get(backField))
	asked, read := r.PostForm.Has(readField), r.PostForm.Get(readField)
	r.PostForm.Del(codeField)
	r.PostForm.Del(backField)
	r.PostForm.Del(readField)
	r.PostForm.Del(confirmPasskeyField)
	what := rt.destructive + rt.asks // a route has one of them
	onlyAsks := rt.asks != "" && !visitOf(r).needsCode
	toRead := signed == askQuestion
	needsNothing := rt.prepare != nil && description == ""
	switch {
	case (signed == beginPasskey || signed == askQuestion) && needsNothing:
		return false, &statusError{http.StatusConflict, "Something has changed, so this needs no confirmation any more. Go back to where you have come from, and do it once more."}
	case signed == beginPasskey && (onlyAsks || rt.askAgain == nil && read != questionID(description)):
		// Only what the user can see is signed: the question that he has read, or a form that says itself
		// what happens. So the script gets the question first, also one that takes no code any more.
		askBrowser(w, []byte(`{"ask":true}`))
		return false, nil
	case signed == beginPasskey:
		return false, s.beginConfirmation(w, r, what, description)
	case toRead:
		code, signed = "", ""
	case needsNothing:
		return true, nil // it needs no code this time
	}

	status, message := http.StatusOK, ""
	switch {
	case onlyAsks && asked && read == questionID(description) && !toRead:
		return true, nil
	case asked && read != questionID(description):
		status, message = http.StatusConflict, "What this does has changed since you have read it. Read it again, and then confirm it."
		if code != "" {
			message += " Your code was not used."
		}
	case onlyAsks:
	case signed == "" && code == "" && rt.askAgain != nil:
		status, message = http.StatusUnprocessableEntity, "Enter a new code to confirm this."
	case signed == "" && code == "":
	default:
		var confirmed bool
		if confirmed, status, message, err = s.checkConfirmation(r, what, description, code, signed); confirmed || err != nil {
			return confirmed, err
		}
	}
	if rt.askAgain != nil {
		return false, rt.askAgain(w, r, status, message)
	}
	if back == "" {
		if from, err := url.Parse(r.Referer()); err == nil && from.Host == r.Host {
			back = localPath(from.RequestURI())
		}
	}
	for _, name := range rt.unechoed {
		r.PostForm.Del(name)
	}
	options := ""
	if !onlyAsks {
		if options, err = s.passkeyOptions(r, what, description); err != nil {
			return false, err
		}
	}
	destroys := slices.ContainsFunc([]string{"Delete ", "Remove ", "Restore "}, func(verb string) bool { return strings.HasPrefix(rt.destructive, verb) })
	return false, s.render(w, r, status, "confirm", what,
		question{r.URL.RequestURI(), description, message, back, questionID(description), r.PostForm, !onlyAsks, destroys, options})
}

// question is the data of the page that asks for a code, or only whether somebody means it.
type question struct {
	Action, Description, CodeError, Back string

	Read      string
	Fields    url.Values
	NeedsCode bool   // or a passkey
	Destroys  bool   // something that cannot be had back
	Options   string // for the script: what a passkey has to sign, or ""
}

// passkeyOptions returns what a passkey has to sign for the question that is about to be shown. This way
// the browser is asked right after the click, which Safari demands, and not after prepare has asked the
// agent. The text is empty if the user has no passkey here, or if the script has to ask for it later.
func (s *server) passkeyOptions(r *http.Request, what, description string) (string, error) {
	for name, values := range r.PostForm {
		for _, text := range append([]string{name}, values...) {
			if !utf8.ValidString(text) || strings.Contains(text, "\x00") {
				return "", nil // the page has it in another way, so it comes back as something else
			}
		}
	}
	options, err := s.Auth.BeginPasskeyConfirmation(r.Context(), visitOf(r).session, placeOf(r), signedRequest(r, what, description))
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, auth.ErrPasskeysBusy) {
		return "", nil
	}
	return string(options), err
}

// checkConfirmation checks and uses up a code, or a signature if there is no code, and records a wrong
// one. A signature can be left in a form from the last time, and what somebody has typed counts more.
// status and message are the answer if it is not right.
func (s *server) checkConfirmation(r *http.Request, what, description, code, signed string) (confirmed bool, status int, message string, err error) {
	session := visitOf(r).session
	var result string
	var ok bool
	if code == "" {
		var name string
		if name, err = s.Auth.ConfirmWithPasskey(r.Context(), session, passkeyAnswer(r, what, description, signed)); err == nil {
			// Whoever finds a passkey that he does not know has to see what was done with it.
			s.audit(r, session.Login, "confirm", what, byPasskey(name))
		}
		status, message, result, ok = passkeyRefusal(r.Context(), err, "The panel does not accept this passkey here. Try it once more, or enter a code.")
	} else {
		err = s.Auth.Reauth(r.Context(), session, code)
		status, message, result, ok = refusal(r.Context(), err, "Wrong code. Each code works once, so wait for a new one if you have just used it.")
	}
	if err == nil {
		return true, 0, "", nil
	}
	if !ok {
		return false, 0, "", err
	}
	if result != "" {
		s.audit(r, session.Login, "confirm", what, result)
	}
	return false, status, message, nil
}

// beginConfirmation sends the script what the browser has to sign for this request.
func (s *server) beginConfirmation(w http.ResponseWriter, r *http.Request, what, description string) error {
	options, err := s.Auth.BeginPasskeyConfirmation(r.Context(), visitOf(r).session, placeOf(r), signedRequest(r, what, description))
	if errors.Is(err, auth.ErrPasskeysBusy) {
		return &statusError{http.StatusServiceUnavailable, sentence(err)}
	}
	if err != nil {
		return err
	}
	askBrowser(w, options)
	return nil
}

func passkeyAnswer(r *http.Request, what, description, signed string) auth.PasskeyAnswer {
	return auth.PasskeyAnswer{At: placeOf(r), Request: signedRequest(r, what, description), Answer: signed}
}

// signedRequest is all that a signature is for: the route and the address with what it is about, what the
// page says, and every field of the form, but for those of the confirmation itself. If any of it is
// another one when the signature comes, that is worth nothing.
func signedRequest(r *http.Request, what, description string) []string {
	form := make(url.Values, len(r.PostForm))
	for name, values := range r.PostForm {
		for _, value := range values {
			// A script reads line ends in another way than a form sends them.
			form.Add(name, lineEnds.Replace(value))
		}
	}
	return []string{r.Pattern, r.URL.RequestURI(), what, description, form.Encode()}
}

var lineEnds = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// questionPart is a paragraph of a question, or a list.
type questionPart struct {
	Text   string
	Points []questionPoint
}

type questionPoint struct{ Title, Text string }

// questionParts splits a question into its lines. Those that begin with "- " and a title are the
// points of a list: "- Stays: its settings."
func questionParts(description string) []questionPart {
	var parts []questionPart
	for line := range strings.FieldsFuncSeq(description, func(r rune) bool { return r == '\n' }) {
		point, isPoint := strings.CutPrefix(line, "- ")
		title, text, titled := strings.Cut(point, ": ")
		if !isPoint || !titled {
			parts = append(parts, questionPart{Text: line})
			continue
		}
		if len(parts) == 0 || parts[len(parts)-1].Points == nil {
			parts = append(parts, questionPart{})
		}
		last := &parts[len(parts)-1]
		last.Points = append(last.Points, questionPoint{title, text})
	}
	return parts
}

// questionID tells a question from any other one. The text itself can be too long to be sent
// back together with the form that it is about.
func questionID(description string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(description)))
}

// localPath returns path if it leads to this server, and "" otherwise.
func localPath(path string) string {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.Contains(path, `\`) {
		return ""
	}
	return path
}
