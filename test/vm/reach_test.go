//go:build vm

package vm

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
)

// alwaysReaches connects again and again from an address while change runs, and fails if a first packet is lost even once: the
// kernel would only send the next one after a second.
func alwaysReaches(t *testing.T, what, from string, port int, change func()) {
	t.Helper()
	var wg sync.WaitGroup
	var mu sync.Mutex
	tried, lost, done := 0, 0, make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
				conn, err := dialOutside(ctx, from, "tcp", net.JoinHostPort(serverIP, fmt.Sprint(port)))
				cancel()
				mu.Lock()
				if tried++; err != nil {
					lost++
				}
				mu.Unlock()
				if err == nil {
					conn.Close()
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	change()
	close(done)
	wg.Wait()
	if lost > 0 || tried == 0 {
		t.Errorf("%s: %s did not get in %d times of %d", what, from, lost, tried)
	}
}

// TestSetupWhoReachesSSH has only some addresses reach SSH, and then a port of the owner, as the page Firewall is going to ask for it.
func TestSetupWhoReachesSSH(t *testing.T) {
	freshInstall(t)
	stopDailyApt(t)
	aptGet(t, "update")
	aptGet(t, "install", "ufw")
	outsideNetwork(t)
	key, public := newKey(t, "admin")
	ufw := func(args ...string) string { t.Helper(); return output(t, "/usr/sbin/ufw", args...) }
	added := func() string { return ufw("show", "added") }
	// This test runs in a session over SSH, which comes in at the first card. No rule for an interface is about SSH alone, so this
	// one stays, and nobody of the network outside comes that way.
	route := strings.Fields(output(t, "/usr/sbin/ip", "-4", "route", "show", "default"))
	card := route[slices.Index(route, "dev")+1]
	ufw("allow", "in", "on", card)
	ufw("allow", "OpenSSH") // the owner has made these before the panel came
	const admin5 = "allow from 198.18.0.5 to any port 22"
	ufw(strings.Fields(admin5)...)
	mustRun(t, "setup", "--non-interactive", "--email", "admin@example.com", "--admin-key", public)

	const stranger, v6 = 3, "fd00:5::2"
	probe, admin := clientIP(2), clientIP(5) // sshd keeps out for some seconds whoever only connects and never logs in
	list := func(addresses ...string) (from []netip.Prefix) {
		for _, address := range addresses {
			from = append(from, netip.MustParsePrefix(address))
		}
		return from
	}
	some := list(probe+"/32", admin+"/32", "fd00:5::/64")
	change := func(req api.FirewallSSH) error {
		_, err := call[struct{}](t, api.OpFirewallSSH, req)
		return err
	}
	check := func(when string, port int, strangers bool) {
		t.Helper()
		if got := reaches(clientIP(stranger), serverIP, port); got != strangers {
			t.Errorf("%s: a stranger reaches port %d: %v\n%s", when, port, got, added())
		}
		if !reaches(probe, serverIP, port) || !reaches(v6, serverIPv6, port) {
			t.Errorf("%s: somebody of the list does not reach port %d\n%s", when, port, added())
		}
	}
	check("before", 22, true)
	if admin5 != "allow from "+admin+" to any port 22" {
		t.Fatal("the rule of the owner is for somebody else")
	}
	open, err := dialOutside(t.Context(), clientIP(stranger), "tcp", net.JoinHostPort(serverIP, "22"))
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()

	before := added()
	if err := change(api.FirewallSSH{From: some, Ports: []string{"22"}}); err == nil || !strings.Contains(err.Error(), "ufw allow OpenSSH") || added() != before {
		t.Errorf("a rule of the owner would go without a word: %v\n%s", err, added())
	}
	alwaysReaches(t, "from everybody to a list", probe, 22, func() {
		if err := change(api.FirewallSSH{From: some, Ports: []string{"22"}, Others: []string{"ufw allow OpenSSH"}}); err != nil {
			t.Fatal(err)
		}
	})
	check("with a list", 22, false)
	if !reaches(clientIP(stranger), serverIP, 443) {
		t.Error("a stranger does not reach the websites")
	}
	if state := firewallState(t); len(state.SSH) != 3 {
		t.Errorf("%+v", state)
	}
	// Whoever is connected goes on.
	if err := open.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Error(err)
	}
	if _, err := open.Write([]byte("SSH-2.0-test\r\n")); err != nil {
		t.Errorf("an open connection: %v", err)
	}
	got := 0
	for buffer := make([]byte, 4096); got < 200; { // the greeting has some 40, and only then comes the answer
		n, err := open.Read(buffer)
		if got += n; err != nil {
			t.Errorf("an open connection: %v after %d bytes", err, got)
			break
		}
	}

	// Neither the setup nor "ssh confirm" opens it again, and neither has anything against it.
	// The one of the owner for an address of the list stays, and is a part of it.
	limited := added()
	if !strings.Contains(limited, "ufw "+admin5+"\n") {
		t.Errorf("rules:\n%s", limited)
	}
	if text, err := ssh(t, admin, "admin@"+serverIP, proof{key: key}, "sudo simple-panel ssh confirm"); err != nil || !strings.Contains(text, "Done.") {
		t.Errorf("ssh confirm: %v\n%s", err, text)
	}
	if text := string(mustRun(t, "setup", "--non-interactive")); !strings.Contains(text, "These addresses can reach SSH at port 22: ") || !strings.Contains(text, "Others can as well, or may") { // by the rule for the card
		t.Errorf("the setup does not say who reaches SSH:\n%s", text)
	}
	if added() != limited {
		t.Errorf("the setup has changed the rules:\n%s\nwant\n%s", added(), limited)
	}

	// SSH gets another port, and that one the same list.
	const conf = "/etc/ssh/sshd_config.d/10-port.conf"
	if err := os.WriteFile(conf, []byte("Port 22\nPort 2222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, err := simplePanel("setup", "--non-interactive"); err == nil || !strings.Contains(text, "systemctl reload ssh") {
		t.Errorf("before sshd has read it: %v\n%s", err, text)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh")
	mustRun(t, "setup", "--non-interactive")
	check("another port", 2222, false)
	if !reaches(admin, serverIP, 2222) {
		t.Errorf("whom the rule of the owner lets in does not reach the other port:\n%s", added())
	}
	check("the first port", 22, false)
	if err := change(api.FirewallSSH{From: some, Ports: []string{"22"}}); err == nil || !strings.Contains(err.Error(), "SSH uses port 22 and 2222 now") {
		t.Errorf("a question about one port: %v", err)
	}
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	output(t, "/usr/bin/systemctl", "reload", "ssh")
	mustRun(t, "setup", "--non-interactive")
	if added() != limited {
		t.Errorf("after the other port:\n%s\nwant\n%s", added(), limited)
	}

	// Everybody again, and only if somebody has confirmed it.
	if err := change(api.FirewallSSH{Everybody: true, Ports: []string{"22"}}); err == nil || added() != limited {
		t.Errorf("opened without a word: %v", err)
	}
	everybody := api.FirewallSSH{Everybody: true, Ports: []string{"22"}, Others: []string{"ufw " + admin5}, Opens: true}
	if err := change(everybody); err != nil {
		t.Fatal(err)
	}
	check("everybody again", 22, true)

	// The agent is killed in the middle, at any moment. Whoever is in the list always gets in.
	many := slices.Clone(some)
	for n := range 8 {
		many = append(many, netip.MustParsePrefix(fmt.Sprintf("203.0.113.%d/32", n+1)))
	}
	for delay := 100 * time.Millisecond; delay < 2500*time.Millisecond; delay += 300 * time.Millisecond {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = change(api.FirewallSSH{From: many, Ports: []string{"22"}}) // it is killed
		}()
		time.Sleep(delay)
		output(t, "/usr/bin/systemctl", "kill", "--kill-whom=all", "--signal=KILL", agentUnit)
		<-done
		waitActive(t, agentUnit)
		if !reaches(probe, serverIP, 22) || !reaches(v6, serverIPv6, 22) {
			t.Errorf("killed after %v: somebody of the list does not get in\n%s", delay, added())
		}
		// The agent finishes by itself what it had begun. If it was killed before that, somebody has to ask again.
		deadline := time.Now().Add(time.Minute)
		for firewallState(t).Unfinished && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
		}
		if state := firewallState(t); state.Unfinished || len(state.SSH) != 1 && len(state.SSH) != len(many) {
			t.Errorf("killed after %v: the agent has not finished it: %+v", delay, state)
		}
		if err := change(api.FirewallSSH{From: many, Ports: []string{"22"}, Opens: true}); err != nil {
			t.Errorf("killed after %v: %v", delay, err)
		}
		check(fmt.Sprintf("killed after %v, and once more", delay), 22, false)
		if err := change(everybody); err != nil {
			t.Errorf("killed after %v: everybody again: %v", delay, err)
		}
	}

	checkWhoReachesAPort(t, probe)
	if left := added(); strings.Count(left, "OpenSSH")+strings.Count(left, "to any port 22 ") > 0 || !strings.Contains(left, "ufw allow in on "+card+"\n") {
		t.Errorf("rules that are left:\n%s", left)
	}
}

