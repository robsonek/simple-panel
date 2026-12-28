package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sshd"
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
	n.write("/proc/net/udp", "")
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
	s.backUp(t)
	app := api.SiteRestore{Site: domain(t, "app.test"), Place: api.BackupLocal}
	for _, snap := range r.repos[localAddress].snapshots {
		if snap.host == "app.test" {
			app.Snapshot = snap.ID
		}
	}

	s.reset()
	runs := readingServer(s)
	got, err := s.backupNetwork(t.Context(), siteRestore(t, ids[1]), quiet)
	if err != nil || !slices.Equal(got.Network.Texts(), spec.Network.Texts()) || !got.Network.Closed || len(got.Unknown) != 0 {
		t.Errorf("%+v, %v", got, err)
	}
	if text, want := useOf(t, got.Ports), `[{"Port":"300","Use":{}},{"Port":"4000","Use":{"TargetOf":["app.test"],"OtherSite":true}}]`; text != want {
		t.Errorf("%s, want %s", text, want)
	}
	if text, want := useOf(t, got.Networks), `[{"Network":{"Network":"10.0.0.5/32","Port":"5432"},"Use":{}}]`; text != want || got.Target != nil {
		t.Errorf("%s, want %s, target %v", text, want, got.Target)
	}
	i := slices.IndexFunc(s.lines(), func(line string) bool { return strings.HasPrefix(line, systemdRun) })
	golden(t, "backup-network.args", []byte(strings.ReplaceAll(strings.ReplaceAll(s.lines()[i], ids[1], "ID"), " --", "\n--")+"\n"))

	if got, err := s.backupNetwork(t.Context(), app, quiet); err != nil || got.Target == nil || got.Target.String() != "http://127.0.0.1:4000" {
		t.Errorf("a proxy site: %+v, %v", got, err)
	}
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

// readBackup answers for the command that reads one.
func readBackup(s *server, answer func(ctx context.Context) (string, error)) (runs, stops *int) {
	runs, stops = new(int), new(int)
	s.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
		switch {
		case c.Path == systemdRun:
			*runs++
			said, err := answer(ctx)
			return sysrun.Result{Stdout: said}, err
		case c.Path == systemctl && slices.Equal(c.Args, []string{"stop", readingUnit}):
			*stops++
			return sysrun.Result{}, ctx.Err()
		}
		return s.Run(ctx, c)
	})
	return runs, stops
}

// snapshotOf is the ID of a backup of which nobody has to know more.
func snapshotOf(i int) string { return fmt.Sprintf("%064x", i) }

func TestWhatIsNoAnswerAboutABackup(t *testing.T) {
	s, _, _ := backupServer(t)
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	answer := ""
	runs, _ := readBackup(s, func(context.Context) (string, error) { return answer, nil })
	for _, answer = range []string{"", "{", "{}", `{"Closed":false}`, `{"Network":{"Closed":false,"Ports":["80"]}}`, `{"Network":{"Closed":true,"Ports":["0"]}}`} {
		if got, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(0)), quiet); err == nil {
			t.Errorf("%q was taken for %+v", answer, got)
		}
	}
	answer = `{"Network":{"Closed":false}}`
	for i := *runs; i < maxBackupReads; i++ {
		if _, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(i)), quiet); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(1000)), quiet)
	wantErr(t, err, rpc.CodeConflict)
	// What was read before is no start, and the memory for it has an end.
	*runs = 0
	if _, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(maxBackupReads-1)), quiet); err != nil || *runs != 0 {
		t.Errorf("%v, %d runs", err, *runs)
	}
	now = now.Add(time.Hour)
	for i := range rememberedNetworks {
		now = now.Add(2 * time.Minute)
		if _, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(2000+i)), quiet); err != nil || len(s.backupNetworks) > rememberedNetworks {
			t.Fatalf("%v, %d are remembered", err, len(s.backupNetworks))
		}
	}
}

// An agent before this one has ended while a backup was read. Nobody waits for that any more.
func TestAReadingThatIsLeftBehind(t *testing.T) {
	s, _, _ := backupServer(t)
	first := true
	runs, stops := readBackup(s, func(context.Context) (string, error) {
		if first {
			first = false
			return "", &sysrun.ExitError{Cmd: systemdRun, Code: 1, Stderr: "Failed to start transient service unit: Unit " + readingUnit + " was already loaded or has a fragment file."}
		}
		return `{"Network":{"Closed":true}}`, nil
	})
	if got, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(1)), quiet); err != nil || !got.Network.Closed || *runs != 2 || *stops != 1 {
		t.Errorf("%+v, %v, %d runs, %d stops", got, err, *runs, *stops)
	}
}

func TestReadingABackupHasAnEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		at, most := 0, 0
		runs, stops := readBackup(s, func(ctx context.Context) (string, error) {
			at++
			most = max(most, at)
			defer func() { at-- }()
			<-ctx.Done()
			return "", ctx.Err()
		})
		var mu sync.Mutex
		said := map[string]int{}
		var all sync.WaitGroup
		for i := range 3 { // the others wait for the first
			all.Go(func() {
				began := time.Now()
				_, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(i)), quiet)
				if err == nil {
					t.Error("there is an answer")
					return
				}
				mu.Lock()
				defer mu.Unlock()
				said[err.Error()+" after "+time.Since(began).String()]++
			})
		}
		all.Wait()
		if said["failed: the backup could not be read in time, because its place answers too slowly after 1m0s"] != 1 || said["conflict: other backups are being read right now, one after the other. Try again in a minute after 30s"] != 2 || most != 1 || *runs != 1 || *stops != 1 {
			t.Errorf("%v, %d at once, %d runs, %d stops", said, most, *runs, *stops)
		}
	})
}

// Whoever looks at another backup does not wait for the one before, and is not counted twice.
func TestWhoeverHasLeftWantsNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		var quick atomic.Bool
		runs, stops := readBackup(s, func(ctx context.Context) (string, error) {
			if !quick.Load() {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return `{"Network":{"Closed":true}}`, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(3*time.Second, func() { quick.Store(true); cancel() })
		began := time.Now()
		if _, err := s.backupNetwork(ctx, siteRestore(t, snapshotOf(1)), quiet); err == nil {
			t.Error("there is an answer")
		}
		if got, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(2)), quiet); err != nil || !got.Network.Closed || time.Since(began) != 3*time.Second || *runs != 2 || *stops != 1 {
			t.Errorf("%+v, %v after %s, %d runs, %d stops", got, err, time.Since(began), *runs, *stops)
		}
	})
}

// Two ask for the same backup at the same time.
func TestTheSameBackupIsReadOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		runs, _ := readBackup(s, func(context.Context) (string, error) {
			time.Sleep(time.Second)
			return `{"Network":{"Closed":true}}`, nil
		})
		var all sync.WaitGroup
		for range 5 {
			all.Go(func() {
				if _, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(1)), quiet); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
		if *runs != 1 {
			t.Errorf("%d runs", *runs)
		}
	})
}

// Who is at the ports is found out after a backup was read, however long that has taken, and this has an end as well.
func TestWhoIsThereHasItsOwnTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := backupServer(t)
		s.apply(proxySite(t, "app.test", "http://app.internal:3000"))
		s.write("/proc/net/tcp", "")
		s.write("/proc/net/udp", "")
		s.lookup = func(ctx context.Context, _ string) ([]netip.Addr, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		s.run = sysrunFunc(func(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
			switch c.Path {
			case systemdRun:
				time.Sleep(api.BackupNetworkWait - time.Second)
				return sysrun.Result{Stdout: `{"Network":{"Closed":true,"Ports":["3000"]}}`}, nil
			case sshd.Program:
				<-ctx.Done()
				return sysrun.Result{}, ctx.Err()
			}
			return s.Run(ctx, c)
		})
		began := time.Now()
		got, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(1)), quiet)
		if took := time.Since(began); err != nil || took > api.BackupNetworkAnswer || took < api.BackupNetworkWait || len(got.Unknown) != 1 || len(got.Ports) != 1 || len(got.Ports[0].Use.TargetOf) != 1 {
			t.Errorf("%+v, %v after %s", got, err, took)
		}
	})
}

// One of an agent before that does not end keeps others from being read, and that is said.
func TestAReadingThatDoesNotEnd(t *testing.T) {
	s, _, _ := backupServer(t)
	runs, stops := readBackup(s, func(context.Context) (string, error) {
		return "", &sysrun.ExitError{Cmd: systemdRun, Code: 1, Stderr: "Failed to start transient service unit: Unit " + readingUnit + " was already loaded or has a fragment file."}
	})
	_, err := s.backupNetwork(t.Context(), siteRestore(t, snapshotOf(1)), quiet)
	wantErr(t, err, rpc.CodeConflict)
	if *runs != 2 || *stops != 1 {
		t.Errorf("%d runs, %d stops", *runs, *stops)
	}
}
