package web

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// sshPause is how long pages say that the SSH state is unknown, without asking
// again, after the agent did not answer. Otherwise an agent that hangs, for example while it finishes its work
// before an upgrade, would delay every page.
const sshPause = 30 * time.Second

const (
	sshNoAgent = "SSH state unknown: the server agent does not answer, so the panel cannot tell whether SSH still accepts passwords or logins of root."
	sshBroken  = "SSH state unknown: the SSH server cannot read its configuration. It goes on with the previous one, but does not start again, so nobody could log in after a restart. To see the reason, run as root: sshd -t"
)

// sshUnclear is for an api.SSHStatus that is Unclear and has no Exceptions.
const sshUnclear = "The panel cannot tell whether SSH lets some people in with a password or as root: it could not read all files of the SSH server, or not find out whether the server has read them. The reason is in the log of the agent."

// shutOutUnknown is for an api.SSHStatus with ShutOutUnknown.
const shutOutUnknown = "The panel cannot tell whether the sites can be reached over SSH. The reason is in the log of the agent."

// sshWarnings are on every page, and so not among those of health.
func sshWarnings(ssh api.SSHStatus) (warnings []warning) {
	if ssh.Broken { // the caller says that
		return aboutShutOut(ssh.ShutOut)
	}
	add := func(key, kind, title, text, command string) {
		warnings = append(warnings, warning{Key: key, Kind: kind, Title: title, Text: text, Command: command})
	}
	var what []string
	if ssh.Passwords || ssh.Root {
		text := "To turn that off, open a new SSH session with your key as the administrator of the server and run the command below:"
		if ssh.Passwords {
			what = append(what, "passwords")
		}
		if ssh.Root {
			what = append(what, "logins of root")
			text += "\nOn a server of a cloud provider, a login as root may only print a hint to use another name. That hint belongs to one key in the files of root: SSH itself still lets root in with a key."
		}
		add("ssh-open", "warning", "SSH on this server still accepts "+enumerate(what), text, "sudo simple-panel ssh confirm")
	}
	if ssh.Passwords || ssh.Root {
		warnings[0].Names = what
	}
	if len(ssh.Exceptions) > 0 {
		add("ssh-exceptions", "warning", "SSH on this server makes exceptions, which let some people in with a password or as root",
			"The panel cannot tell whom. If you do not want that, remove these lines:\n"+strings.Join(ssh.Exceptions, "\n"), "")
		warnings[len(warnings)-1].Names = ssh.Exceptions // the command has the text on one line
	}
	const stale = "Somebody has changed the files of the SSH server, and it has not read them since"
	switch {
	case ssh.Stale && ssh.OtherPort:
		add("ssh-old-config", "warning", stale,
			"They have another port than the one at which it listens, or nobody can tell. Do not have it read them yet: the firewall may not let you in there. Run this command first, which looks at that and says what to do next. Keep the session open until you have logged in with another one:", "sudo simple-panel setup")
	case ssh.Stale:
		add("ssh-old-config", "warning", stale,
			"What it accepts can therefore be different from what the panel shows. To make it read them, log in to the server, run the command below and keep that session open. Then try in a second terminal whether you can still log in:", "sudo systemctl reload ssh")
	}
	if ssh.Down {
		add("ssh-down", "danger", "No SSH server runs",
			"Nobody can log in to this server, except at the console of its provider. The panel cannot start one. To do that, and to see what is wrong if it fails, run there:", "sudo systemctl enable --now ssh.service; sudo systemctl status ssh.service")
	}
	return append(warnings, aboutShutOut(ssh.ShutOut)...)
}

// namedShutOut is how many sites the text of aboutShutOut names. It is on every page. Its Names has all: a mail tells of one that
// comes later only by its name.
const namedShutOut = 5

// aboutShutOut says that nobody gets into sites over SSH, for as long as that is so.
func aboutShutOut(sites []ident.Domain) []warning {
	if len(sites) == 0 {
		return nil
	}
	var names []string
	for _, site := range sites {
		names = append(names, site.String())
	}
	title, about := names[0], ""
	if len(names) > 1 {
		title = counted(len(names), "site")
		shown := names
		if more := len(names) - namedShutOut; more > 0 {
			shown = append(slices.Clone(names[:namedShutOut]), counted(more, "other"))
		}
		about = " It is about " + enumerate(shown) + "."
	}
	return []warning{{Key: "ssh-sites", Kind: "warning", Names: names, Title: "Nobody can log in to " + title + " over SSH",
		Text: "It is not certain that the SSH server keeps the sites apart, so the panel lets nobody in until it is. The websites go on. The tab SSH of " + sites[0].String() + " says why, and what to do." + about}}
}

// sshUnknown says what the pages do not know about SSH, each as a text of its own. unknown is what sshStatus has returned.
func sshUnknown(ssh api.SSHStatus, unknown string) (texts []string) {
	switch {
	case unknown != "":
		texts = append(texts, unknown)
	case ssh.Unclear && len(ssh.Exceptions) == 0:
		texts = append(texts, sshUnclear)
	}
	if ssh.ShutOutUnknown {
		texts = append(texts, shutOutUnknown)
	}
	return texts
}

// sshStatus asks the agent who can log in over SSH. unknown says why that is not known. What is known of the sites nevertheless
// is in status.
func (s *server) sshStatus(ctx context.Context) (status api.SSHStatus, unknown string) {
	s.sshMu.Lock()
	wait := time.Now().Before(s.sshAskAfter)
	s.sshMu.Unlock()
	if wait {
		return api.SSHStatus{}, sshNoAgent
	}
	server, err := callAgent[api.ServerStatus](ctx, s, api.OpServerStatus, struct{}{})
	if err != nil && ctx.Err() == nil { // not because the client has left
		s.sshMu.Lock()
		s.sshAskAfter = time.Now().Add(sshPause)
		s.sshMu.Unlock()
	}
	if err != nil {
		return api.SSHStatus{}, sshNoAgent
	}
	if server.SSH.Broken {
		return api.SSHStatus{Broken: true, ShutOut: server.SSH.ShutOut, ShutOutUnknown: server.SSH.ShutOutUnknown}, sshBroken
	}
	return server.SSH, ""
}
