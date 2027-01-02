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
	"github.com/robsonek/simple-panel/internal/web/texts"
)

const (
	codeField = "confirm_code" // the code that confirms an operation
	backField = "confirm_back" // where the user came from
	readField = "confirm_read" // which question the user has read, see questionID

	// languageField is the language of a form that takes a code or an answer, see answerAsAsked.
	languageField = "confirm_language"

	// confirmPasskeyField is what the browser has signed in place of a code. A script fills it in. It is
	// beginPasskey if the script asks what has to be signed, and askQuestion if it wants the page with the
	// question. Neither of these ever confirms or does anything, or counts as an attempt.
	confirmPasskeyField = "confirm_passkey"
	beginPasskey        = "begin"
	askQuestion         = "ask"
)

// actionTexts are the titles of the questions, which are also on their buttons, by the name of the action. That name is
// English in every language: it is what the audit log says, what a passkey signs, and what tells whether something is destroyed.
var actionTexts = map[string]texts.Text{
	"Add the SSH key":                           texts.Of("confirm.do_add_the_ssh_key"),
	"Add the cron job":                          texts.Of("confirm.do_add_the_cron_job"),
	"Add the extension":                         texts.Of("confirm.do_add_the_extension"),
	"Add the program":                           texts.Of("confirm.do_add_the_program"),
	"Allow this network":                        texts.Of("confirm.do_allow_this_network"),
	"Allow this port":                           texts.Of("confirm.do_allow_this_port"),
	"Apply Redis again":                         texts.Of("confirm.do_apply_redis_again"),
	"Apply all programs again":                  texts.Of("confirm.do_apply_all_programs_again"),
	"Apply the SSH keys again":                  texts.Of("confirm.do_apply_the_ssh_keys_again"),
	"Apply the cron jobs again":                 texts.Of("confirm.do_apply_the_cron_jobs_again"),
	"Apply the rules again":                     texts.Of("confirm.do_apply_the_rules_again"),
	"Apply the settings again":                  texts.Of("confirm.do_apply_the_settings_again"),
	"Bring the site back":                       texts.Of("confirm.do_bring_the_site_back"),
	"Change Redis":                              texts.Of("confirm.do_change_redis"),
	"Change direct access":                      texts.Of("confirm.do_change_direct_access"),
	"Change the access settings":                texts.Of("confirm.do_change_the_access_settings"),
	"Change the certificate":                    texts.Of("confirm.do_change_the_certificate"),
	"Change how browsers open the site":         texts.Of("confirm.do_change_how_browsers_open"),
	"Change the cron job":                       texts.Of("confirm.do_change_the_cron_job"),
	"Change the limits of PHP":                  texts.Of("confirm.do_change_the_limits_of_php"),
	"Change the name of the site":               texts.Of("confirm.do_change_the_name"),
	"Change the program":                        texts.Of("confirm.do_change_the_program"),
	"Change the schedule of the backups":        texts.Of("confirm.do_change_the_schedule_of_the_backups"),
	"Change the site":                           texts.Of("confirm.do_change_the_site"),
	"Change who reaches SSH":                    texts.Of("confirm.do_change_who_reaches_ssh"),
	"Change who reaches the port":               texts.Of("confirm.do_change_who_reaches_the_port"),
	"Close the port":                            texts.Of("confirm.do_close_the_port"),
	"Create the site":                           texts.Of("confirm.do_create_the_site"),
	"Create the site anew":                      texts.Of("confirm.do_create_the_site_anew"),
	"Delete the SSH key":                        texts.Of("confirm.do_delete_the_ssh_key"),
	"Delete the cron job":                       texts.Of("confirm.do_delete_the_cron_job"),
	"Delete the database":                       texts.Of("confirm.do_delete_the_database"),
	"Delete the program":                        texts.Of("confirm.do_delete_the_program"),
	"Delete the site":                           texts.Of("confirm.do_delete_the_site"),
	"Enable the cron job":                       texts.Of("confirm.do_enable_the_cron_job"),
	"Hide the warning":                          texts.Of("confirm.do_hide_the_warning"),
	"Install MariaDB":                           texts.Of("confirm.do_install_mariadb"),
	"Install PostgreSQL":                        texts.Of("confirm.do_install_postgresql"),
	"Open the port":                             texts.Of("confirm.do_open_the_port"),
	"Remove PHP":                                texts.Of("confirm.do_remove_php"),
	"Remove Redis":                              texts.Of("confirm.do_remove_redis"),
	"Remove the earlier name":                   texts.Of("confirm.do_remove_the_earlier_name"),
	"Remove the exception":                      texts.Of("confirm.do_remove_the_exception"),
	"Remove the extension":                      texts.Of("confirm.do_remove_the_extension"),
	"Remove the passkey":                        texts.Of("confirm.do_remove_the_passkey"),
	"Remove the password in front of the panel": texts.Of("confirm.do_remove_the_password_in_front_of_the_panel"),
	"Remove the password of the site":           texts.Of("confirm.do_remove_the_password_of_the_site"),
	"Restart the program":                       texts.Of("confirm.do_restart_the_program"),
	"Restart the server":                        texts.Of("confirm.do_restart_the_server"),
	"Restart the service":                       texts.Of("confirm.do_restart_the_service"),
	"Restore the site":                          texts.Of("confirm.do_restore_the_site"),
	"Run the cron job now":                      texts.Of("confirm.do_run_the_cron_job_now"),
	"Set a new password for direct access":      texts.Of("confirm.do_set_a_new_password_for_direct_access"),
	"Set a new password for the database":       texts.Of("confirm.do_set_a_new_password_for_the_database"),
	"Set the password in front of the panel":    texts.Of("confirm.do_set_the_password_in_front_of_the_panel"),
	"Set the password of the site":              texts.Of("confirm.do_set_the_password_of_the_site"),
	"Take over Redis":                           texts.Of("confirm.do_take_over_redis"),
	"Turn on direct access":                     texts.Of("confirm.do_turn_on_direct_access"),
	"Turn off automatic updates":                texts.Of("confirm.do_turn_off_automatic_updates"),
	"Upload a certificate":                      texts.Of("confirm.do_upload_a_certificate"),
}

