package web

import (
	"context"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// sshPause is how long pages say that the SSH state is unknown, without asking
// again, after the agent did not answer. Otherwise an agent that hangs, for example while it finishes its work
// before an upgrade, would delay every page.
const sshPause = 30 * time.Second

// What the pages do not know about SSH.
var (
	sshNoAgent = texts.Of("unchecked.ssh_no_agent")
	sshBroken  = texts.Of("unchecked.ssh_broken")

	// sshUnclear is for an api.SSHStatus that is Unclear and has no Exceptions.
	sshUnclear = texts.Of("unchecked.ssh_unclear")

	// shutOutUnknown is for an api.SSHStatus with ShutOutUnknown.
	shutOutUnknown = texts.Of("unchecked.ssh_shut_out")
)

// sshWarnings are on every page, and so not among those of health.
func sshWarnings(ssh api.SSHStatus) (warnings []warning) {
	if ssh.Broken { // the caller says that
		return aboutShutOut(ssh.ShutOut)
	}
	add := func(key, kind string, title, text texts.Text, command string) {
		warnings = append(warnings, warning{Key: key, Kind: kind, Title: title, Text: text, Command: command})
	}
	var what []string // for whoever compares two reports
	if ssh.Passwords || ssh.Root {
		text := texts.Of("warnings.ssh_open_text")
		title := texts.Of("warnings.ssh_passwords")
		if ssh.Passwords {
			what = append(what, "passwords")
		}
		if ssh.Root {
			what = append(what, "logins of root")
			text = texts.Lines(text, texts.Of("warnings.ssh_root_hint"))
			if title = texts.Of("warnings.ssh_root"); ssh.Passwords {
				title = texts.Of("warnings.ssh_passwords_and_root")
			}
		}
		add("ssh-open", "warning", title, text, "sudo simple-panel ssh confirm")
	}
	if ssh.Passwords || ssh.Root {
		warnings[0].Names = what
	}
	if len(ssh.Exceptions) > 0 {
		add("ssh-exceptions", "warning", texts.Of("warnings.ssh_exceptions"),
			texts.Lines(texts.Of("warnings.ssh_exceptions_text"), texts.Verbatim(strings.Join(ssh.Exceptions, "\n"))), "")
		warnings[len(warnings)-1].Names = ssh.Exceptions // the command has the text on one line
	}
	stale := texts.Of("warnings.ssh_stale")
	switch {
	case ssh.Stale && ssh.OtherPort:
		add("ssh-old-config", "warning", stale,
			texts.Of("warnings.ssh_other_port"), "sudo simple-panel setup")
	case ssh.Stale:
		add("ssh-old-config", "warning", stale,
			texts.Of("warnings.ssh_stale_text"), "sudo systemctl reload ssh")
	}
	if ssh.Down {
		add("ssh-down", "danger", texts.Of("warnings.ssh_down"), texts.Of("warnings.ssh_down_text"), "sudo systemctl enable --now ssh.service; sudo systemctl status ssh.service")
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
	text := []texts.Text{texts.Of("warnings.ssh_sites_text", "site", names[0])}
	if len(names) > 1 {
		text = append(text, texts.Of("warnings.about_sites", "names", andOthers(names, namedShutOut)))
	}
	w := warning{Key: "ssh-sites", Kind: "warning", Names: names, Title: texts.Of("warnings.ssh_site", "site", names[0]), Text: texts.Sentences(text...)}
	if len(names) > 1 {
		w.Title = texts.Of("warnings.ssh_sites", "n", len(names))
	}
	return []warning{w}
}

// sshUnknown says what the pages do not know about SSH, each as a text of its own. unknown is what sshStatus has returned.
func sshUnknown(ssh api.SSHStatus, unknown texts.Text) (all []texts.Text) {
	switch {
	case unknown != nil:
		all = append(all, unknown)
	case ssh.Unclear && len(ssh.Exceptions) == 0:
		all = append(all, sshUnclear)
	}
	if ssh.ShutOutUnknown {
		all = append(all, shutOutUnknown)
	}
	return all
}

// sshStatus asks the agent who can log in over SSH. unknown says why that is not known. What is known of the sites nevertheless
// is in status.
func (s *server) sshStatus(ctx context.Context) (status api.SSHStatus, unknown texts.Text) {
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
	return server.SSH, nil
}
