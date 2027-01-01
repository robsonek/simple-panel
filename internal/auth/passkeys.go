package auth

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/store"
)

// This is the only file that knows the library for WebAuthn, together with challenges.go.

var (
	// ErrPasskeyExpired means that nothing was checked: the browser has answered too late, twice, or
	// after a restart of the panel.
	ErrPasskeyExpired = errors.New("that took too long, or was sent twice. Try again")

	// ErrPasskeyCount means that the signature is right, but the passkey has counted back. Somebody may
	// have a copy of it.
	ErrPasskeyCount = errors.New("this passkey was refused, because it counts its signatures and has not counted up. Somebody may have a copy of it. Remove it on the page Account, and add another one")

	// ErrPasskeysBusy means that too many people confirm something at the same time.
	ErrPasskeysBusy = errors.New("too many passkeys are being used at the moment. Try again in five minutes, or use a code")

	// ErrPasskeyFormat means that the browser has sent something else than a new passkey for the panel.
	ErrPasskeyFormat = errors.New("the browser has not sent a passkey that the panel can use")

	// ErrPasskeyLabel means that a passkey cannot have the name.
	ErrPasskeyLabel = fmt.Errorf("the name must have 1 to %d characters, without control characters", maxPasskeyName)

	ErrPasskeyName     = store.ErrPasskeyName
	ErrTooManyPasskeys = store.ErrTooManyPasskeys
	ErrPasskeyKnown    = store.ErrPasskeyKnown
)

const (
	maxPasskeyName    = 40
	passkeyHandleSize = 32
)

// Place is where the browser has the panel open. The zero Place is one where no passkey works.
type Place struct {
	domain string
	origin string // with the port, as the browser signs it
}

// PlaceOf returns the Place for the Host of a request, which the reverse proxy has checked. Passkeys
// belong to a domain, so there is none for an address, and none for "localhost". The rest is always
// "https", because browsers have passkeys nowhere else.
func PlaceOf(host string) Place {
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		name, port = host, ""
	}
	if _, err := netip.ParseAddr(strings.Trim(name, "[]")); err == nil {
		return Place{}
	}
	domain, err := ident.ParseDomain(name)
	if err != nil {
		return Place{}
	}
	p := Place{domain: domain.String(), origin: "https://" + domain.String()}
	if port != "" && port != "443" {
		p.origin += ":" + port
	}
	return p
}

// Domain returns the domain, or "" if no passkey works here.
func (p Place) Domain() string { return p.domain }

// relyingParty is the panel as WebAuthn sees it. A page at a name below the domain, or at another port,
// can ask the browser for a signature for the same domain. The browser then writes the address of that
// page into it, so the origin has to be compared as a whole. Where no passkey works there is no origin
// to compare with, and the error is store.ErrNotFound.
func (p Place) relyingParty() (*webauthn.WebAuthn, error) {
	if p.domain == "" || p.origin == "" {
		return nil, fmt.Errorf("a place for passkeys: %w", store.ErrNotFound)
	}
	return webauthn.New(&webauthn.Config{
		RPID: p.domain, RPDisplayName: "SimplePanel", RPOrigins: []string{p.origin},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementRequired, RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification: protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Timeout: challengeLife},
			Registration: webauthn.TimeoutConfig{Timeout: creationLife},
		},
	})
}

// passkeyParameters are the algorithms that authenticators have. Each has to be one that is safe.
var passkeyParameters = []protocol.CredentialParameter{
	{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgES256},
	{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgEdDSA},
	{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgRS256}, // Windows
}

// passkeyUser is an account as the library wants it.
type passkeyUser struct {
	handle   []byte
	login    string
	passkeys []store.Passkey
}

func (u passkeyUser) WebAuthnID() []byte          { return u.handle }
func (u passkeyUser) WebAuthnName() string        { return u.login }
func (u passkeyUser) WebAuthnDisplayName() string { return u.login }

