//go:build vm

package vm

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

func networkOf(t *testing.T, spec api.SiteSpec) api.SiteNetwork {
	t.Helper()
	answer, err := call[api.SiteNetwork](t, api.OpSiteNetwork, api.SiteRef{Domain: spec.Domain})
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

// notesText writes each note as "here 25 tcp,udp", and checks that it is about a time within the test.
func notesText(t *testing.T, notes []api.NetworkNote, since time.Time) string {
	t.Helper()
	var lines []string
	for _, note := range notes {
		if note.First.Before(since.Add(-2*time.Second)) || note.First.After(time.Now().Add(2*time.Second)) {
			t.Errorf("noted at %s, and the test began at %s", note.First, since)
		}
		place := "here"
		if note.Address != nil {
			place = note.Address.String()
		}
		lines = append(lines, fmt.Sprintf("%s %s %s", place, note.Port, strings.Join(note.Protocols, ",")))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// The notes come from the kernel and from nft as they are, and the exceptions from a backup that a command in a service of its own reads.
func TestNetworkNotesAndABackup(t *testing.T) {
	a := webServer(t)
	aptGet(t, "install", "nftables", "curl")
	needSandbox(t)
	needBackups(t)
	privateNetwork(t)
	port := func(number string) ident.Port { return parse(t, ident.ParsePort, number) }
	database := port("5432")
	spec, neighbour := phpSpec(t, "noted.test", "8.4"), phpSpec(t, "neighbour.test", "8.4")
	spec.Network = api.NetworkSpec{Ports: []ident.Port{port("3001")}, Networks: []api.NetworkAccess{{Network: netip.MustParsePrefix(otherIP + "/32"), Port: &database}}}
	began := time.Now()
	for _, s := range []api.SiteSpec{neighbour, spec} {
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
		"tcp 127.0.0.1 40123", "tcp "+otherIP+" 5432", "tcp "+otherIP+" 5433", "tcp 169.254.169.254 80", "udp 239.1.1.1 3000")
	asSite(t, spec, tried)
	got := networkOf(t, spec)
	if got.Rules != api.NetworkRulesLoaded || got.Problem != "" || got.More || got.Applied.Fingerprint() != spec.Fingerprint() || got.Since.Before(began.Add(-5*time.Second)) || got.Since.After(time.Now()) {
		t.Errorf("%+v", got)
	}
	want := []string{"here 22 tcp", "here 25 tcp,udp", "here 3000 tcp", "here 8443 tcp", "here 40123 tcp", "here " + helper + " tcp", otherIP + " 5433 tcp", "239.1.1.1 3000 udp"}
	slices.Sort(want)
	if text := notesText(t, got.Refused, began); text != strings.Join(want, "\n") {
		t.Errorf("it was refused:\n%s\nwant:\n%s", text, strings.Join(want, "\n"))
	}
	if other := networkOf(t, neighbour); len(other.Refused) != 0 {
		t.Errorf("the neighbour has the notes of another site: %+v", other)
	}

	// A scan fills the list and says so. What was noted before stays.
	var scan []string
	for number := range 40 {
		scan = append(scan, fmt.Sprintf("tcp 127.0.0.1 %d", 400+number))
	}
	asSite(t, spec, ways(scan...))
	if got := networkOf(t, spec); !got.More || len(got.Refused) > 24 || !strings.Contains(notesText(t, got.Refused, began), "here 25 tcp,udp") {
		t.Errorf("after a scan: %+v", got.Refused)
	}

	mustRun(t, "backup", "run", "--site", "noted.test")

	// Somebody removes the rules, and with them the notes.
	flushed := time.Now()
	output(t, nft, "delete", "table", "inet", "simple_panel")
	within(t, 20*time.Second, "the rules are there again", func() bool { return networkOf(t, spec).Rules == api.NetworkRulesLoaded })
	if got := networkOf(t, spec); got.Since.Before(flushed.Add(-time.Second)) || len(got.Refused) != 0 {
		t.Errorf("after a removal: since %s, %+v", got.Since, got.Refused)
	}

	// The kernel has no room for more notes of all sites together. The agent would put its own rules in place of these.
	a.signal(t, syscall.SIGTERM)
	small := strings.ReplaceAll(string(readOptional(networkRules)), "size 16384", "size 3")
	write(t, "/root/small.nft", "table inet simple_panel\ndelete table inet simple_panel\n"+small)
	output(t, nft, "-f", "/root/small.nft")
	lost := func() string { return output(t, nft, "list", "set", "inet", "simple_panel", "lost") }
	uid := fmt.Sprint(siteUser(t, spec).Uid)
	connect := func(ports string) {
		asSite(t, spec, "python3 -c \"import socket; print([socket.socket().connect_ex(('127.0.0.1', p)) for p in ("+ports+")])\"")
	}
	connect("25, 3000, 6379")
	if said := lost(); strings.Contains(said, uid) {
		t.Errorf("three have room: %s", said)
	}
	if connect("5432,"); !strings.Contains(lost(), uid+" expires ") {
		t.Errorf("one more: %s", lost())
	}
	output(t, nft, "delete", "table", "inet", "simple_panel")
	startAgent(t)

	// The question before the site is brought back.
	snapshots := siteBackups(t, spec).Snapshots
	mustDelete(t, spec)
	request := api.SiteRestore{Site: spec.Domain, Place: snapshots[0].Place, Snapshot: snapshots[0].ID}
	for _, what := range []string{"read", "remembered"} {
		start := time.Now()
		in, err := call[api.BackupNetwork](t, api.OpBackupNetwork, request)
		if err != nil || !slices.Equal(in.Network.Texts(), spec.Network.Texts()) {
			t.Errorf("%s: %+v, %v", what, in, err)
		}
		t.Logf("%s in %s", what, time.Since(start))
	}
	request.Snapshot = strings.Repeat("ab", 32)
	if _, err := call[api.BackupNetwork](t, api.OpBackupNetwork, request); err == nil || !strings.Contains(err.Error(), "there is no backup") {
		t.Errorf("a backup that is not there: %v", err)
	}
	mustDelete(t, neighbour)
}
