package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A job can wait in the queue of the panel while that and its agent are updated. These are the
// requests of all operations that are ever stored, as the version wrote them that first came
// with cron jobs and SSH keys. They are texts on purpose: they must not follow the types of
// today. A new agent either does what was meant then, or refuses it and changes nothing.
const (
	storedSite = `{"Domain":"a.test","User":"sp_a_test_52dcf5","Kind":"php","Aliases":["www.a.test"],"PublicDir":"public","Enabled":true,` +
		`"PHP":{"Version":"8.3","Preset":"general","MemoryMB":256,"UploadMB":64,"MaxExecSec":60,"MaxInputVars":3000,"MaxChildren":5},"Proxy":null,"AnyCertificate":false,` +
		`"Access":{"Redirects":null,"MainDomainOnly":false,"HTTP3":false,"CloudflareOnly":false,"BasicAuth":null,"BlockedIPs":null},"TLS":{"Mode":"selfsigned"}}`
	storedRef      = `{"Domain":"a.test"}`
	storedDrop     = `{"Site":"a.test","Name":"shop","ID":"%s"}`
	storedRun      = `{"Site":"a.test","ID":1,"Command":"backup"}`
	storedStop     = `{"Site":"a.test","ID":1}`
	storedCron     = `{"Site":"a.test","User":"sp_a_test_52dcf5","Jobs":[{"ID":1,"Schedule":"@daily","Command":"backup","Enabled":true}]}`
	storedNoCron   = `{"Site":"a.test","User":"sp_a_test_52dcf5","Jobs":null}`
	storedKeys     = `{"Site":"a.test","User":"sp_a_test_52dcf5","Keys":[{"Name":"Jan","Key":"` + keyOfJan + `"}]}`
	storedNoKeys   = `{"Site":"a.test","User":"sp_a_test_52dcf5","Keys":null}`
	storedFirewall = `{"Rules":[{"Port":"3000","Proto":"tcp","From":null,"Note":""}]}`
	storedPHP      = `{"Version":"8.3"}`
	storedSoap     = `{"Version":"8.3","Extension":"soap"}`
)