func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential {
	list := make([]webauthn.Credential, 0, len(u.passkeys))
	for _, p := range u.passkeys {
		c := webauthn.Credential{
			ID: p.CredentialID, PublicKey: p.PublicKey,
			Flags:         webauthn.CredentialFlags{UserPresent: true, UserVerified: true, BackupEligible: p.BackupEligible, BackupState: p.BackedUp},
			Authenticator: webauthn.Authenticator{SignCount: p.SignCount},
		}
		for _, t := range p.Transports {
			c.Transport = append(c.Transport, protocol.AuthenticatorTransport(t))
		}
		list = append(list, c)
	}
	return list
}

// Passkeys returns those of the user of the session, in the order in which they were added.
func (s *Service) Passkeys(ctx context.Context, session *Session) ([]store.Passkey, error) {
	return s.store.Passkeys(ctx, session.UserID)
}

// passkeysAt returns the passkeys of an account that work at a place, and its handle.
func (s *Service) passkeysAt(ctx context.Context, u store.User, at Place) (passkeyUser, error) {
	handle, err := s.store.PasskeyHandle(ctx, u.ID)
	if err != nil {
		return passkeyUser{}, err
	}
	list, err := s.store.Passkeys(ctx, u.ID)
	if err != nil {
		return passkeyUser{}, err
	}
	list = slices.DeleteFunc(list, func(p store.Passkey) bool { return p.Domain != at.domain })
	return passkeyUser{handle, u.Login, list}, nil
}

// PasskeysWork reports whether any account has a passkey for this place, and whether any has one for
// another place only.
func (s *Service) PasskeysWork(ctx context.Context, at Place) (here, elsewhere bool, err error) {
	domains, err := s.store.PasskeyDomains(ctx)
	if err != nil {
		return false, false, err
	}
	here = at.domain != "" && slices.Contains(domains, at.domain)
	return here, !here && len(domains) > 0, nil
}

// BeginPasskeyLogin returns what the browser needs to ask for a passkey of any account, as JSON. The
// error is store.ErrNotFound at a place where no passkey works.
func (s *Service) BeginPasskeyLogin(at Place) ([]byte, error) {
	rp, err := at.relyingParty()
	if err != nil {
		return nil, err
	}
	options, _, err := rp.BeginDiscoverableLogin(withChallenge(s.questions.ask(s.now())))
	if err != nil {
		return nil, err
	}
	return json.Marshal(options)
}

func withChallenge(question protocol.URLEncodedBase64) webauthn.LoginOption {
	return func(options *protocol.PublicKeyCredentialRequestOptions) error {
		options.Challenge = question
		return nil
	}
}

// ask keeps a challenge and returns the options for the browser that have it.
func (s *Service) ask(options any, c challenge) ([]byte, error) {
	if !s.challenges.add(c, s.now()) {
		return nil, ErrPasskeysBusy
	}
	return json.Marshal(options)
}

// PasskeyLogin checks what the browser has answered to BeginPasskeyLogin, for a request from addr, and
// returns the cookie of a new session and the name of the passkey. It stands for login, password and
// code: the authenticator has made sure who holds it. The account and the errors are those of Login, and in
// addition ErrPasskeyExpired and ErrPasskeyCount. There is no limit, because nobody can guess a signature.
func (s *Service) PasskeyLogin(ctx context.Context, at Place, answer string, addr netip.Addr) (cookie *http.Cookie, account, name string, err error) {
	rp, err := at.relyingParty()
	if err != nil {
		return nil, "", "", err
	}
	signed, err := readAnswer(answer)
	if err != nil {
		return nil, "", "", err
	}
	id := signed.Response.CollectedClientData.Challenge
	question, ok := s.questions.take(id, s.now())
	if !ok {
		return nil, "", "", ErrPasskeyExpired
	}
	defer func() {
		if !ok {
			s.questions.giveBack(id)
		}
	}()
	ok = false // until the signature has turned out to be right
	_, ceremony, err := rp.BeginDiscoverableLogin(withChallenge(question))
	if err != nil {
		return nil, "", "", err
	}
	u, handle, p, err := s.store.PasskeyByCredential(ctx, signed.RawID)
	known := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, "", "", err
	}
	if !known { // no line in the log: anybody can send these without end
		return nil, "", "", ErrInvalidCredentials
	}
	if p.Domain != at.domain {
		refused("no account has it for this domain")
		return nil, u.Login, p.Name, ErrInvalidCredentials
	}
	use, err := s.verify(ctx, rp, passkeyUser{handle, u.Login, []store.Passkey{p}}, challenge{purpose: forLogin, ceremony: *ceremony}, signed)
	if ok = !errors.Is(err, ErrInvalidCredentials); err != nil {
		return nil, u.Login, p.Name, err
	}
	cookie, err = s.startSession(ctx, u, store.Code{Passkey: &use})
	if err != nil {
		return nil, u.Login, p.Name, err
	}
	s.limiter.reset(u.Login, addr)
	return cookie, u.Login, p.Name, nil
}

