package web

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/store"
)

const (
	keyOfOla = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUXMSOKz6vfnEt3hYZDPUmHmxsRTTFi+/dt6ffZ6lz"
	keyOfJan = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE3dLtrRaUJ/1hTAKl/OxpQ9Tx5N4eBYBnnNYRP2ztWT"
	printOla = "SHA256:TJ8gFokW3I2IWtrVwqn/8+BsULVKpfsVp7cFEdUY/Ss"
)

// sshPanel is a sitesPanel whose agent knows about SSH keys.
type sshPanel struct {
	*panel
	keysState api.SSHKeysStatus
	keysErr   error
	port      int
	ssh       api.SSHStatus // but for its port
}

func newSSHPanel(t *testing.T) *sshPanel {
	t.Helper()
	p := &sshPanel{panel: sitesPanel(t), port: 22, keysState: api.SSHKeysStatus{Closed: true}}
	p.setAgent(func(op string, req json.RawMessage, _ rpc.Progress) (any, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch op {
		case api.OpPHPList:
			return api.PHPList{Versions: []ident.PHPVersion{version("8.4")}}, nil
		case api.OpSiteStatus:
			return p.siteState(req), nil
		case api.OpServerStatus:
			status := p.ssh
			status.Port = p.port
			return api.ServerStatus{SSH: status}, nil
		case api.OpSSHKeysStatus:
			return p.keysState, p.keysErr
		case api.OpDBList:
			return api.DBList{}, nil
		}
		return nil, nil
	})
	return p
}

