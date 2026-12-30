package sshd

import (
	"slices"
	"strings"
)

// Values of PermitRootLogin.
const (
	NoRoot       = "no"
	RootCommands = "forced-commands-only"
	RootWithKey  = "prohibit-password"
)

// RootLogins are all values of PermitRootLogin, the strictest first. The last one lets root in with a password as well.
var RootLogins = []string{NoRoot, RootCommands, RootWithKey, "yes"}

// RootOpen is the place of a value in RootLogins, so of two the one with the higher number lets root in with more. sshd
// prints an old name for one of them.
func RootOpen(value string) int {
	if strings.EqualFold(value, "without-password") {
		value = RootWithKey
	}
	if i := slices.IndexFunc(RootLogins, func(known string) bool { return strings.EqualFold(known, value) }); i >= 0 {
		return i
	}
	return len(RootLogins) - 1
}

// RootNow is RootOpen for what sshd does. Without passwords, "yes" lets nobody in who has no key.
func RootNow(conf Config) int {
	open := RootOpen(conf.Setting("permitrootlogin"))
	if !conf.Passwords() {
		open = min(open, RootOpen(RootWithKey))
	}
	return open
}