// readAnswer reads what an authenticator has signed.
func readAnswer(answer string) (*protocol.ParsedCredentialAssertionData, error) {
	signed, err := protocol.ParseCredentialRequestResponseBytes([]byte(answer))
	if err != nil {
		slog.Debug("a signature of a passkey cannot be read", "reason", err) // anybody can send that
		return nil, ErrPasskeyExpired                                        // without a challenge, nothing can be guessed
	}
	return signed, nil
}

// answered reads what an authenticator has signed for a session and uses up its challenge.
func (s *Service) answered(answer string, p purpose, owner string) (*protocol.ParsedCredentialAssertionData, challenge, error) {
	signed, err := readAnswer(answer)
	if err != nil {
		return nil, challenge{}, err
	}
	c, ok := s.challenges.take(signed.Response.CollectedClientData.Challenge, p, owner, s.now())
	if !ok {
		return nil, challenge{}, ErrPasskeyExpired
	}
	return signed, c, nil
}

// verify checks a signature of one of the passkeys of u.
func (s *Service) verify(ctx context.Context, rp *webauthn.WebAuthn, u passkeyUser, c challenge, signed *protocol.ParsedCredentialAssertionData) (store.PasskeyUse, error) {
	var credential *webauthn.Credential
	var err error
	if c.purpose == forLogin {
		// This way, the answer has to name the account as well.
		find := func(_, handle []byte) (webauthn.User, error) {
			if len(u.handle) == 0 || !bytes.Equal(handle, u.handle) {
				return nil, errors.New("it belongs to another account")
			}
			return u, nil
		}
		_, credential, err = rp.ValidatePasskeyLogin(find, c.ceremony, signed)
	} else {
		credential, err = rp.ValidateLogin(u, c.ceremony, signed)
	}
	if err != nil {
		refused(err.Error())
		return store.PasskeyUse{}, ErrInvalidCredentials
	}
	i := slices.IndexFunc(u.passkeys, func(p store.Passkey) bool { return bytes.Equal(p.CredentialID, credential.ID) })
	if i < 0 {
		return store.PasskeyUse{}, ErrInvalidCredentials
	}
	if credential.Authenticator.CloneWarning {
		if err := s.store.MarkPasskeyCopied(ctx, u.passkeys[i].ID, s.now()); err != nil {
			slog.Error("it cannot be stored that there may be a copy of a passkey", "error", err)
		}
		return store.PasskeyUse{}, ErrPasskeyCount
	}
	return store.PasskeyUse{
		ID: u.passkeys[i].ID, SignCount: credential.Authenticator.SignCount, BackedUp: credential.Flags.BackupState, At: s.now(),
	}, nil
}

// refused says in the log why, which nobody else can find out. The answers of the panel do not say it.
func refused(why string) { slog.Info("a passkey was refused", "reason", why) }

// sessionOwner is the owner of the challenges of a session, and of its failures in confirms.
func sessionOwner(hash []byte) string { return "session " + hex.EncodeToString(hash) }

