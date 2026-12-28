package notify

import (
	"bytes"
	"crypto/rand"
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
	mostEntries = 30        // with their text, or that are only a reminder
	mostLines   = 200       // new ones and those that are over. The others wait for the next mails
	mostOfList  = 128 << 10 // bytes of the titles and names of either, however many there are of them
	mostTitle   = 300       // also in the memory, in bytes: more than the name of any site with what is said about it
	mostText    = 1000
	mostSubject = 120
)

// mostOfMail is how many bytes the text of a mail has at most with all of these limits, and it gets three times as large on
// the way at most. Many mail servers take ten times as much.
const mostOfMail = 500 << 10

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
	if e.Often {
		title += ", and comes and goes"
	}
	if e.Past {
		title += ", and is over again"
	}
	return title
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
	if e.Often {
		fmt.Fprintf(&b, "\n  It was over and came back several times within a day. From now on, no mail comes each time, but only once it has stayed away for %d hours.\n", hoursOf(restedAfter))
	}
	return b.String()
}

// names is the line with the names, if there is one.
func (e Entry) names() string {
	if e.Names == "" {
		return ""
	}
	return "  It is about: " + harmless(e.Names, 2*len(e.Names)) + "\n"
}

// commands are those that can be in a mail, by the key of the problem. Whoever has taken over the panel writes the
// report, and would have the owner run something else. So what a mail shows as a command is always one of these, and
// never a text of the report: that only chooses among those for its key.
var commands = map[string][]string{
	"agent-stopped":       {"sudo systemctl restart simple-panel-agent.socket simple-panel-agent.service; sudo systemctl status simple-panel-agent.service"},
	"certificate-ends":    {setupCommand},
	"certificate-expired": {setupCommand},
	"certificate-missing": {setupCommand},
	"clock":               {"sudo simple-panel server clock"},
	"kernel-guard":        {"sudo systemctl restart simple-panel-agent", "sudo systemctl status simple-panel-guard"},
	"network-rules":       {"sudo systemctl status simple-panel-network", "sudo journalctl --boot --unit=simple-panel-network"},
	"nginx-config":        {"sudo simple-panel nginx reload"},
	"panel-stopped":       {"sudo systemctl restart simple-panel.service; sudo systemctl status simple-panel.service"},
	"repository":          {setupCommand},
	"service-missing":     {setupCommand},
	"service-replaced":    {"sudo apt-get install cron"},
	"ssh-down":            {"sudo systemctl enable --now ssh.service; sudo systemctl status ssh.service"},
	"ssh-old-config":      {"sudo systemctl reload ssh", setupCommand},
	"ssh-open":            {"sudo simple-panel ssh confirm"},
}

const setupCommand = "sudo simple-panel setup"

// CommandFor returns the command that a mail has for a problem of a report, or "" if the dashboard has to say it.
func CommandFor(key, command string) string {
	if i := slices.Index(commands[key], command); i >= 0 {
		return commands[key][i]
	}
	return ""
}

// subjectOf says what a mail is about, the most important first.
func subjectOf(n news, name string) string {
	what, list, left := "Solved: ", n.Gone, n.moreGone
	if len(n.New) > 0 {
		what, list, left = "Warning: ", n.New, n.moreNew
		if n.New[0].Urgent {
			what = "Urgent: "
		}
	}
	more := ""
	if left += len(list) - 1; left > 0 {
		more = fmt.Sprintf(", and %d more", left)
	}
	head := bracketed(name) + what
	return head + Cut(list[0].title(), mostSubject-len([]rune(head+more))) + more
}

// bracketed is how the subject of each mail begins.
func bracketed(name string) string { return "[" + Cut(name, 40) + "] " }

// tells is the mail with this news. last says that it is the last one within the limit for a day.
func tells(n news, name, address string, last bool) (subject, text string) {
	var b strings.Builder
	line := func(e Entry) {
		urgent := ""
		if e.Urgent {
			urgent = "Urgent: "
		}
		fmt.Fprintf(&b, "* %s%s\n", urgent, e.title())
	}
	if len(n.New) > 0 {
		fmt.Fprintf(&b, "New on %s:\n\n", name)
		for i, e := range n.New {
			if i == mostEntries {
				b.WriteString("The dashboard has the details of these:\n\n")
			}
			if line(e); i < mostEntries {
				b.WriteString(e.details() + "\n")
			} else {
				b.WriteString(e.names())
			}
		}
		if n.moreNew > 0 {
			fmt.Fprintf(&b, "* and %d more. The next mails have those that are still there\n", n.moreNew)
		}
		if len(n.New) > mostEntries || n.moreNew > 0 {
			b.WriteString("\n")
		}
	}
	list := func(head string, entries []Entry, more string) {
		if len(entries) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s\n\n", head)
		for _, e := range entries {
			line(e)
			b.WriteString(e.names())
		}
		if more != "" {
			fmt.Fprintf(&b, "* %s\n", more)
		}
		b.WriteString("\n")
	}
	more := ""
	if n.moreGone > 0 {
		more = fmt.Sprintf("and %d more. The next mails have them", n.moreGone)
	}
	list("Not a problem any more on "+name+":", n.Gone, more)
	// These are only a reminder, and nobody notes that somebody was told of them.
	remind := func(head string, entries []Entry) {
		more := ""
		if left := len(entries) - mostEntries; left > 0 {
			entries, more = entries[:mostEntries], fmt.Sprintf("and %d more", left)
		}
		list(head, entries, more)
	}
	remind("Still there, from an earlier mail:", n.Still)
	remind("From an earlier mail, and nobody can find out at present whether it is still there:", n.Unknown)
	where := "The dashboard of the panel says more"
	if address != "" {
		where += ": " + address
	} else {
		where += "."
	}
	fmt.Fprintf(&b, "%s\nThe same on the server: sudo simple-panel status\n\n", where)
	some := func(sites []string) string {
		if more := len(sites) - mostEntries; more > 0 {
			return fmt.Sprintf("%s and %d more", strings.Join(sites[:mostEntries], ", "), more)
		}
		return strings.Join(sites, ", ")
	}
	if len(n.last) > 0 {
		fmt.Fprintf(&b, "Because of %s, %d mails went out within a day. Until some of them are older than that, only what is urgent there makes another one, and at most %d times. The dashboard has the rest.\n\n", some(n.last), mostForSite, mostDangersForSite-mostForSite)
	}
	if len(n.none) > 0 {
		fmt.Fprintf(&b, "Because of %s, %d mails went out within a day. Until some of them are older than that, nothing there makes another one, not even what is urgent. The dashboard has it.\n\n", some(n.none), mostDangersForSite)
	}
	if last {
		fmt.Fprintf(&b, "This server has sent %d mails within a day, not counting urgent ones and the first one about each site. Until some of them are older than that, only such a mail goes out. The dashboard has the rest.\n\n", mostMails)
	}
	fmt.Fprintf(&b, "If the whole server is down, no mail comes.\nTo end these mails, run on the server: sudo simple-panel notify off\n")
	return subjectOf(n, name), b.String()
}

// hoursOf returns a time in whole hours.
func hoursOf(d time.Duration) int { return int(d.Round(time.Hour).Hours()) }

// testText is what a test mail says.
func testText(name string) (subject, text string) {
	return bracketed(name) + "Test of the notifications",
		"This server can send you mails: " + name + "\n\n" +
			"You get one when something needs you, and one when that is over. What there is already comes within half an hour, in one mail.\n\n" +
			"If the whole server is down, no mail comes. To notice that, have another computer look at it.\n\n" +
			"To end these mails, run on the server: sudo simple-panel notify off\n"
}
