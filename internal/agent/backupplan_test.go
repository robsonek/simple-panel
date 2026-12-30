package agent

import (
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// plans has a server with backups of 100 days in both places.
func plans(t *testing.T) (*server, *fakeRestic, func(RetentionChange) RetentionPlan) {
	t.Helper()
	s, r, _ := backupServer(t)
	for _, address := range []string{localAddress, s.remote(t)} {
		r.repos[address].snapshots = daily(s, "a.test", 100, 0)
	}
	return s, r, func(change RetentionChange) RetentionPlan {
		t.Helper()
		plan, err := s.PlanRetention(t.Context(), change)
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
}

func hasAll(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%q is missing in\n%s", part, text)
		}
	}
}

func TestPlanRetention(t *testing.T) {
	s, r, plan := plans(t)
	local, remote := r.repos[localAddress], r.repos[remoteAddress]

	// Nothing said: how it is.
	hasAll(t, strings.Join(plan(RetentionChange{}).Describe(), "\n"), "Backups are kept for 14 days.", "Backups on this server: 101, the oldest from", "Backups in the remote place: 101, the oldest from")
	if s.read(retentionPath) != "14 days 0 weeks 0 months\n" || count(local, "a.test") != 101 {
		t.Error("a look has changed something")
	}

	// More: no question.
	more := RetentionChange{Weeks: times(8), Months: times(3)}
	if text := plan(more).Question(); text != "" {
		t.Errorf("more is asked about: %s", text)
	}
	if err := s.SetRetention(t.Context(), more, quiet); err != nil {
		t.Fatal(err)
	}
	s.backUp(t)
	s.setClock(r, s.now().AddDate(0, 0, 1))
	s.backUp(t)

	// Fewer: what the question says is what then goes, here and with the next night there.
	here, there := len(local.snapshots), len(remote.snapshots)
	fewer := RetentionChange{Weeks: times(2), Months: times(0)}
	asked := plan(fewer)
	hasAll(t, asked.Question(), "Backups are to be kept for 14 days, and the newest one of each of the last 2 weeks that have one. Until now it is 14 days, and the newest one of each of the last 8 weeks and 3 months that have one",
		"backups on this server, the oldest from", "are deleted for good at once.", "backups in the remote place, the oldest from", "with the next backup of everything that succeeds, or some more.")
	if err := s.SetRetention(t.Context(), fewer, quiet); err != nil {
		t.Fatal(err)
	}
	if gone := here - len(local.snapshots); gone == 0 || gone != asked.Places[0].Gone || asked.Places[1].Gone != gone {
		t.Errorf("%d have gone, and the question said %+v", gone, asked.Places)
	}
	if len(remote.snapshots) != there {
		t.Error("something has gone in the remote place at once")
	}

	// A place that does not answer: that is said, and is no "none".
	r.fail["cat "+remoteAddress] = "Fatal: network is unreachable"
	asked = plan(RetentionChange{Weeks: times(0)})
	hasAll(t, asked.Question(), "How many are deleted in the remote place is not known: ", "network is unreachable")
	hasAll(t, strings.Join(asked.Describe(), "\n"), "Backups in the remote place: it is not known what there is: ")
	delete(r.fail, "cat "+remoteAddress)

	// Whatever a file that cannot be read has had, this may be less.
	s.write(retentionPath, "14 days 8 wee")
	if _, err := s.PlanRetention(t.Context(), RetentionChange{Weeks: times(9)}); err == nil || !strings.Contains(err.Error(), "say everything") {
		t.Errorf("error %v", err)
	}
	hasAll(t, plan(forDays(5)).Question(), "What was kept until now is not known")
}

// A new server is connected to the place of a lost one, where nothing has gone until now. Whatever root says, that is
// the moment in which most of them go, so it is asked, with the number.
func TestTheFirstAnswerForTheBackupsOfAnotherServer(t *testing.T) {
	for name, change := range map[string]RetentionChange{
		"days alone": forDays(14), "more than until now": {Days: times(100), Weeks: times(8)}, "more than there is any": forDays(1000), "nothing new": {Days: times(14)},
	} {
		s, r, _ := backupServer(t)
		r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 400, 1)}
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
			t.Fatal(err)
		}
		s.backUp(t)
		plan, err := s.PlanRetention(t.Context(), change)
		if err != nil {
			t.Fatal(err)
		}
		place := plan.Places[1]
		if !place.Asks || !strings.Contains(plan.Question(), "until now none was deleted") {
			t.Errorf("%s: %+v: %s", name, place, plan.Question())
		}
		if err := s.SetRetention(t.Context(), change, quiet); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			s.setClock(r, s.now().AddDate(0, 0, 1))
			s.backUp(t)
		}
		if gone := 400 - count(r.repos[remoteAddress], "shop.test"); gone < place.Gone || place.Gone == 0 && gone > 0 {
			t.Errorf("%s: %d have gone, and the question said %d", name, gone, place.Gone)
		}
	}
}

// The place does not answer in the moment in which root says something about it. Then the command knows least, and it
// asks by what it has noted.
func TestTheFirstAnswerWhileThePlaceIsAway(t *testing.T) {
	for _, nights := range []int{0, 1} { // the setup has noted it, and then each run says it
		s, r, _ := backupServer(t)
		r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 400, 1)}
		if _, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet); err != nil {
			t.Fatal(err)
		}
		s.mustDo(os.Remove(s.at(retentionPath))) // somebody has deleted it
		for range nights {
			s.backUp(t)
		}
		r.fail["cat "+remoteAddress] = "Fatal: network is unreachable"
		plan, err := s.PlanRetention(t.Context(), RetentionChange{Days: times(60)})
		if err != nil {
			t.Fatal(err)
		}
		if place := plan.Places[1]; !place.Asks || place.Name != api.BackupRemote {
			t.Errorf("after %d nights: %+v", nights, place)
		}
		hasAll(t, plan.Question(), "until now none was deleted", "How many are deleted in the remote place is not known: ", "network is unreachable")
	}
}

// The number that is said is the one that goes, also of a deleted site.
func TestTheNumberThatIsSaidGoes(t *testing.T) {
	s, r, _ := backupServer(t)
	repo := r.repos[localAddress]
	for _, one := range daily(s, "gone.test", 60, 8) {
		if one.Time.Equal(s.now().AddDate(0, 0, -8)) {
			one = madeAt("gone.test", api.BackupBeforeDeletion, one.Time)
		}
		repo.snapshots = append(repo.snapshots, one)
	}
	repo.snapshots = append(repo.snapshots, daily(s, "a.test", 60, 1)...)
	s.write(retentionPath, "40 days 8 weeks 0 months\n")
	plan, err := s.PlanRetention(t.Context(), forDays(5))
	if err != nil {
		t.Fatal(err)
	}
	before := len(repo.snapshots)
	if err := s.SetRetention(t.Context(), forDays(5), quiet); err != nil {
		t.Fatal(err)
	}
	if gone := before - len(repo.snapshots); gone == 0 || gone != plan.Places[0].Gone {
		t.Errorf("%d have gone, and the question said %d", gone, plan.Places[0].Gone)
	}
}