// PasskeyLabel returns the name for a passkey as it is stored, or ErrPasskeyLabel.
func PasskeyLabel(typed string) (string, error) {
	name := strings.Join(strings.Fields(typed), " ")
	bad := func(r rune) bool { return !unicode.IsPrint(r) }
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxPasskeyName || strings.ContainsFunc(name, bad) {
		return "", ErrPasskeyLabel
	}
	return name, nil
}

// CheckNewPasskey says whether the user of the session can have another passkey with this name at this
// place. The errors are ErrPasskeyLabel, ErrPasskeyName and ErrTooManyPasskeys.
func (s *Service) CheckNewPasskey(ctx context.Context, session *Session, at Place, name string) error {
	if label, err := PasskeyLabel(name); err != nil {
		return err
	} else if label != name {
		return ErrPasskeyLabel
	}
	return plain(s.store.CheckNewPasskey(ctx, session.UserID, at.domain, name))
}

// plain returns an error for the user without what the store has put before it.
func plain(err error) error {
	for _, known := range []error{ErrPasskeyName, ErrTooManyPasskeys, ErrPasskeyKnown} {
		if errors.Is(err, known) {
			return known
		}
	}
	return err
}

// BeginPasskeyCreation returns what the browser needs to make a new passkey with this name for the user
// of the session, as JSON. That is a way in that stays, so it takes the present password and a code, as
// ChangePassword does, and uses the code up. There is no way to do it with another passkey: whoever sits
// at a computer that was left open could otherwise put one of his own on his phone. What the browser
// answers only counts for this session.
//
// The errors are those of CheckNewPasskey and ErrPasskeysBusy, which come before the code is used up,
// those of Reauth, and store.ErrNotFound as in BeginPasskeyLogin.
func (s *Service) BeginPasskeyCreation(ctx context.Context, session *Session, at Place, name, password, code string) ([]byte, error) {
	rp, err := at.relyingParty()
	if err != nil {
		return nil, err
	}
	if err := s.CheckNewPasskey(ctx, session, at, name); err != nil {
		return nil, err
	}
	live, err := s.liveSession(ctx, session.tokenHash)
	if err != nil {
		return nil, err
	}
	owner := sessionOwner(session.tokenHash)
	place := s.challenges.reserve(owner, s.now())
	if place == nil {
		return nil, ErrPasskeysBusy // before a code is used up for nothing
	}
	defer s.challenges.release(place)
	if len(password) > maxPassword {
		return nil, ErrInvalidCredentials
	}
	c, err := s.confirm(ctx, live, &password, code)
	if err != nil {
		return nil, err
	}
	if err := s.store.UseCode(ctx, live.User, c); err != nil {
		return nil, invalidIfStale(err)
	}
	s.confirms.reset(owner)
	u, err := s.passkeysAt(ctx, live.User, at)
	if err != nil {
		return nil, err
	}
	if u.handle == nil {
		next := make([]byte, passkeyHandleSize)
		if _, err := io.ReadFull(s.random, next); err != nil {
			return nil, err
		}
		if u.handle, err = s.store.MakePasskeyHandle(ctx, live.User.ID, next); err != nil {
			return nil, err
		}
	}
	var present []protocol.CredentialDescriptor // of which the authenticator makes no second one
	for _, c := range u.WebAuthnCredentials() {
		present = append(present, c.Descriptor())
	}
	options, ceremony, err := rp.BeginRegistration(u, webauthn.WithCredentialParameters(passkeyParameters), webauthn.WithExclusions(present))
	if err != nil {
		return nil, err
	}
	question, err := json.Marshal(options)
	if err != nil {
		return nil, err
	}
	s.challenges.settle(place, challenge{purpose: forCreation, owner: owner, ceremony: *ceremony, name: name}, s.now())
	return question, nil
}

