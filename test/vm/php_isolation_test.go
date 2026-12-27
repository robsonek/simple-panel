//go:build vm

package vm

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Check what the kernel gave PHP after the first request. Even sites with the
// same PHP version must have separate users and namespaces.
func TestPHPSiteProcessIsolation(t *testing.T) {
	webServer(t)
	users := map[uint32]string{0: "root"}
	owners := map[string]string{}
	kinds := []string{"pid", "mnt", "ipc"}
	for _, kind := range kinds {
		owners[phpNamespace(t, "1", kind)] = "systemd"
	}
	sites := []api.SiteSpec{phpSpec(t, "one.test", "8.4"), phpSpec(t, "two.test", "8.4")}
	for _, spec := range sites {
		mustApply(t, spec)
	}
	for _, spec := range sites {
		name := spec.Domain.String()
		put(t, spec, "public/index.php", "<?php echo '"+name+"';")
		eventually(t, name+" answers", func() bool {
			a, err := request("http://"+name+"/", nil)
			return err == nil && a.status == 200 && a.body == name
		})

		cred := siteUser(t, spec)
		if previous, ok := users[cred.Uid]; ok {
			t.Errorf("%s shares UID %d with %s", name, cred.Uid, previous)
		}
		users[cred.Uid] = name
		uid, gid := strconv.Itoa(int(cred.Uid)), strconv.Itoa(int(cred.Gid))
		master := property(t, fpmUnit(spec)+".service", "MainPID")
		children, err := os.ReadFile("/proc/" + master + "/task/" + master + "/children")
		if err != nil {
			t.Fatal(err)
		}
		workers := strings.Fields(string(children))
		if len(workers) == 0 {
			t.Fatalf("%s has no PHP worker after serving a request", name)
		}
		entries, err := os.ReadDir("/proc/" + master + "/root/var/www")
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != name || !entries[0].IsDir() {
			t.Errorf("%s sees %v in /var/www, want only its own directory", name, entries)
		}
		for _, kind := range kinds {
			ns := phpNamespace(t, master, kind)
			if previous, ok := owners[ns]; ok {
				t.Errorf("%s shares %s with %s", name, ns, previous)
			}
			owners[ns] = name
			for _, worker := range workers {
				if got := phpNamespace(t, worker, kind); got != ns {
					t.Errorf("%s worker %s has %s, master has %s", name, worker, got, ns)
				}
			}
		}
		for _, pid := range append([]string{master}, workers...) {
			status := processStatus(t, pid)
			for _, group := range status["Groups"] {
				if group != gid {
					t.Errorf("%s PHP process %s has an extra group %s", name, pid, group)
				}
			}
			for key, want := range map[string][]string{
				"Uid": {uid, uid, uid, uid}, "Gid": {gid, gid, gid, gid},
				"CapInh": {"0000000000000000"}, "CapBnd": {"0000000000000000"},
				"CapEff": {"0000000000000000"}, "CapPrm": {"0000000000000000"},
				"CapAmb": {"0000000000000000"}, "NoNewPrivs": {"1"}, "Seccomp": {"2"},
			} {
				if !slices.Equal(status[key], want) {
					t.Errorf("%s PHP process %s has %s %v, want %v", name, pid, key, status[key], want)
				}
			}
		}
	}
}

// Read the privileges of the command itself, after the scripts of the panel
// have started it. Only this site's directory belongs in its /var/www.
func TestSiteBackgroundPrivileges(t *testing.T) {
	webServer(t)
	needCron(t)
	spec := phpSpec(t, "one.test", "8.4")
	mustApply(t, phpSpec(t, "two.test", "8.4"))
	mustApply(t, spec)
	cred := siteUser(t, spec)
	const report = "id -u; id -G; ls -A /var/www; grep -E '^(Cap(Inh|Prm|Eff|Bnd|Amb)|NoNewPrivs|Seccomp):' /proc/self/status; cat /proc/self/cgroup; test ! -e /dev/kmsg && echo no-kmsg"
	want := fmt.Sprintf("%d %d one.test CapInh: 0000000000000000 CapPrm: 0000000000000000 CapEff: 0000000000000000 CapBnd: 0000000000000000 CapAmb: 0000000000000000 NoNewPrivs: 1 Seccomp: 2 0::/ no-kmsg", cred.Uid, cred.Gid)
	applyCron(t, spec, cronJobSpec(t, 1, never, report))
	job := runNow(t, spec, 1)
	if got := strings.Join(strings.Fields(string(job.Output)), " "); job.Last.ExitCode != 0 || got != want {
		t.Errorf("cron job: %q, exit %d, want %q", got, job.Last.ExitCode, want)
	}
	mustSetPrograms(t, spec, []string{"worker 1 " + report + "; exec sleep 300"})
	eventually(t, "the worker reports its privileges", func() bool {
		return strings.Contains(string(programOutput(t, spec, "worker").Output), "no-kmsg")
	})
	if got := strings.Join(strings.Fields(string(programOutput(t, spec, "worker").Output)), " "); got != want {
		t.Errorf("worker: %q, want %q", got, want)
	}
	mustSetPrograms(t, spec, nil, "worker")
}

func phpNamespace(t *testing.T, pid, kind string) string {
	t.Helper()
	ns, err := os.Readlink("/proc/" + pid + "/ns/" + kind)
	if err != nil {
		t.Fatal(err)
	}
	return ns
}
