//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func networkOf(t *testing.T, spec api.SiteSpec, ports ...ident.Port) api.SiteNetwork {
	t.Helper()
	answer, err := call[api.SiteNetwork](t, api.OpSiteNetwork, api.NetworkQuery{Site: spec.Domain, Ports: ports})
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

// notesText writes each note as "25 tcp,udp {what is there} offer", and checks that it is about a time within the test.
func notesText(t *testing.T, notes []api.NetworkNote, since time.Time) string {
	t.Helper()
	var lines []string
	for _, note := range notes {
		if note.First.Before(since.Add(-2*time.Second)) || note.First.After(time.Now().Add(2*time.Second)) {
			t.Errorf("noted at %s, and the test began at %s", note.First, since)
		}
		words := []string{}
		if note.Address != nil {
			words = append(words, note.Address.String())
		}
		if note.Port != nil {
			words = append(words, note.Port.String())
		}
		words = append(words, strings.Join(note.Protocols, ","))
		if note.Use != nil {
			use, err := json.Marshal(note.Use)
			if err != nil {
				t.Fatal(err)
			}
			words = append(words, string(use))
		}
		if note.Never != "" {
			words = append(words, "never")
		}
		if note.Allowed {
			words = append(words, "allowed")
		}
		if note.Offer {
			words = append(words, "offer")
		}
		lines = append(lines, strings.Join(words, " "))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// The notes come from the kernel and from nft as they are, the names of who listens from /proc and systemd, and the exceptions
// from a backup that a command in a service of its own reads.
func TestNetworkNotesAndABackup(t *testing.T) {
	a := webServer(t)
	aptGet(t, "install", "nftables", "curl")
	needSandbox(t)
	needBackups(t)
	privateNetwork(t)
	const container = "172.30.0.2" // where one would be, behind a bridge of this server
	for _, command := range []string{"link add sp-test-bridge type bridge", "addr add 172.30.0.1/24 dev sp-test-bridge", "link set sp-test-bridge up"} {
		output(t, "/usr/sbin/ip", strings.Fields(command)...)
	}
	port := func(number string) ident.Port { return parse(t, ident.ParsePort, number) }
	database := port("5432")
	spec, neighbour := phpSpec(t, "noted.test", "8.4"), phpSpec(t, "neighbour.test", "8.4")
	spec.Network = api.NetworkSpec{Closed: true, Ports: []ident.Port{port("3001")}, Networks: []api.NetworkAccess{{Network: netip.MustParsePrefix(otherIP + "/32"), Port: &database}}}
	app := phpSpec(t, "app.test", "8.4")
	target := parse(t, ident.ParseProxyTarget, "http://127.0.0.1:3000")
	app.Kind, app.PHP, app.Proxy, app.PublicDir = api.KindProxy, nil, &target, ident.PublicDir{}
	began := time.Now()
	for _, s := range []api.SiteSpec{neighbour, spec, app} {
		mustApply(t, s)
	}
	// A site can only listen where the kernel wants it to.
	const listens = "/var/www/neighbour.test/port.txt"
	put(t, neighbour, "listen.py", "import socket\ns = socket.create_server(('127.0.0.1', 0))\nopen('port.txt', 'w').write('%d\\n' % s.getsockname()[1])\nwhile True: s.accept()[0].close()\n")
	mustSetPrograms(t, neighbour, []string{"web 1 python3 listen.py"})
	within(t, time.Minute, "the program of the neighbour listens", func() bool { return strings.HasSuffix(string(readOptional(listens)), "\n") })
	helper := strings.TrimSpace(string(readOptional(listens)))
	ways := func(all ...string) string {
		return "python3 " + waysPath + " <<'WAYS'\n" + strings.Join(all, "\n") + "\nWAYS\n"
	}
	tried := ways("tcp 127.0.0.1 25", "tcp ::1 25", "udp 127.0.0.1 25", "tcp 127.0.0.1 3000", "tcp 127.0.0.1 3001", "tcp 127.0.0.1 "+helper, "tcp "+serverIP+" 22", "tcp ::1 8443",
		"tcp 127.0.0.1 40123", "tcp "+otherIP+" 5432", "tcp "+otherIP+" 5433", "tcp 169.254.169.254 80", "tcp "+container+" 3000", "udp 239.1.1.1 3000")
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s:\n%s\nwant:\n%s", what, got, want)
		}
	}

	asSite(t, spec, tried)
	got := networkOf(t, spec, port("3306"))
	if got.Rules != api.NetworkRulesLoaded || got.Problem != "" || len(got.Unknown) != 0 || !got.Network.Closed || got.Since.Before(began.Add(-5*time.Second)) || got.Since.After(time.Now()) {
		t.Errorf("%+v", got)
	}
	// Of a server with a bridge, nobody knows who is behind a port.
	const here = `{"Listeners":[{"Service":"sp-test-here","Program":"python3"}],"Bridge":true}`
	check("refused here", notesText(t, got.Refused.Here, began), strings.Join([]string{
		`22 tcp {"SSH":true,"Listeners":[{"Service":"ssh","Program":"sshd"}],"Bridge":true}`,
		`25 tcp,udp ` + here,
		`3000 tcp {"TargetOf":["app.test"],"Listeners":[{"Service":"sp-test-here","Program":"python3"}],"Bridge":true,"OtherSite":true}`,
		`8443 tcp {"Panel":true,"Bridge":true}`,
	}, "\n"))
	helpers := []string{"40123 tcp " + here, helper + ` tcp {"Listeners":[{"Site":"neighbour.test"}],"Bridge":true,"OtherSite":true}`}
	slices.Sort(helpers)
	check("refused helpers", notesText(t, got.Refused.Helpers, began), strings.Join(helpers, "\n"))
	behind := container + ` 3000 tcp {"Bridge":true}`
	check("refused away", notesText(t, got.Refused.Away, began), otherIP+" 5433 tcp\n"+behind+"\n239.1.1.1 3000 udp never")
	if len(got.Networks) != 1 || got.Networks[0].Use.OtherSite {
		t.Errorf("networks %+v", got.Networks)
	}
	if len(got.Ports) != 2 || got.Ports[0].Port != port("3001") || got.Ports[1].Port != port("3306") || !slices.ContainsFunc(got.Ports[1].Use.Listeners, func(l api.NetworkListener) bool { return l.Service == "mariadb" }) {
		t.Errorf("ports %+v", got.Ports)
	}
	if other := networkOf(t, neighbour); len(other.Refused.Here)+len(other.Reached.Here) != 0 {
		t.Errorf("the neighbour has the notes of another site: %+v", other)
	}

	// A scan fills the list and says so. What was noted before stays.
	var scan []string
	for number := range 40 {
		scan = append(scan, fmt.Sprintf("tcp 127.0.0.1 %d", 400+number))
	}
	asSite(t, spec, ways(scan...))
	if got := networkOf(t, spec); !got.Refused.HereFull || got.Refused.AwayFull || len(got.Refused.Here) > 21 || !strings.Contains(notesText(t, got.Refused.Here, began), "25 tcp,udp ") {
		t.Errorf("after a scan: %+v", got.Refused)
	}

	mustRun(t, "backup", "run", "--site", "noted.test")

	// Of an open site, the same things are noted, with what the rules never let anybody have.
	open := spec
	open.Network = api.NetworkSpec{}
	mustApply(t, open)
	asSite(t, open, tried)
	got = networkOf(t, open)
	if got.Rules != api.NetworkRulesLoaded || got.Network.Closed || len(got.Refused.Here) == 0 {
		t.Errorf("%+v", got)
	}
	for _, line := range []string{`22 tcp {"SSH"`, "25 tcp,udp " + here, "3001 tcp " + here, `3000 tcp {"TargetOf"`} {
		if text := notesText(t, got.Reached.Here, began); !strings.Contains(text, line) {
			t.Errorf("reached here:\n%s\nwant %s", text, line)
		}
	}
	check("reached helpers", notesText(t, slices.DeleteFunc(got.Reached.Helpers, func(n api.NetworkNote) bool { return n.Port.String() != "40123" }), began), "40123 tcp "+here)
	check("reached away", notesText(t, got.Reached.Away, began), otherIP+" 5432 tcp\n"+otherIP+" 5433 tcp\n169.254.169.254 80 tcp never\n"+behind+"\n239.1.1.1 3000 udp never")

	// Somebody removes the rules, and with them the notes.
	flushed := time.Now()
	output(t, nft, "delete", "table", "inet", "simple_panel")
	within(t, 20*time.Second, "the rules are there again", func() bool { return networkOf(t, open).Rules == api.NetworkRulesLoaded })
	if got := networkOf(t, open); got.Since.Before(flushed.Add(-time.Second)) || len(got.Reached.Here) != 0 {
		t.Errorf("after a removal: since %s, %+v", got.Since, got.Reached)
	}

	// The kernel has no room for more notes of all sites together. The agent would put its own rules in place of these.
	a.signal(t, syscall.SIGTERM)
	small := strings.ReplaceAll(string(readOptional(networkRules)), "size 16384", "size 3")
	write(t, "/root/small.nft", "table inet simple_panel\ndelete table inet simple_panel\n"+small)
	output(t, nft, "-f", "/root/small.nft")
	lost := func() string { return output(t, nft, "list", "set", "inet", "simple_panel", "lost") }
	uid := fmt.Sprint(siteUser(t, open).Uid)
	connect := func(ports string) string {
		return asSite(t, open, "python3 -c \"import socket; print([len(socket.create_connection(('127.0.0.1', p)).recv(5)) for p in ("+ports+")])\"")
	}
	connect("25, 3000, 3001")
	if said := lost(); strings.Contains(said, uid) {
		t.Errorf("three have room: %s", said)
	}
	if said := connect("5432,"); strings.TrimSpace(said) != "[5]" || !strings.Contains(lost(), uid+" expires ") {
		t.Errorf("one more: %s, %s", said, lost())
	}
	output(t, nft, "delete", "table", "inet", "simple_panel")
	startAgent(t)

	// The question before the site is brought back.
	snapshots := siteBackups(t, spec).Snapshots
	mustDelete(t, open)
	request := api.SiteRestore{Site: spec.Domain, Place: snapshots[0].Place, Snapshot: snapshots[0].ID}
	for _, what := range []string{"read", "remembered"} {
		start := time.Now()
		in, err := call[api.BackupNetwork](t, api.OpBackupNetwork, request)
		if err != nil || !in.Network.Closed || !slices.Equal(in.Network.Texts(), spec.Network.Texts()) || len(in.Unknown) != 0 || len(in.Ports) != 1 || len(in.Ports[0].Use.Listeners) != 1 || len(in.Networks) != 1 {
			t.Errorf("%s: %+v, %v", what, in, err)
		}
		t.Logf("%s in %s", what, time.Since(start))
	}
	request.Snapshot = strings.Repeat("ab", 32)
	if _, err := call[api.BackupNetwork](t, api.OpBackupNetwork, request); err == nil || !strings.Contains(err.Error(), "there is no backup") {
		t.Errorf("a backup that is not there: %v", err)
	}
	mustDelete(t, neighbour)
	mustDelete(t, app)
}