// CreatePasskey stores the passkey that the browser has made after BeginPasskeyCreation, and records
// that for a request from addr. It returns the name, also of one that was asked for and is refused.
//
// A browser can send the same answer again by itself if the connection ends; that is a success as
// well once the passkey is stored. The errors are ErrPasskeyExpired, ErrPasskeyFormat,
// ErrPasskeyKnown, those of CheckNewPasskey, and ErrNoSession.
func (s *Service) CreatePasskey(ctx context.Context, session *Session, at Place, answer string, addr netip.Addr) (name string, err error) {
	rp, err := at.relyingParty()
	if err != nil {
		return "", err
	}
	live, err := s.liveSession(ctx, session.tokenHash)
	if err != nil {
		return "", err
	}
	made, err := protocol.ParseCredentialCreationResponseBytes([]byte(answer))
	if err != nil {
		slog.Debug("a passkey cannot be read", "reason", err)
		return "", ErrPasskeyFormat
	}
	s.creating.Lock() // so that the second one of two sees what the first one has stored
	defer s.creating.Unlock()
	c, ok := s.challenges.take(made.Response.CollectedClientData.Challenge, forCreation, sessionOwner(session.tokenHash), s.now())
	if !ok {
		return s.createdBefore(ctx, live.User, at, made.RawID)
	}
	credential, err := newCredential(rp, passkeyUser{handle: c.ceremony.UserID, login: live.User.Login}, c, made)
	if err != nil {
		refused(err.Error())
		return c.name, ErrPasskeyFormat
	}
	p := store.Passkey{
		Name: c.name, Domain: at.domain, CredentialID: credential.ID, PublicKey: credential.PublicKey,
		SignCount: credential.Authenticator.SignCount, BackupEligible: credential.Flags.BackupEligible, BackedUp: credential.Flags.BackupState,
		Transports: knownTransports(credential.Transport), CreatedAt: s.now(),
	}
	err = s.store.AddPasskey(ctx, live.User.ID, session.tokenHash, c.ceremony.UserID, p,
		store.AuditEntry{At: s.now(), Actor: live.User.Login, Action: "passkey.add", Target: c.name, Addr: addr.String(), Result: "ok"})
	if errors.Is(err, store.ErrStale) {
		return "", ErrPasskeyExpired
	}
	return c.name, plain(err)
}

// createdBefore returns the name of a passkey that the user has already, or ErrPasskeyExpired.
func (s *Service) createdBefore(ctx context.Context, u store.User, at Place, credentialID []byte) (string, error) {
	owner, _, p, err := s.store.PasskeyByCredential(ctx, credentialID)
	if errors.Is(err, store.ErrNotFound) || err == nil && (owner.ID != u.ID || p.Domain != at.domain) {
		return "", ErrPasskeyExpired
	}
	return p.Name, err
}

// newCredential checks a new passkey. The panel does not ask who has built the authenticator. A browser
// may say it nevertheless if the passkey itself has signed that ("packed" without a certificate). All
// other kinds of statements are refused before the code that reads them, which is long and different
// for each maker.
func newCredential(rp *webauthn.WebAuthn, u passkeyUser, c challenge, made *protocol.ParsedCredentialCreationData) (*webauthn.Credential, error) {
	statement := made.Response.AttestationObject
	switch protocol.AttestationFormat(statement.Format) {
	case protocol.AttestationFormatNone:
	case protocol.AttestationFormatPacked:
		if _, certificate := statement.AttStatement["x5c"]; certificate {
			return nil, errors.New("it has a certificate of its maker, which was not asked for")
		}
	default:
		return nil, errors.New("it has a statement of its maker, which was not asked for")
	}
	return rp.CreateCredential(u, c.ceremony, made)
}

// knownTransports leaves out what this version does not know: the browser gets them back.
func knownTransports(said []protocol.AuthenticatorTransport) []string {
	var known []string
	for _, t := range []protocol.AuthenticatorTransport{protocol.Internal, protocol.Hybrid, protocol.USB, protocol.NFC, protocol.BLE, protocol.SmartCard} {
		if slices.Contains(said, t) {
			known = append(known, string(t))
		}
	}
	return known
}

// RemovePasskey removes a passkey of the user of the session, ends the other sessions that were opened
// with it, and records that for a request from addr.
// The error is store.ErrNotFound if he has no such passkey.
func (s *Service) RemovePasskey(ctx context.Context, session *Session, p store.Passkey, addr netip.Addr) error {
	return s.store.RemovePasskey(ctx, session.UserID, p.ID, session.tokenHash,
		store.AuditEntry{At: s.now(), Actor: session.Login, Action: "passkey.remove", Target: p.Name, Addr: addr.String(), Result: "ok"})
}

