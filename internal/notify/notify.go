// Package notify sends mails about what "simple-panel status" says. The sender runs as a user of its own, which can
// read the settings with the password of the mail server and what it has told before, and nothing else of the panel. It
// gets the report from a process with the rights of the panel, which cannot reach the network.
package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/robsonek/simple-panel/internal/ident"
)

const (
	// User is the system user of the sender.
	User = "simple-panel-notify"

	// SettingsPath is what "simple-panel notify setup" has saved. Only root can read it; systemd hands it to the
	// sender as the credential SettingsName.
	SettingsPath = "/etc/simple-panel/notify.json"
	SettingsName = "settings"

	// MemoryPath is what the sender remembers. The directory belongs to it.
	MemoryPath = "/var/lib/simple-panel/notify/memory.json"

	// SpareMemoryPath is in memory, for a time in which the disk is full.
	SpareMemoryPath = "/run/simple-panel-notify/memory.json"

	// LookSocket is where it gets the report.
	LookSocket = "/run/simple-panel-look.sock"

	// Timer has the sender look, and Service is the sender.
	Timer   = "simple-panel-notify.timer"
	Service = "simple-panel-notify.service"

	// LookUnit listens at LookSocket. The sender starts it.
	LookUnit = "simple-panel-look.socket"

	// Command is that of the sender, and Test its argument for a test mail.
	Command = "notify-send"
	Test    = "test"
)

// Problems of the notifications themselves. No mail is about them.
const (
	KeyFailed  = "notify-failed"
	KeyStopped = "notify-stopped"
)

// Settings are how the mails go out.
type Settings struct {
	// ID is another one each time that they are saved, so the sender tries at once whether they work.
	ID       string
	Host     ident.Domain
	Port     int
	User     string // "" for a server that asks for none
	Password string
	From, To ident.Email

	// Panel is its domain, as root has set it. That in a report could be that of somebody who has taken over the panel.
	Panel ident.Domain `json:",omitzero"`
}

// address returns that of the panel, or "" if it has no domain.
func (s Settings) address() string {
	if s.Panel == (ident.Domain{}) {
		return ""
	}
	return "https://" + s.Panel.String() + ":8443"
}

// DefaultPort is the one for programs that send mail.
const DefaultPort = 587

// implicitTLS is the port where encryption begins with the first byte. At every other one, STARTTLS asks for it.
const implicitTLS = 465

// Server names the server and its port.
func (s Settings) Server() string { return fmt.Sprintf("%s:%d", s.Host, s.Port) }

const mostPassword = 1024

// Check says what is wrong with settings. It never repeats the password.
func (s Settings) Check() error {
	switch {
	case s.Host == ident.Domain{}:
		return errors.New("the name of the mail server is missing")
	case s.Port < 1 || s.Port > 65535:
		return fmt.Errorf("%d is not a port", s.Port)
	case s.From == ident.Email{} || s.To == ident.Email{}:
		return errors.New("an e-mail address is missing")
	case s.User == "" && s.Password != "":
		return errors.New("there is a password, but no user")
	case s.User != "" && s.Password == "":
		return errors.New("there is a user, but no password")
	}
	return errors.Join(CheckUser(s.User), CheckPassword(s.Password))
}

// usable says whether the sender would take the settings, as far as that can be told without the password.
func (k Known) usable() error {
	s := Settings{Host: k.Host, Port: k.Port, User: k.User, From: k.From, To: k.To}
	if k.Password {
		s.Password = "x"
	}
	return s.Check()
}

// isSet is whether there is something, and forgets what.
type isSet bool

func (is *isSet) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return errors.New("it is no text")
	}
	*is = text != ""
	return nil
}

// CheckUser says what is wrong with a user of a mail server.
func CheckUser(user string) error {
	if len(user) > 320 || !printable(user) {
		return errors.New("the user of the mail server is too long, or has a character in it that nobody can type")
	}
	return nil
}

