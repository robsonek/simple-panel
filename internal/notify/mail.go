package notify

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/status"
)

// How much of a report goes into a mail. A site can have chosen a part of each text.
const (
	mostEntries = 30
	mostTitle   = 200
	mostText    = 1000
	mostSubject = 120
)

// message is a mail before it is written for the server.
type message struct {
	ID       string // without the brackets
	Name     string // of the server
	From, To string
	Subject  string
	Text     string
	At       time.Time
}

// newID returns the ID of a new mail from an address.
func newID(from string) string {
	_, host, _ := strings.Cut(from, "@")
	return strings.ToLower(rand.Text()) + "@" + host
}

// encode returns the mail as it goes over the wire. No value can end a line of its head: what is not plain text is
// encoded, and so are line breaks.
func (m message) encode() ([]byte, error) {
	var out bytes.Buffer
	for _, field := range [][2]string{
		{"From", (&mail.Address{Name: "simple-panel on " + m.Name, Address: m.From}).String()},
		{"To", (&mail.Address{Address: m.To}).String()},
		{"Subject", headText(m.Subject)},
		{"Date", m.At.UTC().Format(time.RFC1123Z)},
		{"Message-ID", "<" + m.ID + ">"},
		{"Auto-Submitted", "auto-generated"},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
	} {
		fmt.Fprintf(&out, "%s: %s\r\n", field[0], strings.ReplaceAll(field[1], "?= =?", "?=\r\n =?")) // no line is too long
	}
	out.WriteString("\r\n")
	body := quotedprintable.NewWriter(&out)
	if _, err := body.Write([]byte(m.Text)); err != nil {
		return nil, err
	}
	if err := body.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func headText(text string) string {
	return mime.QEncoding.Encode("utf-8", cut(status.Line(text), mostSubject))
}

// harmless keeps a mail program from making links of a text, because a site can have chosen a part of it.
func harmless(text string, most int) string {
	return cut(strings.ReplaceAll(status.Line(text), "://", ": //"), most)
}

func (e Entry) title() string {
	title := harmless(e.Title, mostTitle)
	if e.Site != "" && !strings.Contains(title, e.Site) {
		title += " (" + e.Site + ")"
	}
	return title
}

// subjectOf says what a mail is about, the most important first.
func subjectOf(n news, name string) string {
	what, list := "Solved: ", n.Gone
	if len(n.New) > 0 {
		what, list = "Warning: ", n.New
		if n.New[0].Urgent {
			what = "Urgent: "
		}
	}
	more := ""
	if len(list) > 1 {
		more = fmt.Sprintf(", and %d more", len(list)-1)
	}
	head := bracketed(name) + what
	return head + cut(list[0].title(), mostSubject-len([]rune(head+more))) + more
}

// bracketed is how the subject of each mail begins.
func bracketed(name string) string { return "[" + cut(name, 40) + "] " }

// tells is the mail with this news. last says that it is the last one within the limit for a day.
func tells(n news, name, address string, last bool) (subject, text string) {
	var b strings.Builder
	write := func(head string, entries []Entry, whole bool) {
		if len(entries) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s\n\n", head)
		for i, e := range entries {
			if i == mostEntries {
				fmt.Fprintf(&b, "* and %d more\n\n", len(entries)-i)
				break
			}
			urgent := ""
			if e.Urgent {
				urgent = "Urgent: "
			}
			fmt.Fprintf(&b, "* %s%s\n", urgent, e.title())
			if whole {
				fmt.Fprintf(&b, "  %s\n", harmless(e.Text, mostText))
				if e.Command != "" {
					fmt.Fprintf(&b, "\n      %s\n", cut(status.Line(e.Command), mostText))
				}
				b.WriteString("\n")
			}
		}
		if !whole {
			b.WriteString("\n")
		}
	}
	write("New on "+name+":", n.New, true)
	write("Not a problem any more on "+name+":", n.Gone, false)
	write("Still there, from an earlier mail:", n.Still, false)
	where := "The dashboard of the panel says more"
	if address != "" {
		where += ": " + address
	} else {
		where += "."
	}
	fmt.Fprintf(&b, "%s\nThe same on the server: sudo simple-panel status\n\n", where)
	if last {
		fmt.Fprintf(&b, "This server has sent %d mails within a day, which is the most that it sends. What comes now waits until some of them are older than a day, and the dashboard has it before.\n\n", mostMails)
	}
	fmt.Fprintf(&b, "Each problem comes once, and once more when it is gone. If the whole server is down, no mail comes.\nTo end these mails, run on the server: sudo simple-panel notify off\n")
	return subjectOf(n, name), b.String()
}

// testText is what a test mail says.
func testText(name string) (subject, text string) {
	return bracketed(name) + "Test of the notifications",
		"This server can send you mails: " + name + "\n\n" +
			"You get one when something needs you, and one when that is over. What there is already comes within half an hour, in one mail.\n\n" +
			"If the whole server is down, no mail comes. To notice that, have another computer look at it.\n\n" +
			"To end these mails, run on the server: sudo simple-panel notify off\n"
}
