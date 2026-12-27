package api

import "time"

// OpNotifyStatus takes an empty object and returns a NotifyStatus.
const OpNotifyStatus = "notify.status"

// NotifyStatus is how the mails about problems go. Only root can change that, with "simple-panel notify".
type NotifyStatus struct {
	On     bool
	Broken bool // nobody can read the settings, so the rest is not known

	Server, User string // User is "" if the mail server asks for none
	From, To     string

	// Stopped: nobody looks for problems, because the timer is off, or because it has come to no look for a long time.
	Stopped bool

	LastMail time.Time // zero if none has gone out yet

	// Failing is what the mail server or the sender said last, "" if all is well. Long: it has been so for a while.
	Failing string
	Since   time.Time
	Long    bool

	Limited bool // as many mails as one day may have are out
}
