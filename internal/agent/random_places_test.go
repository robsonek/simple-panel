package agent

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/randomtest"
)

// The remote place changes there and back, between the own one, those of two lost servers and a new one, and root says numbers,
// also while there is none. Nothing goes in a place that already had backups when it was connected before root has said some
// since then, and nothing changes where the server is not connected.
func TestRandomPlaces(t *testing.T) {
	const steps = 60
	expiredAll, waited := 0, 0
	randomtest.Each(t, 12, 3, func(t *testing.T, seed uint64) {
		rnd := rand.New(rand.NewPCG(seed, 9))
		s, r, _ := backupServer(t)
		names := []string{"server1", "server2", "server3", "server4"}
		address := func(name string) string { return "s3:https://s3.example/bucket/" + name }
		r.repos[address("server2")] = &fakeRepo{password: "old key", snapshots: append(daily(s, "shop.test", 90, 1), daily(s, "a.test", 80, 30)...)}
		r.repos[address("server3")] = &fakeRepo{password: "old key", snapshots: daily(s, "other.test", 150, 20)}
		var log []string
		keep, connected, earlier := keeping{Days: 14}, "", map[string]bool{} // earlier: root has said nothing since it was connected with backups
		wrong := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("%s\nafter:\n  %s", fmt.Sprintf(format, args...), strings.Join(log, "\n  "))
		}
		stored := func(address string) (all []snapshot) {
			if repo := r.repos[address]; repo != nil {
				for _, snap := range repo.snapshots {
					snap.Host = snap.host
					for _, tag := range snap.tags {
						if server, ok := strings.CutPrefix(tag, serverTag); ok {
							snap.Server = server
						}
					}
					all = append(all, snap.snapshot)
				}
			}
			return all
		}
		for range steps {
			before := map[string][]snapshot{localAddress: stored(localAddress)}
			for _, name := range names {
				before[address(name)] = stored(address(name))
			}
			switch k := rnd.IntN(10); {
			case k < 3:
				name := names[rnd.IntN(len(names))]
				log = append(log, "connect "+name)
				o := RemoteOptions{Config: s3Config(), Create: true}
				if o.Config.S3.Prefix = name; name == "server2" || name == "server3" {
					o.RecoveryKey = "old key"
				}
				if _, err := s.SetUpRemote(t.Context(), o, quiet); err != nil {
					wrong("%v", err)
				}
				if name != connected {
					earlier[name] = len(before[address(name)]) > 0
				}
				connected = name
			case k == 3 && connected != "":
				log = append(log, "forget")
				if err := s.ForgetRemote(t.Context()); err != nil {
					wrong("%v", err)
				}
				connected = ""
			case k < 6:
				change := RetentionChange{Days: times(minRetention + rnd.IntN(60))}
				if rnd.IntN(2) == 0 {
					change.Months = times(rnd.IntN(4))
				}
				log = append(log, fmt.Sprintf("say %d days, months %v", *change.Days, change.Months != nil))
				if err := s.SetRetention(t.Context(), change, quiet); err != nil {
					wrong("%v", err)
				}
				if keep.Days = *change.Days; change.Months != nil {
					keep.Months = *change.Months
				}
				earlier[connected] = false
			default:
				log = append(log, "a night")
				s.setClock(r, s.now().AddDate(0, 0, 1))
				s.backUp(t)
			}
			waits := connected != "" && earlier[connected]
			if waits {
				waited++
			}
			if connected != "" {
				if asks := s.backups(t, "").Places[1].AsksRetention; asks != waits {
					wrong("the panel says that %s waits: %v, want %v", connected, asks, waits)
				}
			}
			for at, all := range before {
				left := stored(at)
				union := slices.Clone(all)
				for _, snap := range left {
					if !slices.ContainsFunc(all, func(old snapshot) bool { return old.ID == snap.ID }) {
						union = append(union, snap)
					}
				}
				for _, snap := range all {
					if slices.ContainsFunc(left, func(s snapshot) bool { return s.ID == snap.ID }) {
						continue
					}
					expiredAll++
					like := slices.DeleteFunc(slices.Clone(union), func(s snapshot) bool { return s.Host != snap.Host || s.Server != snap.Server })
					switch {
					case at != localAddress && at != address(connected):
						wrong("a backup has gone in %s, which is not connected", at)
					case at != localAddress && waits:
						wrong("a backup of %s from %s has gone in %s, which waits", snap.Host, backupTime(snap.Time), at)
					case stays(snap, like, snap.Host == "a.test" || snap.Host == panelHost, s.now().Add(time.Minute), keep):
						wrong("a backup of %s from %s has gone in %s, which keeps %v", snap.Host, backupTime(snap.Time), at, keep)
					}
				}
			}
		}
	})
	t.Logf("%d backups have expired, and a place has waited in %d steps", expiredAll, waited)
}
