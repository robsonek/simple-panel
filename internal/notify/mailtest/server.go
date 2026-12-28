// Package mailtest is a mail server for tests. It keeps what it gets, and nothing leaves the computer.
package mailtest

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"sync"
	"time"
)

// Server is a mail server. Its fields can be changed with Change while it runs.
type Server struct {
	How

	cert  tls.Certificate
	roots *x509.CertPool
	ca    []byte
	ln    net.Listener

	mu    sync.Mutex
	mails []Mail
	said  []string
}

// How is what a server does.
type How struct {
	Name           string // in its certificate
	Implicit       bool   // encrypted from the first byte, as at port 465
	NoSTARTTLS     bool
	Open           bool   // it takes mails without a login and without encryption, as one does from its own server
	Auth           string // what it offers, such as "PLAIN LOGIN"
	User, Password string
	Refuse         map[string]string // answers to the commands with these first words, such as "RCPT"
	Silent         bool              // it takes connections and says nothing
	CutOff         bool              // it takes a mail, and ends the connection without a word
	Endless        bool              // its greeting has no end
	EndlessAuth    bool              // the same for its answer to a login, which is encrypted
	MaxTLS         uint16            // the newest version of TLS that it knows, if not all
}

// Mail is one that the server has taken.
type Mail struct {
	From, To string
	Data     string
}

// Read returns the head and the text of a mail.
func (m Mail) Read() (mail.Header, string, error) {
	read, err := mail.ReadMessage(strings.NewReader(m.Data))
	if err != nil {
		return nil, "", err
	}
	text, err := io.ReadAll(quotedprintable.NewReader(read.Body))
	return read.Header, strings.ReplaceAll(string(text), "\r\n", "\n"), err
}

// Subject returns that of a mail as people read it, or what is wrong with it.
func (m Mail) Subject() string {
	head, _, err := m.Read()
	if err != nil {
		return err.Error()
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(head.Get("Subject"))
	if err != nil {
		return err.Error()
	}
	return subject
}

// Start listens at an address until Close.
func Start(address string, how How) (*Server, error) {
	s := &Server{How: how}
	if err := s.makeCertificate(); err != nil {
		return nil, err
	}
	return s, s.Open(address)
}

// Open listens again after Close, with the same certificate.
func (s *Server) Open(address string) error {
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	s.ln = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return nil
}

// Address is where it listens.
func (s *Server) Address() string { return s.ln.Addr().String() }

func (s *Server) Close() { _ = s.ln.Close() } // nobody listens any more, whatever it says

// Change changes what the server does from the next connection on.
func (s *Server) Change(change func(*How)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.How)
}

// Mails returns what has arrived so far.
func (s *Server) Mails() []Mail {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Mail(nil), s.mails...)
}

// Said returns all lines of the clients that came without encryption.
func (s *Server) Said() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.said...)
}

// Roots and CA are the authority that has signed the certificate.
func (s *Server) Roots() *x509.CertPool { return s.roots }
func (s *Server) CA() []byte            { return s.ca }

func (s *Server) makeCertificate() error {
	serial, from := big.NewInt(time.Now().UnixNano()), time.Now().Add(-time.Hour)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	ca := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "simple-panel test mail " + serial.String()}, NotBefore: from, NotAfter: from.AddDate(1, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caData, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: s.Name}, DNSNames: []string{s.Name}, NotBefore: from, NotAfter: from.AddDate(0, 3, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	data, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	s.cert = tls.Certificate{Certificate: [][]byte{data}, PrivateKey: key}
	s.ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caData})
	s.roots = x509.NewCertPool()
	s.roots.AppendCertsFromPEM(s.ca)
	return nil
}

func (s *Server) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }() // the client has left, or is to
	s.mu.Lock()
	how := s.How
	s.mu.Unlock()
	if how.Silent {
		_, _ = io.Copy(io.Discard, conn) // until the client gives up
		return
	}
	config, secure := &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS10, MaxVersion: how.MaxTLS}, how.Implicit
	endless := func(w io.Writer, begin string) {
		text := []byte(begin + strings.Repeat("a", 64<<10))
		for {
			if _, err := w.Write(text); err != nil {
				return
			}
			text = text[len(begin):]
			begin = ""
		}
	}
	if how.Endless {
		endless(conn, "220-")
		return
	}
	if secure {
		conn = tls.Server(conn, config)
	}
	in := bufio.NewReader(conn)
	say := func(format string, args ...any) { fmt.Fprintf(conn, format+"\r\n", args...) }
	read := func() (string, bool) {
		line, err := in.ReadString('\n')
		if err == nil && !secure {
			s.mu.Lock()
			s.said = append(s.said, strings.TrimSpace(line))
			s.mu.Unlock()
		}
		return strings.TrimRight(line, "\r\n"), err == nil
	}
	var got Mail
	in64 := func(text string) string {
		data, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return "not base64: " + text
		}
		return string(data)
	}
	loggedIn := how.User == ""
	say("220 %s ESMTP test", how.Name)
	for {
		line, ok := read()
		if !ok {
			return
		}
		verb, _, _ := strings.Cut(strings.ToUpper(line), " ")
		if answer := how.Refuse[verb]; answer != "" {
			say("%s", answer)
			continue
		}
		switch verb {
		case "EHLO":
			extra := ""
			if !secure && !how.NoSTARTTLS {
				extra = "250-STARTTLS\r\n"
			}
			if how.Auth != "" {
				extra += "250-AUTH " + how.Auth + "\r\n"
			}
			say("250-%s\r\n%s250 8BITMIME", how.Name, extra)
		case "STARTTLS":
			say("220 go on")
			conn, secure = tls.Server(conn, config), true
			in = bufio.NewReader(conn)
		case "AUTH":
			if how.EndlessAuth {
				endless(conn, "235-")
				return
			}
			var user, password string
			switch fields := strings.Fields(line); {
			case len(fields) == 3 && strings.EqualFold(fields[1], "PLAIN"):
				if parts := strings.Split(in64(fields[2]), "\x00"); len(parts) == 3 {
					user, password = parts[1], parts[2]
				}
			case len(fields) == 2 && strings.EqualFold(fields[1], "LOGIN"):
				say("334 VXNlcm5hbWU6")
				first, _ := read()
				say("334 UGFzc3dvcmQ6")
				second, _ := read()
				user, password = in64(first), in64(second)
			}
			if loggedIn = user == how.User && password == how.Password; loggedIn {
				say("235 welcome")
			} else { // as a server that tells too much
				say("535-5.7.8 no: %s with %s\r\n535 5.7.8 that was %s", user, password, line)
			}
		case "MAIL", "RCPT":
			address, _, _ := strings.Cut(line[strings.Index(line, "<")+1:], ">")
			switch {
			case !how.Open && (!secure || !loggedIn):
				say("530 5.7.0 log in first")
				continue
			case verb == "MAIL":
				got = Mail{From: address}
			default:
				got.To = address
			}
			say("250 fine")
		case "DATA":
			say("354 go on")
			var data strings.Builder
			for {
				line, ok := read()
				if !ok {
					return
				}
				if line == "." {
					break
				}
				data.WriteString(strings.TrimPrefix(line, ".") + "\r\n")
			}
			got.Data = data.String()
			s.mu.Lock()
			s.mails = append(s.mails, got)
			s.mu.Unlock()
			if how.CutOff {
				return
			}
			say("250 taken")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 fine")
		}
	}
}