// The only button there is, and what takes it away, with the packages of Debian and the rules as the kernel has them.
func TestNetworkButtonForTheMailServer(t *testing.T) {
	webServer(t)
	aptGet(t, "install", "nftables", "iptables", "exim4-daemon-light", "curl")
	aptGet(t, "install", "--download-only", "postfix")
	spec := phpSpec(t, "mail.test", "8.4")
	spec.Network = api.NetworkSpec{Closed: true}
	mustApply(t, spec)
	smtp := parse(t, ident.ParsePort, "25")
	check := func(what string, offer, bridge bool, services ...string) {
		t.Helper()
		asSite(t, spec, "curl --silent --max-time 2 telnet://127.0.0.1:25 || true")
		got := networkOf(t, spec, smtp)
		if len(got.Unknown) != 0 || len(got.Ports) != 1 || len(got.Refused.Here) != 1 {
			t.Fatalf("%s: %+v", what, got)
		}
		port, note := got.Ports[0], got.Refused.Here[0]
		var listeners []string
		for _, listener := range port.Use.Listeners {
			listeners = append(listeners, listener.Service)
		}
		slices.Sort(listeners)
		if port.Offer != offer || note.Offer != offer || *note.Port != smtp || port.Use.Bridge != bridge || !slices.Equal(listeners, services) {
			t.Errorf("%s: %+v, %+v", what, port, note)
		}
	}
	listens := func() bool {
		out, err := exec.Command("/usr/bin/ss", "-Hltn", "sport = :25").Output()
		return err == nil && len(out) > 0
	}
	eventually(t, "exim listens", listens)
	// The VM sends its questions for names somewhere else in this way. Without that it finds none.
	check("the rules of the VM", false, true, "exim4")
	output(t, nft, "delete", "table", "ip", "nat")
	check("exim", true, false, "exim4")
	aptGet(t, "install", "--no-download", "postfix")
	eventually(t, "postfix listens", listens)
	check("postfix", true, false, "postfix")

	run := func(commands string) {
		t.Helper()
		for command := range strings.SplitSeq(commands, "\n") {
			words := strings.Fields(command)
			output(t, words[0], words[1:]...)
		}
	}
	for what, rule := range map[string][2]string{
		"nftables": {nft + " add table ip mine\n" + nft + " add chain ip mine away { type nat hook output priority -100 ; }", nft + " delete table ip mine"},
		"iptables": {"/usr/sbin/iptables -t nat -A OUTPUT -p tcp --dport 2525 -j REDIRECT --to-ports 3000", nft + " delete table ip nat"},
		"the old iptables": {"/usr/sbin/iptables-legacy -t nat -A OUTPUT -p tcp --dport 2525 -j REDIRECT --to-ports 3000",
			"/usr/sbin/iptables-legacy -t nat -F\n/usr/sbin/modprobe -r iptable_nat"},
		"a bridge": {"/usr/sbin/ip link add sp-test-bridge type bridge\n/usr/sbin/ip addr add 172.30.0.1/24 dev sp-test-bridge", "/usr/sbin/ip link delete sp-test-bridge"},
	} {
		run(rule[0])
		check(what, false, true, "postfix")
		run(rule[1])
		check("without "+what, true, false, "postfix")
	}

	// Another program at one more address, for each kind of address.
	output(t, "/usr/sbin/postconf", "-e", "inet_interfaces = loopback-only")
	output(t, "/usr/bin/systemctl", "restart", "postfix.service")
	eventually(t, "postfix listens again", listens)
	check("only at the addresses of the server itself", true, false, "postfix")
	output(t, "/usr/sbin/ip", "addr", "add", "fd00:9::1/128", "dev", "lo", "nodad")
	for _, address := range []string{"127.0.0.9", "fd00:9::1"} {
		output(t, "/usr/bin/systemd-run", "--quiet", "--collect", "--unit=sp-test-second", "/usr/bin/python3", "-m", "http.server", "25", "--bind", address)
		eventually(t, "the other program listens", func() bool {
			return strings.Contains(output(t, "/usr/bin/ss", "-Hltn", "sport = :25"), address)
		})
		check("another program at "+address, false, false, "postfix", "sp-test-second")
		output(t, "/usr/bin/systemctl", "stop", "sp-test-second.service")
		check("without it", true, false, "postfix")
	}
}
