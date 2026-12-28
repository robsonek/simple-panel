package agent

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/randomtest"
)

// toldPlace is what a place has in the model: root has said keep about the repository of, or nothing.
type toldPlace struct {
	keep  keeping
	said  bool
	of    string // "" while the place had no repository
	waits bool   // nobody has said anything, and the backups that are there were there before
}

// The remote place changes there and back, between the own one, those of two lost servers and a new one, and root says
// numbers for one place or both, also while there is none. Nothing ever goes by a number that was said about others,
// and nothing changes where the server is not connected.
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
		local, remote, connected := toldPlace{}, toldPlace{}, ""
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
				switch {
				case name == connected:
				case len(before[address(name)]) == 0:
					remote.of, remote.waits = name, false
				default:
					remote.waits = !remote.said
				}
				connected = name
			case k == 3 && connected != "":
				log = append(log, "forget")
				if err := s.ForgetRemote(t.Context()); err != nil {
					wrong("%v", err)
				}
				connected = ""
			case k < 6:
				change := forDays(minRetention + rnd.IntN(60))
				if rnd.IntN(2) == 0 {
					change.Months = times(rnd.IntN(4))
				}
				if change.Only = []string{"", api.BackupLocal, api.BackupRemote}[rnd.IntN(3)]; change.Only == api.BackupRemote && connected == "" {
					continue
				}
				log = append(log, fmt.Sprintf("say %d days, months %v, only %q", *change.Days, change.Months != nil, change.Only))
				if err := s.SetRetention(t.Context(), change, quiet); err != nil {
					wrong("%v", err)
				}
				say := func(place *toldPlace, of string) {
					if !place.said || place.of != of {
						place.keep = keeping{} // that was about others
					}
					place.keep.Days = *change.Days
					if change.Months != nil {
						place.keep.Months = *change.Months
					}
					place.said, place.of, place.waits = true, of, false
				}
				if change.Only != api.BackupRemote {
					say(&local, "")
				}
				if change.Only != api.BackupLocal {
					say(&remote, connected)
				}
			default:
				log = append(log, "a night")
				s.setClock(r, s.now().AddDate(0, 0, 1))
				s.backUp(t)
			}
			waits := connected != "" && (remote.waits || remote.said && remote.of != connected)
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
				of := local
				if at != localAddress {
					of = remote
				}
				if !of.said {
					of.keep = keeping{Days: defaultRetention}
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
					case stays(snap, like, snap.Host == "a.test" || snap.Host == panelHost, s.now().Add(time.Minute), of.keep):
						wrong("a backup of %s from %s has gone in %s, which keeps %v", snap.Host, backupTime(snap.Time), at, of.keep)
					}
				}
			}
		}
	})
	t.Logf("%d backups have expired, and a place has waited in %d steps", expiredAll, waited)
}
