package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A job can wait in the queue of the panel while that and its agent are updated. These are the
// requests of operations that are stored, as version 0.7.0 writes them. They are texts on
// purpose: they must not follow the types of today. A new agent either does what was meant
// then, or refuses it and changes nothing.
const (
	storedSite = `{"Domain":"a.test","User":"sp_a_test_52dcf5","Kind":"php","Aliases":["www.a.test"],"PublicDir":"public","Enabled":true,` +
		`"PHP":{"Version":"8.3","Preset":"general","MemoryMB":256,"UploadMB":64,"MaxExecSec":60,"MaxInputVars":3000,"MaxChildren":5},"Proxy":null,"AnyCertificate":false,` +
		`"Access":{"Redirects":null,"MainDomainOnly":false,"HTTP3":false,"CloudflareOnly":false,"BasicAuth":null,"BlockedIPs":null},"TLS":{"Mode":"selfsigned"},"New":true}`
	storedRef      = `{"Domain":"a.test"}`
	storedDrop     = `{"Site":"a.test","Name":"shop","ID":"%s"}`
	storedRun      = `{"Site":"a.test","ID":1,"Command":"backup"}`
	storedStop     = `{"Site":"a.test","ID":1}`
	storedCron     = `{"Site":"a.test","User":"sp_a_test_52dcf5","Jobs":[{"ID":1,"Schedule":"@daily","Command":"backup","Enabled":true}],"Remove":[]}`
	storedNoCron   = `{"Site":"a.test","User":"sp_a_test_52dcf5","Jobs":null,"Remove":[1]}`
	storedKeys     = `{"Site":"a.test","User":"sp_a_test_52dcf5","Keys":[{"Name":"Jan","Key":"` + keyOfJan + `"}],"Remove":[]}`
	storedNoKeys   = `{"Site":"a.test","User":"sp_a_test_52dcf5","Keys":null,"Remove":["%s"]}`
	storedFirewall = `{"Rules":[{"Port":"3000","Proto":"tcp","From":null,"Note":""}],"Remove":[],"Kept":null}`
	storedPHP      = `{"Version":"8.3"}`
	storedSoap     = `{"Version":"8.3","Extension":"soap"}`
)

// withoutRemove is the end of a request from the field Remove on, which is the last one that says something.
var withoutRemove = regexp.MustCompile(`,"Remove":.*\}$`)

// ask sends a request to the agent as the panel does.
func (s *server) ask(op, req string) error {
	s.t.Helper()
	r := rpc.NewServer(1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.Register(r)
	_, err := r.Answer(s.t.Context(), []byte(`{"op":"`+op+`","req":`+req+`}`))
	return err
}

func TestStoredRequests(t *testing.T) {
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
	// lists is about a request that says what goes. Without that, it is refused: it could mean that all others go.
	lists := func(op, req, missing string, check func(*sshServer) bool) func(t *testing.T) {
		return func(t *testing.T) {
			s := withLists(t)
			keys, before := s.read(sshKeysPath("sp_a_test_52dcf5")), s.snapshot()
			for _, with := range []string{"}", `,"Remove":null}`} {
				err := s.ask(op, withoutRemove.ReplaceAllString(req, with))
				if reported, ok := errors.AsType[*rpc.Error](err); !ok || reported.Code != rpc.CodeInvalid || reported.Message != missing {
					t.Errorf("%s: %v", with, err)
				}
			}
			if !maps.Equal(before, s.snapshot()) || s.read(sshKeysPath("sp_a_test_52dcf5")) != keys || len(s.lines()) > 0 {
				t.Errorf("something was changed, ran %q", s.lines())
			}
			if err := s.ask(op, req); err != nil || !check(s) {
				t.Errorf("%v, or not done", err)
			}
		}
	}
	hasJobs := func(ids ...int64) func(*sshServer) bool {
		return func(s *sshServer) bool {
			jobs, err := s.loadCronJobs("sp_a_test_52dcf5")
			return err == nil && slices.EqualFunc(jobs, ids, func(job api.CronJob, id int64) bool { return job.ID == id })
		}
	}
	hasKeys := func(ola, jan bool) func(*sshServer) bool {
		return func(s *sshServer) bool {
			keys := s.read(sshKeysPath("sp_a_test_52dcf5"))
			return strings.Contains(keys, "Ola") == ola && strings.Contains(keys, "Jan") == jan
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
		api.OpCronApply:    {"a list": lists(api.OpCronApply, storedCron, "it is missing which cron jobs are to go", hasJobs(1, 2)), "one goes": lists(api.OpCronApply, storedNoCron, "it is missing which cron jobs are to go", hasJobs(2))},
		api.OpSSHKeysApply: {"a list": lists(api.OpSSHKeysApply, storedKeys, "it is missing which SSH keys are to go", hasKeys(true, true)), "one goes": lists(api.OpSSHKeysApply, fmt.Sprintf(storedNoKeys, siteKey(t, "Jan", keyOfJan).Key.Fingerprint()), "it is missing which SSH keys are to go", hasKeys(true, false))},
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
			err := s.ask(api.OpFirewallApply, withoutRemove.ReplaceAllString(storedFirewall, "}"))
			if reported, ok := errors.AsType[*rpc.Error](err); !ok || reported.Code != rpc.CodeInvalid || reported.Message != "it is missing which rules are to go" || len(s.rules) != before {
				t.Errorf("%v, rules %q", err, s.rules)
			}
			if err := s.ask(api.OpFirewallApply, storedFirewall); err != nil || !strings.Contains(strings.Join(s.rules, "\n"), "allow 3000/tcp") {
				t.Errorf("%v, rules %q", err, s.rules)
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