// ask sends a request to the agent as the panel does.
func (s *server) ask(op, req string) error {
	s.t.Helper()
	r := rpc.NewServer(1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.Register(r)
	_, err := r.Answer(s.t.Context(), []byte(`{"op":"`+op+`","req":`+req+`}`))
	return err
}

func TestStoredRequestsOfTheVersionBefore(t *testing.T) {
	// The site has one job and one key more than those requests name.
	withLists := func(t *testing.T) *sshServer {
		s := newSSHServer(t)
		s.write("/etc/cron.d/.placeholder", "")
		s.write("/usr/bin/php8.3", "")
		if err := s.ask(api.OpSiteApply, storedSite); err != nil {
			t.Fatal(err)
		}
		spec := phpSite(t, "a.test")
		s.mustApplyCron(spec, cronJob(t, 1, "@daily", "backup", true), cronJob(t, 2, "@weekly", "report", true))
		s.mustApplyKeys(spec, siteKey(t, "Ola", keyOfOla), siteKey(t, "Jan", keyOfJan))
		s.reset()
		return s
	}
	refused := func(op, req, tab string) func(t *testing.T) {
		return func(t *testing.T) {
			s := withLists(t)
			keys := s.read(sshKeysPath("sp_a_test_52dcf5"))
			before := s.snapshot()
			for _, req := range []string{req, strings.TrimSuffix(req, "}") + `,"Remove":null}`} {
				err := s.ask(op, req)
				var reported *rpc.Error
				if !errors.As(err, &reported) || reported.Code != rpc.CodeConflict ||
					!strings.HasPrefix(reported.Message, "The panel was updated since this was asked for. Nothing was changed; ask for it again.") || !strings.Contains(reported.Message, "the "+tab+" tab") {
					t.Errorf("%s: %v", req, err)
				}
			}
			if !maps.Equal(before, s.snapshot()) || s.read(sshKeysPath("sp_a_test_52dcf5")) != keys || len(s.lines()) > 0 {
				t.Errorf("something was changed, ran %q", s.lines())
			}
			// The same with the field is an ordinary request.
			if err := s.ask(op, strings.TrimSuffix(req, "}")+`,"Remove":[]}`); err != nil {
				t.Errorf("with an empty list: %v", err)
			}
		}
	}
	succeeds := func(op, req string, prepare func(*sshServer), check func(*sshServer) bool) func(t *testing.T) {
		return func(t *testing.T) {
			s := withLists(t)
			if prepare != nil {
				prepare(s)
			}
			if err := s.ask(op, req); err != nil || !check(s) {
				t.Errorf("%v, or not done: %q", err, s.lines())
			}
		}
	}
	ran := func(command string) func(*sshServer) bool {
		return func(s *sshServer) bool { return strings.Contains(strings.Join(s.lines(), "\n"), command) }
	}
	tests := map[string]map[string]func(t *testing.T){
		api.OpSiteApply: {"": succeeds(api.OpSiteApply, storedSite, nil, func(s *sshServer) bool {
			// Neither the job nor the key that the panel may not know goes with it.
			return strings.Contains(s.read(sshKeysPath("sp_a_test_52dcf5")), "Ola") && strings.Contains(s.read(vhostPath(domain(t, "a.test"))), "www.a.test")
		})},
		api.OpSiteDelete: {"": succeeds(api.OpSiteDelete, storedRef, nil, func(s *sshServer) bool {
			ok, err := s.exists(specPath(domain(t, "a.test")))
			return !ok && err == nil
		})},
		api.OpCronRun: {"": succeeds(api.OpCronRun, storedRun, nil, ran("start --no-block "+cronUnit("sp_a_test_52dcf5", 1)))},
		api.OpCronStop: {"": succeeds(api.OpCronStop, storedStop, func(s *sshServer) { s.running[cronUnit("sp_a_test_52dcf5", 1)] = true },
			ran("stop "+cronUnit("sp_a_test_52dcf5", 1)))},
		api.OpCronApply:    {"a list": refused(api.OpCronApply, storedCron, "Cron"), "the last one": refused(api.OpCronApply, storedNoCron, "Cron")},
		api.OpSSHKeysApply: {"a list": refused(api.OpSSHKeysApply, storedKeys, "SSH"), "the last one": refused(api.OpSSHKeysApply, storedNoKeys, "SSH")},
		api.OpTLSIssue: {"": func(t *testing.T) {
			s := newTLS(t)
			s.running[nginxService] = true
			s.apply(leSite(t, "a.test"))
			s.records["a.test"] = ownAddress
			if err := s.ask(api.OpTLSIssue, storedRef); err != nil {
				t.Error(err)
			}
			s.wantOrders("the stored request", "a.test")
		}},
		api.OpDBDrop: {"": func(t *testing.T) {
			s, m := dbServer(t)
			s.createDB(t, "a.test", "shop", "shop")
			if err := s.ask(api.OpDBDrop, fmt.Sprintf(storedDrop, s.dbDrop(t, "a.test", "shop").ID)); err != nil || m.databases["shop"] {
				t.Errorf("%v, the database is there: %v", err, m.databases["shop"])
			}
		}},
		api.OpFirewallApply: {"": func(t *testing.T) {
			s := newFirewall(t)
			before := len(s.rules)
			var reported *rpc.Error
			if err := s.ask(api.OpFirewallApply, storedFirewall); !errors.As(err, &reported) || !strings.HasPrefix(reported.Message, "The panel was updated since this was asked for. Nothing was changed; ask for it again.") || len(s.rules) != before {
				t.Errorf("%v, rules %q", err, s.rules)
			}
			if err := s.ask(api.OpFirewallApply, strings.TrimSuffix(storedFirewall, "}")+`,"Remove":[]}`); err != nil || !strings.Contains(strings.Join(s.rules, "\n"), "allow 3000/tcp") {
				t.Errorf("with an empty list: %v, rules %q", err, s.rules)
			}
		}},
		api.OpPHPInstall: {"": func(t *testing.T) {
			s := newServer(t)
			f := fakePackages(s)
			if err := s.ask(api.OpPHPInstall, storedPHP); err != nil || !strings.Contains(strings.Join(f.did, "\n"), "install ") {
				t.Errorf("%v, did %q", err, f.did)
			}
		}},
		api.OpPHPExtensionAdd: {"": func(t *testing.T) {
			s, f, _ := extensionServer(t)
			s.modules = "soap"
			if err := s.ask(api.OpPHPExtensionAdd, storedSoap); err != nil || !strings.Contains(strings.Join(f.did, "\n"), "install alone php8.3-soap") {
				t.Errorf("%v, did %q", err, f.did)
			}
		}},
		api.OpPHPExtensionRemove: {"": func(t *testing.T) {
			s, f, _ := extensionServer(t)
			if err := s.ask(api.OpPHPExtensionRemove, storedSoap); err != nil || !strings.Contains(strings.Join(f.did, "\n"), "remove php8.3-soap") {
				t.Errorf("%v, did %q", err, f.did)
			}
		}},
		api.OpPHPRemove: {"": func(t *testing.T) {
			s := newServer(t)
			f := fakePackages(s)
			if err := s.ask(api.OpPHPRemove, storedPHP); err != nil || !strings.Contains(strings.Join(f.did, "\n"), "remove ") {
				t.Errorf("%v, did %q", err, f.did)
			}
		}},
	}
	for op, variants := range tests {
		for name, test := range variants {
			t.Run(strings.TrimSpace(op+" "+name), test)
		}
	}
	if !json.Valid([]byte(storedSite)) {
		t.Error("the stored site is no JSON")
	}
}