// CheckPassword does the same for a password.
func CheckPassword(password string) error {
	if len(password) > mostPassword || !printable(password) {
		return errors.New("the password is too long, or has a character in it that nobody can type")
	}
	return nil
}

func printable(text string) bool {
	return utf8.ValidString(text) && !slices.ContainsFunc([]rune(text), unicode.IsControl)
}

// ReadSettings reads what Encode has written.
func ReadSettings(data []byte) (Settings, error) {
	var s Settings
	d := json.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(&s); err != nil {
		return Settings{}, errors.New("the settings for notifications cannot be read") // the reason can have a part of them in it
	}
	return s, s.Check()
}

// Encode returns the file of the settings.
func (s Settings) Encode() ([]byte, error) {
	if err := s.Check(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	return append(data, '\n'), err
}

// Known is Settings without the password, for whoever only shows them. It only knows whether there is one.
type Known struct {
	Host     ident.Domain
	Port     int
	User     string
	Password isSet
	From, To ident.Email
}

// Server is that of the Settings.
func (k Known) Server() string { return Settings{Host: k.Host, Port: k.Port}.Server() }

// ReadKnown reads the same file as ReadSettings.
func ReadKnown(data []byte) (Known, error) {
	var k Known
	if err := json.Unmarshal(data, &k); err != nil || k.usable() != nil {
		return Known{}, errors.New("the settings for notifications cannot be read")
	}
	return k, nil
}

// The sender looks every five minutes. All durations are between two looks, which are never exactly as far apart, so
// each has a minute less than it is meant to be.
const (
	dangerAfter  = 4 * time.Minute  // a danger is told that is there at two looks
	warningAfter = 29 * time.Minute // and a warning after half an hour
	unknownAfter = 6 * time.Hour    // what nobody can find out
	nothingAfter = 29 * time.Minute // the same if that is everything
	goneAfter    = 14 * time.Minute // what was told is gone after a quarter of an hour without it, and what was not is forgotten
	alongAfter   = 4 * time.Minute  // what goes along with something else that is due

	// longestLook is the most that counts between two looks. Nobody knows what was in a longer time.
	longestLook = 10 * time.Minute

	// What is told as new for so many times, each less than a day after it was gone, comes and goes. That is told once,
	// and it is gone only after it has stayed away for long.
	mostRounds   = 3
	restedAfter  = 6*time.Hour - time.Minute
	forgetsAfter = 24 * time.Hour
	day          = 24 * time.Hour

	// mostMails go out within a day, apart from those for dangers and the first one about each site, which count neither
	// for this nor for all sites together. A site can bring something about as often as it likes. So it is the reason for
	// a few mails only, and all sites together leave some for the server. Dangers have more room: one about the server
	// always goes out, and one about a site for as long as that site has not used up its own.
	mostMails          = 20
	mostForSite        = 4
	mostForSites       = 12
	mostDangersForSite = 6
	mostEver           = 100 // whatever many sites do together, but for dangers about the server

	// After so many mails for dangers about the server within a day, the next ones are collected for a while: a provider
	// would close the mailbox. What is over again meanwhile is told as well.
	mostAtOnce   = 30
	collectedFor = 29 * time.Minute

	// checkAfter is how long nothing went out until the sender only logs in, to see whether it still can.
	checkAfter = day

	// longestWait is the most between two attempts after errors.
	longestWait = time.Hour
	firstWait   = 4 * time.Minute

	// FailingFor is how long nothing could be sent until the panel warns of it, and SilentFor how long nobody looked.
	FailingFor = 14 * time.Minute
	SilentFor  = time.Hour
)

// MostReason is how long Failing.Reason is at most.
const MostReason = mostReason + 200

// Cut shortens a text to so many characters.
func Cut(text string, most int) string {
	if runes := []rune(text); len(runes) > most {
		return strings.TrimSpace(string(runes[:most-1])) + "…"
	}
	return text
}