// BeginPasskeyConfirmation returns what the browser needs to have a request confirmed with a passkey of
// the user of the session, as JSON. request is all that counts of it: what it does, to what, with which
// form, and what the user has read. The signature is worth nothing for any other one. The error is
// store.ErrNotFound if he has no passkey that works here.
func (s *Service) BeginPasskeyConfirmation(ctx context.Context, session *Session, at Place, request []string) ([]byte, error) {
	live, err := s.liveSession(ctx, session.tokenHash)
	if err != nil {
		return nil, err
	}
	u, err := s.passkeysAt(ctx, live.User, at)
	if err != nil {
		return nil, err
	}
	if len(u.passkeys) == 0 {
		return nil, fmt.Errorf("passkeys for this domain: %w", store.ErrNotFound)
	}
	rp, err := at.relyingParty()
	if err != nil {
		return nil, err
	}
	options, ceremony, err := rp.BeginLogin(u)
	if err != nil {
		return nil, err
	}
	return s.ask(options, challenge{
		purpose: forConfirmation, owner: sessionOwner(session.tokenHash), ceremony: *ceremony,
		about: requestHash(ceremony.Challenge, request),
	})
}

// PasskeyAnswer is what the browser has answered to BeginPasskeyConfirmation.
type PasskeyAnswer struct {
	At      Place
	Request []string // that is to be done now, which has to be the same as then
	Answer  string
}

// ConfirmWithPasskey is Reauth with a passkey in place of a code. The limits and errors are those of
// Reauth, and in addition ErrPasskeyExpired and ErrPasskeyCount. It returns the name of the passkey for
// the audit log.
func (s *Service) ConfirmWithPasskey(ctx context.Context, session *Session, a PasskeyAnswer) (name string, err error) {
	live, err := s.liveSession(ctx, session.tokenHash)
	if err != nil {
		return "", err
	}
	c, name, err := s.confirmPasskey(ctx, live, nil, a)
	if err != nil {
		return "", err
	}
	if err := s.store.UseCode(ctx, live.User, c); err != nil {
		return "", invalidIfStale(err)
	}
	s.confirms.reset(sessionOwner(live.TokenHash))
	return name, nil
}

// confirmPasskey is confirm with a passkey in place of a code, and returns the name of that.
func (s *Service) confirmPasskey(ctx context.Context, live store.Session, password *string, a PasskeyAnswer) (store.Code, string, error) {
	rp, err := a.At.relyingParty()
	if err != nil {
		return store.Code{}, "", err
	}
	owner := sessionOwner(live.TokenHash)
	signed, c, err := s.answered(a.Answer, forConfirmation, owner)
	if err != nil {
		return store.Code{}, "", err
	}
	if !s.confirms.take(owner, s.now()) {
		return store.Code{}, "", ErrTooManyAttempts
	}
	if requestHash(c.ceremony.Challenge, a.Request) != c.about {
		refused("the request is another one than the one that was confirmed")
		return store.Code{}, "", ErrInvalidCredentials
	}
	u, err := s.passkeysAt(ctx, live.User, a.At)
	if err != nil {
		s.confirms.refund(owner)
		return store.Code{}, "", err
	}
	use, err := s.verify(ctx, rp, u, c, signed)
	if err != nil {
		return store.Code{}, "", err
	}
	if password != nil {
		if ok, err := verifyPassword(ctx, live.User.PasswordHash, *password); err != nil {
			s.confirms.refund(owner)
			return store.Code{}, "", err
		} else if !ok {
			return store.Code{}, "", ErrInvalidCredentials
		}
	}
	i := slices.IndexFunc(u.passkeys, func(p store.Passkey) bool { return p.ID == use.ID }) // it is one of these
	return store.Code{Passkey: &use}, u.passkeys[i].Name, nil
}
