package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// readingServer has systemd-run answer with what the command of the panel would write.
func readingServer(s *server) (runs *int) {
	runs = new(int)
	before := s.Handle
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path != systemdRun || !slices.Contains(c.Args, "--unit="+readingUnit) {
			return before(c)
		}
		*runs++
		var req api.SiteRestore
		for _, arg := range c.Args {
			switch name, value, _ := strings.Cut(arg, "="); name {
			case "--site":
				req.Site = domain(s.t, value)
			case "--from":
				req.Place = value
			case "--snapshot":
				req.Snapshot = value
			}
		}
		network, err := s.NetworkInBackup(s.t.Context(), req)
		if err != nil {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: systemdRun, Code: 1, Stderr: "2026/12/27 INFO something\nsimple-panel backup network: " + plain(err) + "\n"}
		}
		data, err := json.Marshal(network)
		return sysrun.Result{Stdout: string(data) + "\n"}, err
	}
	return runs
}

func TestTheNetworkInABackup(t *testing.T) {
	s, r, _ := backupServer(t)
	n := &netKernel{server: s}
	n.run = n
	n.write(nftProgram, "")
	n.write(portRange, "32768\t60999\n")
	n.write("/proc/net/tcp", "")
	n.ssh = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == systemctl {
			return sysrun.Result{Stdout: "ActiveState=inactive\n"}, nil
		}
		return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\n"}, nil
	}
	n.write(SetupPath, `{"Finished": true}`)
	spec := closedSpec(phpSite(t, "a.test"), ports(t, "4000", "300"), networks(t, "10.0.0.5 5432"))
	s.backUp(t)
	n.mustRequest(spec)
	s.backUp(t)
	snapshots := r.repos[localAddress].snapshots
	var ids []string
	for _, snap := range snapshots {
		if snap.host == "a.test" {
			ids = append(ids, snap.ID)
		}
	}
	n.apply(proxySite(t, "app.test", "http://127.0.0.1:4000"))

	s.reset()
	runs := readingServer(s)
	got, err := s.backupNetwork(t.Context(), siteRestore(t, ids[1]), quiet)
	if err != nil || !slices.Equal(got.Network.Texts(), spec.Network.Texts()) || !got.Network.Closed || len(got.Unknown) != 0 {
		t.Errorf("%+v, %v", got, err)
	}
	if text, want := useOf(t, got.Ports), `[{"Port":"300","Use":{}},{"Port":"4000","Use":{"TargetOf":["app.test"]}}]`; text != want {
		t.Errorf("%s, want %s", text, want)
	}
	i := slices.IndexFunc(s.lines(), func(line string) bool { return strings.HasPrefix(line, systemdRun) })
	golden(t, "backup-network.args", []byte(strings.ReplaceAll(strings.ReplaceAll(s.lines()[i], ids[1], "ID"), " --", "\n--")+"\n"))

	// The first one is from before the site was closed.
	if got, err := s.backupNetwork(t.Context(), siteRestore(t, ids[0]), quiet); err != nil || got.Network.Closed || got.Ports == nil {
		t.Errorf("%+v, %v", got, err)
	}
	// A backup does not change, so nobody reads it twice. What is at the ports can be something else by now.
	if err := s.delete(proxySite(t, "app.test", "http://127.0.0.1:4000")); err != nil {
		t.Fatal(err)
	}
	*runs = 0
	if got, err := s.backupNetwork(t.Context(), siteRestore(t, ids[1]), quiet); err != nil || *runs != 0 || len(got.Ports) != 2 || got.Ports[1].Use.TargetOf != nil {
		t.Errorf("%+v, %v, %d runs", got, err, *runs)
	}

	_, err = s.backupNetwork(t.Context(), siteRestore(t, strings.Repeat("ab", 32)), quiet)
	if err == nil || !strings.HasSuffix(err.Error(), "the backup cannot be read: there is no backup "+strings.Repeat("ab", 32)+" of a.test") {
		t.Errorf("a backup that is not there: %v", err)
	}
	other := siteRestore(t, ids[1])
	other.Site = domain(t, "b.test")
	if _, err := s.backupNetwork(t.Context(), other, quiet); err == nil {
		t.Error("another site was told")
	}
	other.Snapshot = "latest"
	_, err = s.backupNetwork(t.Context(), other, quiet)
	wantErr(t, err, rpc.CodeInvalid)
}

func TestWhatIsNoAnswerAboutABackup(t *testing.T) {
	s, _, _ := backupServer(t)
	answer := ""
	s.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if _, fails := s.fail["systemd-run"]; c.Path == systemdRun && !fails {
			return sysrun.Result{Stdout: answer}, nil
		}
		return s.handle(c)
	}
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.fail["systemd-run"] = "Failed to start transient service unit: Unit simple-panel-read-backup.service was already loaded or has a fragment file."
	_, err := s.backupNetwork(t.Context(), siteRestore(t, strings.Repeat("ab", 32)), quiet)
	wantErr(t, err, rpc.CodeConflict)
	clear(s.fail)
	for _, answer = range []string{"", "{", `{"Closed":false,"Ports":["80"]}`, `{"Closed":true,"Ports":["0"]}`} {
		if got, err := s.backupNetwork(t.Context(), siteRestore(t, strings.Repeat("ab", 32)), quiet); err == nil {
			t.Errorf("%q was taken for %+v", answer, got)
		}
	}
	answer = `{"Closed":false}`
	for i := range maxBackupReads - 5 {
		if _, err := s.backupNetwork(t.Context(), siteRestore(t, strings.Repeat("ab", 31)+string("0123456789abcdef"[i/16])+string("0123456789abcdef"[i%16])), quiet); err != nil {
			t.Fatal(err)
		}
	}
	_, err = s.backupNetwork(t.Context(), siteRestore(t, strings.Repeat("cd", 32)), quiet)
	wantErr(t, err, rpc.CodeConflict)
}

func TestReadingABackupHasAnEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		s.run = sysrunFunc(func(ctx context.Context, _ sysrun.Cmd) (sysrun.Result, error) {
			<-ctx.Done()
			return sysrun.Result{}, ctx.Err()
		})
		began := time.Now()
		for range 2 { // the second one waits for the first
			go func() {
				_, err := s.backupNetwork(t.Context(), siteRestore(t, strings.Repeat("cd", 32)), quiet)
				if took := time.Since(began); err == nil || !strings.Contains(err.Error(), "within a minute") || took != api.BackupNetworkWait {
					t.Errorf("%v, after %s", err, took)
				}
			}()
		}
		time.Sleep(2 * api.BackupNetworkWait)
	})
}