func (p *sshPanel) onServer(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func (p *sshPanel) open(name string, fields ...string) (store.Site, string) {
	p.t.Helper()
	site := p.activeSite(name, fields...)
	return site, sitePath(site) + "/ssh"
}

func (p *sshPanel) keys(site store.Site) store.SSHKeyList {
	p.t.Helper()
	list, err := p.Store.SSHKeys(p.t.Context(), site.ID)
	if err != nil {
		p.t.Fatal(err)
	}
	return list
}

func (p *sshPanel) lastJob() (store.Job, string) {
	p.t.Helper()
	jobs, err := p.Store.RecentJobs(p.t.Context(), 1)
	if err != nil || len(jobs) != 1 {
		p.t.Fatal(jobs, err)
	}
	return jobs[0], string(jobs[0].Payload)
}

// add adds a key, which the server then has.
func (p *sshPanel) add(path, name, key string) {
	p.t.Helper()
	res := p.confirmed(p.get(path), path, "key_name", name, "public_key", key)
	if res.StatusCode != 303 {
		p.t.Fatalf("add: %d %s", res.StatusCode, res.text())
	}
	p.finish(store.JobSucceeded, "")
	parsed, err := ident.ParseSSHKey(key)
	if err != nil {
		p.t.Fatal(err)
	}
	p.onServer(func() {
		p.keysState.Closed = false
		p.keysState.Keys = append(p.keysState.Keys, api.PresentKey{ID: parsed.Fingerprint(), Name: name})
	})
}

func TestSSHTabOfEveryKindOfSite(t *testing.T) {
	for _, fields := range [][]string{
		{"kind", "static"},
		{"kind", "php"},
		{"kind", "proxy", "proxy", "http://127.0.0.1:3000"},
	} {
		p := newSSHPanel(t)
		site, path := p.open("a.example", fields...)
		page := p.get(path)
		if page.StatusCode != 200 {
			t.Fatalf("%v: %d", fields, page.StatusCode)
		}
		if overview := p.get(sitePath(site)); !strings.Contains(overview.body, `href="`+path+`"`) {
			t.Errorf("%v: no tab", fields)
		}
		user := site.Spec.User.String()
		wantText(t, "commands", page, "This site has no SSH key, so nobody can log in",
			"ssh "+user+"@example.com", "sftp "+user+"@example.com")
	}
}

// The browser has reached the server under this name, unlike the domain of the
// site, which may not even point here yet.
func TestSSHCommandsNameTheServer(t *testing.T) {
	p := newSSHPanel(t)
	p.port = 2222
	site, path := p.open("a.example")
	user := site.Spec.User.String()
	for host, want := range map[string][]string{
		"panel.example.com:8443": {"ssh -p 2222 " + user + "@panel.example.com", "sftp -P 2222 " + user + "@panel.example.com", "ssh -p 2222 -N -L 3307:127.0.0.1:3306 " + user + "@panel.example.com"},
		"panel.example.com":      {"ssh -p 2222 " + user + "@panel.example.com"},
		"[2001:db8::2]":          {"ssh -p 2222 " + user + "@2001:db8::2"},
		"203.0.113.7:8443":       {"ssh -p 2222 " + user + "@203.0.113.7"},
		"[2001:db8::1]:8443":     {"ssh -p 2222 " + user + "@2001:db8::1", "sftp -P 2222 " + user + "@[2001:db8::1]"},
		"$(reboot):8443":         {"@SERVER"},
	} {
		for _, page := range []string{path, sitePath(site) + "/databases"} {
			r := httptest.NewRequestWithContext(t.Context(), "GET", page, nil)
			r.Host = host
			res := p.send(r)
			if strings.Contains(res.body, "reboot") {
				t.Errorf("%s: the name was not checked", host)
			}
			if page == path {
				want = slices.DeleteFunc(slices.Clone(want), func(s string) bool { return strings.Contains(s, "-L") }) // which the other tab has
			} else {
				_, name, _ := strings.Cut(want[0], "@")
				values := "Server " + name + " Copy Port 2222 Copy User " + user + " Copy"
				if want = want[len(want)-1:]; !strings.Contains(want[0], "-L") {
					want = nil
				}
				want = append(slices.Clone(want), values)
			}
			wantText(t, host+" "+page, res, want...)
		}
	}
}

// The tab Databases says about SSH what the tab SSH says.
func TestDatabasesTabTellsHowToGetIn(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	const (
		noKey   = "This site has no SSH key yet."
		withKey = "Sign in with one of the keys on the tab SSH ."
		unknown = "It is not known right now whether anybody can log in to this site through SSH."
		problem = "There is a problem with SSH for this site. The tab SSH says what it is."
		bench   = "MySQL Workbench takes the port after the server: server:port ."
		noPort  = "It is not known at which port SSH can be reached now. If that is not 22, enter the right one."
	)
	says := func(name string, want ...string) {
		t.Helper()
		page := p.get(sitePath(site) + "/databases")
		for _, sentence := range []string{noKey, withKey, unknown, problem, noPort, bench} {
			if got := strings.Contains(page.text(), sentence); got != slices.Contains(want, sentence) {
				t.Errorf("%s: %q is there: %t", name, sentence, got)
			}
		}
		if !slices.Contains(want, unknown) && !belowHeader(t, page).hasLink(path) {
			t.Errorf("%s: no way to the tab SSH", name)
		}
		wantText(t, name, page, "-N -L 3307:127.0.0.1:3306 "+site.Spec.User.String()+"@example.com")
	}
	says("without a key", noKey)
	p.onServer(func() { p.keysErr = rpc.Failed("no", nil) })
	says("nobody knows", unknown)
	p.onServer(func() {
		p.keysErr = nil
		p.keysState.Keys = []api.PresentKey{{ID: "SHA256:1", Name: "robot"}}
	})
	says("only the server has a key", withKey)
	p.onServer(func() { p.keysState.Keys = nil })
	p.add(path, "Ola", keyOfOla)
	says("with a key", withKey)
	p.onServer(func() { p.keysState.Problem = "sshd does not read the rules for sites" })
	says("it is not ready", problem)
	p.onServer(func() { p.keysState.Problem, p.keysState.Keys = "", nil })
	says("the server lacks the key", problem)
	p.onServer(func() {
		p.keysState.Keys = []api.PresentKey{{ID: printOla, Name: "Ola"}}
		p.ssh.OtherPort = true
	})
	says("it may be at another port", withKey, noPort, bench)
	p.onServer(func() { p.ssh.OtherPort, p.port = false, 2222 })
	says("at another port", withKey, bench)
}

func TestAddAnSSHKey(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	page := p.get(path)
	jobs := p.jobs()
	private := "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ\n-----END OPENSSH PRIVATE KEY-----"
	for _, tt := range []struct{ name, keyName, key, field, want string }{
		{"no key", "x", " ", "public_key", "Paste"},
		{"nonsense", "x", "hello", "public_key", "not a public key"},
		{"options", "x", `command="/bin/sh" ` + keyOfOla, "public_key", "options"},
		{"two keys", "x", keyOfOla + "\n" + keyOfJan, "public_key", "single line"},
		{"a private key", "x", private, "public_key", "private key"},
		{"no name anywhere", "", keyOfOla, "key_name", "Enter a name"},
		{"a bad name", "a\u202eb", keyOfOla, "key_name", "formatting"},
		{"a long name", strings.Repeat("a", 65), keyOfOla, "key_name", "64"},
		{"a bad comment", "", keyOfOla + " a\u202eb", "key_name", "formatting"},
	} {
		res := p.change(page, path, "key_name", tt.keyName, "public_key", tt.key)
		if res.StatusCode != 422 || !strings.Contains(res.errorAt(tt.field), tt.want) {
			t.Errorf("%s: %d, error %q", tt.name, res.StatusCode, res.errorAt(tt.field))
		}
		if strings.Contains(res.body, "b3BlbnNz") {
			t.Errorf("%s: the page repeats a private key", tt.name)
		}
		if tt.name == "options" && res.form(path).Get("key_name") != "x" {
			t.Errorf("%s: the form lost the name", tt.name)
		}
	}
	if p.jobs() != jobs {
		t.Fatal("a refused form made a job")
	}

	// The comment is the name of a key without one.
	res := p.change(page, path, "key_name", "", "public_key", "  "+keyOfOla+" ola@laptop\n")
	wantText(t, "the question", res, "lets the SSH key "+printOla+" (ED25519) in to a.example as the user "+site.Spec.User.String()+". Its name is \"ola@laptop\".",
		"Whoever has it can change all files of the site, read the passwords in them and run programs, until the key is deleted here. Another password for the panel does not end that.")
	if p.jobs() != jobs || len(p.keys(site).Keys) != 0 {
		t.Fatal("a key without a code")
	}
	// A wrong code keeps the question with everything in it.
	wrong := res.form(path)
	wrong.Set(codeField, "123456")
	if again := p.submit(path, wrong); again.StatusCode != 422 || again.form(path).Get("public_key") != res.form(path).Get("public_key") || !strings.HasPrefix(again.errorAt(codeField), "Wrong code") {
		t.Errorf("a wrong code: %d %q", again.StatusCode, again.errorAt(codeField))
	}
	question := res
	res = p.confirm(res)
	job, payload := p.lastJob()
	if !res.redirectsTo(fmt.Sprintf("/jobs/%d", job.ID)) || job.Op != api.OpSSHKeysApply {
		t.Fatalf("%d %q, job %+v", res.StatusCode, res.Header.Get("Location"), job)
	}
	var req api.SSHKeysApply
	if err := json.Unmarshal([]byte(payload), &req); err != nil || len(req.Keys) != 1 || req.Keys[0].Name != "ola@laptop" || req.Keys[0].Key.String() != keyOfOla ||
		req.Site != site.Spec.Domain || req.User != site.Spec.User {
		t.Errorf("request %s, %v", payload, err)
	}
	p.wantAudit(fmt.Sprintf("admin | sshkeys.apply | a.example SSH key added: ola@laptop (%s) | %s | queued as job %d", printOla, clientIP, job.ID))
	waiting := p.get(path)
	wantText(t, "waiting", waiting, "being changed on the server", "ola@laptop", printOla, "ED25519")
	if !strings.Contains(waiting.body, fmt.Sprintf(`hx-get="%s/wait?job=%d"`, path, job.ID)) {
		t.Error("the page does not wait for the job")
	}

	// An old form keeps what was typed.
	res = p.change(page, path, "key_name", "Jan", "public_key", keyOfJan)
	if form := res.form(path); res.StatusCode != 409 || form.Get("key_name") != "Jan" || form.Get("public_key") != keyOfJan {
		t.Errorf("an old form: %d %v", res.StatusCode, form)
	}
	if res := p.confirm(question); res.StatusCode != 409 || len(p.keys(site).Keys) != 1 {
		t.Errorf("an old question: %d", res.StatusCode)
	}
	// The same key once more.
	res = p.change(p.get(path), path, "key_name", "again", "public_key", keyOfOla+" other")
	if res.StatusCode != 422 || !strings.Contains(res.errorAt("public_key"), "ola@laptop") {
		t.Errorf("a duplicate: %d %q", res.StatusCode, res.errorAt("public_key"))
	}

	p.finish(store.JobFailed, "the SSH server is not installed")
	failed := p.get(path)
	wantText(t, "failed", failed, "failed", "the SSH server is not installed")
	if done := p.get(fmt.Sprintf("/jobs/%d", job.ID)); !strings.Contains(done.body, `href="`+path+`"`) {
		t.Error("the job page does not lead back")
	}
	res = p.submit(path+"/apply", failed.form(path+"/apply"))
	wantText(t, "the question", res, "Let in as well: "+printOla+", which the panel has and the server lacks at present. Its name is \"ola@laptop\".")
	if res = p.confirm(res); res.StatusCode != 303 {
		t.Fatalf("apply again: %d %s", res.StatusCode, res.text())
	}
	if job, again := p.lastJob(); job.Op != api.OpSSHKeysApply || again != payload {
		t.Errorf("apply again: %+v %s", job, again)
	}
}

// A private key that somebody pastes by mistake must not come back, whatever the form
// is refused for.
func TestNoPageRepeatsAPrivateKey(t *testing.T) {
	const secret = "b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ"
	openSSH := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + secret + "\n-----END OPENSSH PRIVATE KEY-----"
	putty := "PuTTY-User-Key-File-3: ssh-ed25519\nPrivate-Lines: 1\n" + secret
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	page := p.get(path)
	check := func(name string, status int) {
		t.Helper()
		for _, key := range []string{openSSH, putty} {
			for field, other := range map[string]string{"public_key": "key_name", "key_name": "public_key"} {
				res := p.change(page, path, field, key, other, "")
				if res.StatusCode != status || strings.Contains(res.body, secret) || !strings.Contains(res.errorAt(field), "private key") {
					t.Errorf("%s: %d, error at %s %q, repeated: %v", name, res.StatusCode, field, res.errorAt(field), strings.Contains(res.body, secret))
				}
			}
		}
	}
	check("a form that can be used", 422)
	p.add(path, "Ola", keyOfOla)
	check("an old form", 409)

	page = p.get(path)
	if _, err := p.Store.DeleteSite(t.Context(), site.ID, p.site().Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	check("a locked form", 409)
}

func TestSSHTabComparesWithTheServer(t *testing.T) {
	p := newSSHPanel(t)
	_, path := p.open("a.example")
	p.add(path, "Ola", keyOfOla)
	page := p.get(path)
	if strings.Contains(page.body, `action="`+path+`/apply"`) || strings.Contains(page.text(), "ot on the server") {
		t.Errorf("all is well, but: %s", page.text())
	}
	p.onServer(func() {
		p.keysState.Problem = `the SSH server does not let the user in: x has the line "AllowUsers <admin>"`
	})
	wantText(t, "problem", p.get(path), `The SSH server does not let the user in: x has the line "AllowUsers <admin>"`)

	if limited := p.get(path); strings.Contains(limited.body, `action="`+path+`/apply"`) {
		t.Errorf("applying the keys would not help: %s", limited.text())
	}
	p.onServer(func() {
		p.keysState.Problem, p.keysState.Repairable = "/etc/simple-panel/ssh/session is missing. Apply the keys again.", true
	})
	broken := p.get(path)
	wantText(t, "a problem that the panel can mend", broken, "session is missing. Apply the keys again.")
	if strings.Contains(broken.text(), "ot on the server") {
		t.Errorf("the keys are there: %s", broken.text())
	}
	if res := p.agree(p.submit(path+"/apply", broken.form(path+"/apply"))); res.StatusCode != 303 {
		t.Errorf("apply: %d %s", res.StatusCode, res.text())
	}
	if waiting := p.get(path); strings.Contains(waiting.body, `action="`+path+`/apply"`) {
		t.Errorf("offered while it is being applied: %s", waiting.text())
	}
	p.wantSessionToEnd(polledEvery2s(t, p.get(path)))
	p.signIn()
	p.finish(store.JobSucceeded, "")

	p.onServer(func() { p.keysState = api.SSHKeysStatus{} })
	missing := p.get(path)
	wantText(t, "missing", missing, "The server does not have all SSH keys that the panel lists", "Not on the server")
	missing.form(path + "/apply")

	p.onServer(func() {
		p.keysState.Keys = []api.PresentKey{{ID: printOla, Name: "Ola"}, {ID: "SHA256:other", Name: "robot"}}
	})
	more := p.get(path)
	wantText(t, "more", more, "The panel does not know one of these keys", "Only on the server", "robot", "SHA256:other")
	if strings.Contains(more.body, `action="`+path+`/apply"`) {
		t.Error("applying the keys again would not change that")
	}
	unlisted := path + "/unlisted/delete"
	question := p.submit(unlisted, more.form(unlisted))
	wantText(t, "the question", question, "Only the server has the SSH key SHA256:other of a.example. This deletes it, so nobody can log in with it any more. Its name there is \"robot\".", "sessions of the site end")
	if res := p.confirm(question); res.StatusCode != 303 {
		t.Fatalf("delete: %d %s", res.StatusCode, res.text())
	}
	if job, payload := p.lastJob(); job.Op != api.OpSSHKeysApply || !strings.Contains(payload, `"Remove":["SHA256:other"]`) || !strings.Contains(payload, "Ola") {
		t.Errorf("request %s", payload)
	}
	p.finish(store.JobSucceeded, "")
	for _, key := range []string{printOla, "SHA256:nobody", ""} {
		if res := p.post(unlisted, "ssh_version", p.get(path).form(unlisted).Get("ssh_version"), "key", key); res.StatusCode != 404 {
			t.Errorf("key %q: %d", key, res.StatusCode)
		}
	}

	p.setAgent(func(string, json.RawMessage, rpc.Progress) (any, error) { return nil, rpc.Failed("x", nil) })
	wantText(t, "no agent", p.get(path), "Ola", "could not check", "So it is not known who can log in to this site", "Whoever gets in with one of these keys")
}

func TestDeleteAnSSHKey(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	p.add(path, "Ola <b>", keyOfOla)
	p.add(path, "Jan", keyOfJan)
	id := p.keys(site).Keys[0].ID
	action := fmt.Sprintf("%s/%d/delete", path, id)
	res := p.submit(action, p.get(path).form(action))
	if res.StatusCode != 200 || len(p.keys(site).Keys) != 2 {
		t.Fatalf("without a code: %d %s", res.StatusCode, res.text())
	}
	wantText(t, "confirmation", res, "Ola <b>", printOla, "sessions of the site end")
	confirmed := res.form(action)
	confirmed.Set(codeField, p.code())
	if res = p.submit(action, confirmed); res.StatusCode != 303 {
		t.Fatalf("delete: %d %s", res.StatusCode, res.text())
	}
	job, payload := p.lastJob()
	if strings.Contains(payload, "Ola") || !strings.Contains(payload, "Jan") {
		t.Errorf("request %s", payload)
	}
	p.wantAudit(fmt.Sprintf("admin | sshkeys.apply | a.example SSH key deleted: Ola <b> (%s) | %s | queued as job %d", printOla, clientIP, job.ID))

	// Neither of another site nor twice.
	_, other := p.open("b.example")
	last := p.keys(site).Keys[0].ID
	for _, gone := range []string{action, fmt.Sprintf("%s/%d/delete", other, last), path + "/x/delete"} {
		if res := p.post(gone, "ssh_version", "0"); res.StatusCode != 404 {
			t.Errorf("%s: %d", gone, res.StatusCode)
		}
	}
	if !slices.ContainsFunc(p.keys(site).Keys, func(k store.SSHKey) bool { return k.ID == last }) {
		t.Error("the other key is gone")
	}
}

func TestAtMostFiftySSHKeys(t *testing.T) {
	p := newSSHPanel(t)
	site, path := p.open("a.example")
	page := p.get(path)
	version := int64(0)
	for i := range api.MaxSSHKeys {
		var err error
		if version, err = p.Store.AddSSHKey(t.Context(), site.ID, version, numberedKey(t, i), "Add", 0, p.time); err != nil {
			t.Fatal(err)
		}
	}
	full := p.get(path)
	wantText(t, "full", full, "50 keys")
	if strings.Contains(full.body, `id="public_key"`) {
		t.Error("a form for one more")
	}
	res := p.change(page, path, "key_name", "x", "public_key", keyOfOla, "ssh_version", fmt.Sprint(version))
	if res.StatusCode != 409 || !strings.Contains(res.text(), "50") {
		t.Errorf("one too many: %d %s", res.StatusCode, res.text())
	}
}

func TestSSHKeysOfASiteThatIsBeingDeleted(t *testing.T) {
	p := newSSHPanel(t)
	_, path := p.open("a.example")
	page := p.get(path)
	current := p.site()
	if _, err := p.Store.DeleteSite(t.Context(), current.ID, current.Version(), "Delete", 0, p.time); err != nil {
		t.Fatal(err)
	}
	jobs := p.jobs()
	res := p.change(page, path, "key_name", "x", "public_key", keyOfOla)
	if res.StatusCode != 409 || p.jobs() != jobs {
		t.Errorf("during the deletion: %d", res.StatusCode)
	}
	wantText(t, "during the deletion", res, "The site is being deleted")
}

// numberedKey returns a key of its own for each number.
func numberedKey(t *testing.T, n int) api.SSHKey {
	t.Helper()
	private := ed25519.NewKeyFromSeed(slices.Repeat([]byte{byte(n)}, ed25519.SeedSize))
	public, err := ssh.NewPublicKey(private.Public())
	if err != nil {
		t.Fatal(err)
	}
	key, err := ident.ParseSSHKey(string(ssh.MarshalAuthorizedKey(public)))
	if err != nil {
		t.Fatal(err)
	}
	return api.SSHKey{Name: fmt.Sprintf("key %d", n), Key: key}
}
