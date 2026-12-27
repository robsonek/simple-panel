package notify

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/status"
)

const (
	connectLimit = 15 * time.Second
	sendLimit    = time.Minute
	mostReason   = 300

	// mostAnswers is what a mail server can say altogether, the certificates included. net/smtp takes a line as long as
	// it comes, and anybody on the way can send one before there is encryption.
	mostAnswers = 256 << 10
)

var errTooMuch = errors.New("it answers with more than any mail server has to say")

// limitedConn reads so many bytes and no more.
type limitedConn struct {
	net.Conn
	left int
}

func (c *limitedConn) Read(to []byte) (int, error) {
	if c.left <= 0 {
		return 0, errTooMuch
	}
	n, err := c.Conn.Read(to[:min(len(to), c.left)])
	c.left -= n
	return n, err
}

// server is how a mail server is reached.
type server struct {
	Settings
	name  string         // of this computer
	roots *x509.CertPool // nil for those of the system
	dial  func(ctx context.Context, network, address string) (net.Conn, error)
}

func (s Settings) server(name string) server {
	return server{Settings: s, name: name, dial: (&net.Dialer{Timeout: connectLimit}).DialContext}
}

// send gives the server a mail. An error says in plain words what is wrong, and never has the password in it.
func (s server) send(ctx context.Context, text []byte) error {
	return s.talk(ctx, func(c *smtp.Client) error {
		for _, step := range []struct {
			refused string
			do      func() error
		}{
			{"does not take mails from " + s.From.String(), func() error { return c.Mail(s.From.String()) }},
			{"does not take mails to " + s.To.String(), func() error { return c.Rcpt(s.To.String()) }},
			{"does not take the mail", func() error {
				w, err := c.Data()
				if err != nil {
					return err
				}
				if _, err := w.Write(text); err != nil {
					return err
				}
				return w.Close()
			}},
		} {
			if err := step.do(); err != nil {
				return s.said(step.refused, err)
			}
		}
		return nil
	})
}

// login only sees whether the server lets the user in.
func (s server) login(ctx context.Context) error {
	return s.talk(ctx, func(*smtp.Client) error { return nil })
}

// talk connects, begins encryption and logs in. Without encryption with a certificate that is right, it says nothing
// but the name of this computer.
func (s server) talk(ctx context.Context, then func(*smtp.Client) error) error {
	ctx, cancel := context.WithTimeout(ctx, sendLimit)
	defer cancel()
	conn, err := s.dial(ctx, "tcp", net.JoinHostPort(s.Host.String(), strconv.Itoa(s.Port)))
	if err != nil {
		return s.said("cannot be reached", err)
	}
	conn = &limitedConn{conn, mostAnswers}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return s.said("cannot be reached", err)
	}
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	secure := &tls.Config{ServerName: s.Host.String(), RootCAs: s.roots, MinVersion: tls.VersionTLS12}
	if s.Port == implicitTLS {
		over := tls.Client(conn, secure)
		if err := over.HandshakeContext(ctx); err != nil {
			return s.said("does not offer an encryption that can be trusted", err)
		}
		conn = over
	}
	c, err := smtp.NewClient(conn, s.Host.String())
	if err != nil {
		return s.said("does not answer as a mail server", err)
	}
	if err := c.Hello(helloName(s.name)); err != nil {
		return s.said("does not answer as a mail server", err)
	}
	if s.Port != implicitTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fmt.Errorf("the mail server %s offers no encryption (STARTTLS) at this port, so nothing was sent. Many offer it at port 465 or 587", s.Server())
		}
		if err := c.StartTLS(secure); err != nil {
			return s.said("does not offer an encryption that can be trusted", err)
		}
	}
	if err := s.logIn(c); err != nil {
		return err
	}
	if err := then(c); err != nil {
		return err
	}
	_ = c.Quit() // it has taken what it was given, and says so before this
	return nil
}

func (s server) logIn(c *smtp.Client) error {
	if s.User == "" {
		return nil
	}
	_, ways := c.Extension("AUTH")
	var auth smtp.Auth
	switch offered := strings.Fields(strings.ToUpper(ways)); {
	case slices.Contains(offered, "PLAIN"):
		auth = smtp.PlainAuth("", s.User, s.Password, s.Host.String())
	case slices.Contains(offered, "LOGIN"):
		auth = &loginAuth{user: s.User, password: s.Password}
	default:
		return fmt.Errorf("the mail server %s does not offer a login with a user and a password at this port", s.Server())
	}
	if err := c.Auth(auth); err != nil {
		// What it says to that can have the password in it, in any form. Its number is enough.
		if answer, ok := errors.AsType[*textproto.Error](err); ok {
			err = errors.New("it answers with " + strconv.Itoa(answer.Code))
		}
		return s.said("does not accept the user with this password", err)
	}
	return nil
}

// loginAuth is AUTH LOGIN, which some servers offer as the only one: they ask for the user, and then for the password.
type loginAuth struct {
	user, password string
	asked          int
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("the connection is not encrypted")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.asked++
	switch a.asked {
	case 1:
		return []byte(a.user), nil
	case 2:
		return []byte(a.password), nil
	}
	return nil, errors.New("the server asks for more than a user and a password")
}

// helloName is how this computer introduces itself. Some servers refuse one that is no name in the DNS.
func helloName(name string) string {
	if domain, err := ident.ParseDomain(name); err == nil {
		return domain.String()
	}
	return "localhost.localdomain"
}

// said is the error that the server does something, with the reason.
func (s server) said(what string, err error) error {
	reason := err.Error()
	var answer *textproto.Error
	var unknown x509.UnknownAuthorityError
	var name x509.HostnameError
	switch {
	case errors.As(err, &answer):
		reason = "it says: " + strconv.Itoa(answer.Code) + " " + answer.Msg
	case errors.As(err, &name):
		reason = "its certificate is for another name"
	case errors.As(err, &unknown):
		reason = "nobody whom this server trusts has signed its certificate"
	case errors.Is(err, errTooMuch):
		reason = errTooMuch.Error()
	case errors.Is(err, context.DeadlineExceeded), isTimeout(err):
		reason = "it did not answer in time"
	}
	return fmt.Errorf("the mail server %s %s: %s", s.Server(), what, s.withoutSecret(reason))
}

// padding is what can be left of base64.
var padding = regexp.MustCompile(`\*\*\*(\s*=)+`)

// inAnyLines finds a text whatever white space is in it.
func inAnyLines(text string) *regexp.Regexp {
	var parts []string
	for _, r := range text {
		if !unicode.IsSpace(r) {
			parts = append(parts, regexp.QuoteMeta(string(r)))
		}
	}
	return regexp.MustCompile(strings.Join(parts, `\s*`))
}

func isTimeout(err error) bool {
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

// withoutSecret takes the password out of what a server has answered, in each form in which it was sent, and makes one
// line of the rest.
func (s server) withoutSecret(text string) string {
	if s.Password != "" {
		encode := base64.RawStdEncoding.EncodeToString
		for _, form := range []string{encode([]byte("\x00" + s.User + "\x00" + s.Password)), encode([]byte(s.Password)), s.Password} {
			if strings.TrimSpace(form) != "" {
				text = inAnyLines(form).ReplaceAllString(text, "***")
			}
		}
		text = padding.ReplaceAllString(text, "***")
	}
	return Cut(status.Line(text), mostReason)
}