// actionTitle returns the title for the name of an action.
func actionTitle(name string) texts.Text {
	if title, ok := actionTexts[name]; ok {
		return title
	}
	return texts.Verbatim(name) // TestEveryActionHasItsTitle finds a route that lacks one
}

// confirm checks and uses up the code of a request to a route that needs one, or the signature of a
// passkey in its place, and takes it out of the form. Unless the request is confirmed, it has
// answered with a page that asks for the code, or returns an error. For a route that only asks,
// whoever has read the question has confirmed it.
func (s *server) confirm(w http.ResponseWriter, r *http.Request, rt route) (confirmed bool, err error) {
	var words texts.Question // as the user reads them
	if rt.prepare != nil {
		question, ok, err := rt.prepare(w, r)
		if !ok || err != nil {
			return false, err
		}
		if words, err = languageOf(r).Question(question); err != nil {
			return false, err // nobody confirms a question that lacks a line
		}
		visitOf(r).question = question // below, no other one is ever confirmed
	}
	description := words.String() // this is what a code or a passkey confirms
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
		return false, &statusError{http.StatusConflict, texts.Of("confirm.needs_none")}
	case signed == beginPasskey && (onlyAsks || rt.askAgain == nil && read != questionID(languageOf(r), description)):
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

	status, message := http.StatusOK, texts.Text(nil)
	switch {
	case onlyAsks && asked && read == questionID(languageOf(r), description) && !toRead:
		return true, nil
	case asked && read != questionID(languageOf(r), description):
		status, message = http.StatusConflict, texts.Of("confirm.changed")
		if code != "" {
			message = texts.Of("confirm.changed_code_unused")
		}
		if i := strings.LastIndex(read, "-"); i > 0 && read[:i] != languageOf(r).Tag && s.offered(read[:i]) {
			message = texts.Of("confirm.other_language")
			if code != "" {
				message = texts.Of("confirm.other_language_code_unused")
			}
		}
	case onlyAsks:
	case signed == "" && code == "" && rt.askAgain != nil:
		status, message = http.StatusUnprocessableEntity, texts.Of("common.code_missing")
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
	return false, s.render(w, r, status, "confirm", actionTitle(what),
		question{r.URL.RequestURI(), words, message, back, questionID(languageOf(r), description), r.PostForm, !onlyAsks, destroys, options})
}

// question is the data of the page that asks for a code, or only whether somebody means it.
type question struct {
	Action    string
	Asked     texts.Question
	CodeError texts.Text
	Back      string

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
func (s *server) checkConfirmation(r *http.Request, what, description, code, signed string) (confirmed bool, status int, message texts.Text, err error) {
	session := visitOf(r).session
	var result string
	var ok bool
	if code == "" {
		var name string
		if name, err = s.Auth.ConfirmWithPasskey(r.Context(), session, passkeyAnswer(r, what, description, signed)); err == nil {
			// Whoever finds a passkey that he does not know has to see what was done with it.
			s.audit(r, session.Login, "confirm", what, byPasskey(name))
		}
		status, message, result, ok = passkeyRefusal(r.Context(), err, texts.Of("confirm.passkey_refused"))
	} else {
		err = s.Auth.Reauth(r.Context(), session, code)
		status, message, result, ok = refusal(r.Context(), err, texts.Of("confirm.wrong_code"))
	}
	if err == nil {
		return true, 0, nil, nil
	}
	if !ok {
		return false, 0, nil, err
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
		return &statusError{http.StatusServiceUnavailable, aboutAuth(err)}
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

// signedRequest is all that a signature is for: the route and the address with what it is about, the language of the page and what
// it says, and every field of the form, but for those of the confirmation itself. If any of it is
// another one when the signature comes, that is worth nothing.
func signedRequest(r *http.Request, what, description string) []string {
	form := make(url.Values, len(r.PostForm))
	for name, values := range r.PostForm {
		for _, value := range values {
			// A script reads line ends in another way than a form sends them.
			form.Add(name, lineEnds.Replace(value))
		}
	}
	return []string{r.Pattern, r.URL.RequestURI(), languageOf(r).Tag, what, description, form.Encode()}
}

var lineEnds = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// readID is questionID for a form that says itself what it does, or "" if that cannot be written: then nobody has read it.
func readID(r *http.Request, question texts.Text) string {
	asked, err := languageOf(r).Question(question)
	if err != nil || len(asked) == 0 {
		return ""
	}
	return questionID(languageOf(r), asked.String())
}

// questionPart is a paragraph of a question, or a list.
type questionPart struct {
	Line   texts.QuestionLine
	Points texts.Question
}

// questionParts puts the points of a question that follow each other into one list.
func questionParts(asked texts.Question) (parts []questionPart) {
	for _, line := range asked {
		if !line.Point {
			parts = append(parts, questionPart{Line: line})
			continue
		}
		if len(parts) == 0 || parts[len(parts)-1].Points == nil {
			parts = append(parts, questionPart{})
		}
		last := &parts[len(parts)-1]
		last.Points = append(last.Points, line)
	}
	return parts
}

// questionID tells a question from any other one. The text itself can be too long to be sent
// back together with the form that it is about. The same question in another language is another one, also if a translation
// lacks it: whoever confirms it has read the title and the button as well.
func questionID(language *texts.Language, description string) string {
	return fmt.Sprintf("%s-%x", language.Tag, sha256.Sum256([]byte(description)))
}

// localPath returns path if it leads to this server, and "" otherwise.
func localPath(path string) string {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.Contains(path, `\`) {
		return ""
	}
	return path
}