// checkWhoReachesAPort changes a port of the panel from everybody to a list, to another list and back.
func checkWhoReachesAPort(t *testing.T, probe string) {
	t.Helper()
	ln, err := net.Listen("tcp", ":9100")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	rules := func(sources ...string) (all []api.FirewallRule) {
		for _, from := range sources {
			all = append(all, firewallRule(t, "9100", "tcp", from, ""), firewallRule(t, "9100", "udp", from, ""))
		}
		return all
	}
	const banned = 4 // the owner keeps him out of everything
	output(t, "/usr/sbin/ufw", "prepend", "deny", "from", clientIP(banned))
	defer output(t, "/usr/sbin/ufw", "delete", "deny", "from", clientIP(banned))
	for _, step := range []struct {
		sources []string
		in      map[int]bool
	}{
		{[]string{""}, map[int]bool{3: true, banned: false, 6: true}},
		{[]string{probe, clientIP(3), clientIP(banned) + "/31", "fd00:5::/64"}, map[int]bool{3: true, banned: false, 5: true, 6: false}},
		{[]string{probe, clientIP(6)}, map[int]bool{3: false, banned: false, 5: false, 6: true}},
		{[]string{""}, map[int]bool{3: true, banned: false, 6: true}},
	} {
		apply := func() {
			if err := applyFirewall(t, rules(step.sources...)...); err != nil {
				t.Errorf("%q: %v", step.sources, err)
			}
		}
		if len(firewallState(t).Rules) == 2 { // those of the owner alone: nobody gets in yet
			apply()
		} else {
			alwaysReaches(t, fmt.Sprintf("%q", step.sources), probe, 9100, apply)
		}
		for n, want := range step.in {
			if got := reaches(clientIP(n), serverIP, 9100); got != want {
				t.Errorf("%q: %s reaches the port: %v", step.sources, clientIP(n), got)
			}
		}
	}
	if err := applyFirewall(t); err != nil {
		t.Error(err)
	}
}
