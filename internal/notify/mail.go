package notify

import (
	"bytes"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/status"
)

// How much of a report goes into a mail. A site can have chosen a part of each text.
const (
	mostEntries = 50  // of a list. The dashboard has the others
	mostTitle   = 300 // also in the memory, in bytes: more than the name of any site with what is said about it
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

// idAt returns the Message-ID of a mail from an address.
func idAt(id, from string) string {
	_, host, _ := strings.Cut(from, "@")
	return id + "@" + host
}

// encode returns the mail as it goes over the wire. No value can end a line of its head: what is not plain text is
// encoded, and so are line breaks.
func (m message) encode() ([]byte, error) {
	var out bytes.Buffer
	for _, field := range [][2]string{
		{"From", (&mail.Address{Name: "SimplePanel on " + m.Name, Address: m.From}).String()},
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
	return mime.QEncoding.Encode("utf-8", Cut(status.Line(text), mostSubject))
}

// harmless keeps a mail program from making links of a text, because a site can have chosen a part of it.
func harmless(text string, most int) string {
	return Cut(strings.ReplaceAll(status.Line(text), "://", ": //"), most)
}

func (e Entry) title() string {
	title := harmless(e.Title, mostTitle)
	if e.Site != "" && !strings.Contains(title, e.Site) {
		title += " (" + e.Site + ")"
	}
	return title
}

// sinceWhen is what stands behind the title of what is still there.
func (e Entry) sinceWhen() string {
	if e.Since.IsZero() {
		return ""
	}
	return ", since " + e.Since.UTC().Format("2 Jan 2006, 15:04 UTC")
}

// details are what a mail says about something new below its title.
func (e Entry) details() string {
	var b strings.Builder
	if text := harmless(e.Text, mostText); text != "" {
		fmt.Fprintf(&b, "  %s\n", text)
	}
	b.WriteString(e.names())
	if e.Command != "" {
		fmt.Fprintf(&b, "\n      %s\n", e.Command)
	} else if e.HasCommand {
		b.WriteString("  The dashboard has the command.\n")
	}
	return b.String()
}

// names is the line with the names, if there is one.
func (e Entry) names() string {
	if len(e.Names) == 0 {
		return ""
	}
	list := harmless(e.Names[0], mostText)
	for i, name := range e.Names[1:] {
		if name = harmless(name, mostText); len(list)+len(name) > mostText {
			list += fmt.Sprintf(" and %d more", len(e.Names)-1-i)
			break
		}
		list += ", " + name
	}
	return "  It is about: " + list + "\n"
}

// commands are those that can be in a mail, by the key of the problem. Whoever has taken over the panel writes the
// report, and would have the owner run something else. So what a mail shows as a command is always one of these, and
// never a text of the report: that only chooses among those for its key.
var commands = map[string][]string{
	"agent-stopped":       {"sudo systemctl restart simple-panel-agent.socket simple-panel-agent.service; sudo systemctl status simple-panel-agent.service"},
	"certificate-ends":    {setupCommand},
	"certificate-expired": {setupCommand},
	"certificate-missing": {setupCommand},
	"clock":               {setupCommand},
	"database-silent":     {"sudo journalctl --unit=mariadb --lines=50"},
	"kernel-guard":        {"sudo systemctl restart simple-panel-agent", "sudo systemctl status simple-panel-guard"},
	"network-rules":       {"sudo systemctl status simple-panel-network"},
	"network-waited":      {"sudo journalctl --boot --unit=simple-panel-network"},
	"nginx-config":        {"sudo simple-panel nginx reload"},
	"panel-stopped":       {"sudo systemctl restart simple-panel.service; sudo systemctl status simple-panel.service"},
	"repository-changed":  {setupCommand},
	"service-missing":     {setupCommand},
	"service-replaced":    {"sudo apt-get install cron"},
	"ssh-down":            {"sudo systemctl enable --now ssh.service; sudo systemctl status ssh.service"},
	"ssh-old-config":      {setupCommand},
	"ssh-other-port":      {setupCommand},
}

const setupCommand = "sudo simple-panel setup"

// CommandFor returns the command that a mail has for a problem of a report, or "" if the dashboard has to say it.
func CommandFor(key, command string) string {
	if i := slices.Index(commands[key], command); i >= 0 {
		return commands[key][i]
	}
	return ""
}

// subjectOf says what a mail is about, the most important first. One that only reminds says for how long something has been
// there, so that no two have the same subject: many mail programs would show them as one.
func subjectOf(n news, name string) string {
	what, list, urgent := "Solved: ", n.Gone, 0
	for _, e := range n.Still {
		if e.Urgent {
			urgent++
		}
	}
	switch {
	case len(n.New) > 0:
		what, list, urgent = "Warning: ", n.New, 0
		if n.New[0].Urgent {
			what = "Urgent: "
		}
	case len(n.Gone) > 0:
	default:
		what, list, urgent = "Still there", n.Still, 0
		if list[0].Urgent {
			what = "Still urgent"
		}
		what += after(list[0], n.at) + ": "
	}
	more := ""
	if left := len(list) - 1; left > 0 {
		more = fmt.Sprintf(", and %d more", left)
	}
	if urgent > 0 {
		more += fmt.Sprintf(". Still urgent: %d", urgent)
	}
	head := bracketed(name) + what
	return head + Cut(list[0].title(), mostSubject-len([]rune(head+more))) + more
}

// after says how long something has been there.
func after(e Entry, now time.Time) string {
	switch hours := int(now.Sub(e.Since).Round(time.Hour) / time.Hour); {
	case hours >= 48 && hours%24 == 0:
		return fmt.Sprintf(" after %d days", hours/24)
	case hours >= 48 && hours%24 == 1:
		return fmt.Sprintf(" after %d days and 1 hour", hours/24)
	case hours >= 48: // or several in a row would have the same subject
		return fmt.Sprintf(" after %d days and %d hours", hours/24, hours%24)
	case hours > 1:
		return fmt.Sprintf(" after %d hours", hours)
	}
	return ""
}

// bracketed is how the subject of each mail begins.
func bracketed(name string) string { return "[" + Cut(name, 40) + "] " }

// tells is the mail with this news.
func tells(n news, name, address string) (subject, text string) {
	var b strings.Builder
	list := func(head string, entries []Entry, details func(Entry) string) {
		if len(entries) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s\n\n", head)
		for _, e := range entries[:min(len(entries), mostEntries)] {
			urgent := ""
			if e.Urgent {
				urgent = "Urgent: "
			}
			fmt.Fprintf(&b, "* %s%s%s\n%s", urgent, e.title(), e.sinceWhen(), details(e))
		}
		if left := len(entries) - mostEntries; left > 0 {
			fmt.Fprintf(&b, "* and %d more\n", left)
		}
		if !strings.HasSuffix(b.String(), "\n\n") {
			b.WriteString("\n")
		}
	}
	list("New on "+name+":", n.New, func(e Entry) string { return e.details() + "\n" })
	list("Not a problem any more on "+name+":", n.Gone, Entry.names)
	list("Still there, from an earlier mail:", n.Still, Entry.names)
	list("From an earlier mail, and nobody can find out at present whether it is still there:", n.Unknown, Entry.names)
	where := "The dashboard of the panel says more"
	if address != "" {
		where += ": " + address
	} else {
		where += "."
	}
	fmt.Fprintf(&b, "%s\nThe same on the server: sudo simple-panel status\n\n", where)
	b.WriteString("If the whole server is down, no mail comes.\nTo end these mails, run on the server: sudo simple-panel notify off\n")
	return subjectOf(n, name), b.String()
}

// testText is what a test mail says.
func testText(name string) (subject, text string) {
	return bracketed(name) + "Test of the notifications",
		"This server can send you mails: " + name + "\n\n" +
			"You get one when something needs you, and one when that is over. What there is already comes within half an hour, in one mail.\n\n" +
			"While something is still there, another one reminds you: after four hours without a mail if it is urgent, and otherwise after a day.\n\n" +
			"If the whole server is down, no mail comes. To notice that, have another computer look at it.\n\n" +
			"To end these mails, run on the server: sudo simple-panel notify off\n"
}
