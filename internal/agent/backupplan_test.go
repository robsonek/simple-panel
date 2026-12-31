package agent

import (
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

// The disk of the server is full. That is no reason to delete anything in the remote place, or to keep fewer backups from then on.
func TestOnceForAFullDisk(t *testing.T) {
	s, r, plan := plans(t)
	local, remote := r.repos[localAddress], r.repos[remoteAddress]
	s.backUp(t) // which brings both to 14 days
	here, there, file := count(local, "a.test"), count(remote, "a.test"), s.read(retentionPath)
	once := RetentionChange{Days: times(5), Once: true}
	asked := plan(once)
	if text := asked.Question(); strings.Contains(text, "in the remote place") || len(asked.Places) != 1 {
		t.Errorf("the question: %s", text)
	}
	hasAll(t, asked.Question(), "On this server, only these backups stay now: 5 days.", "and what is in a remote place, stays as it is.", "on this server, the oldest from", "are deleted for good at once.")
	if err := s.SetRetention(t.Context(), once, quiet); err != nil {
		t.Fatal(err)
	}
	if gone := here - count(local, "a.test"); gone < 5 || gone > asked.Places[0].Gone {
		t.Errorf("%d of %d have gone, and the question said %+v", gone, here, asked.Places)
	}
	for _, when := range []string{"at once", "after a night"} {
		if n := count(remote, "a.test"); n < there || s.read(retentionPath) != file {
			t.Errorf("%s: %d of %d are in the remote place, and the file says %s", when, n, there, s.read(retentionPath))
		}
		s.setClock(r, s.now().AddDate(0, 0, 1))
		s.backUp(t)
	}
	// Without the file nobody knows what is to be kept, and this does not say it for later.
	s.mustDo(s.remove(retentionPath))
	here = count(local, "a.test")
	for _, change := range []RetentionChange{once, {Days: times(3), Weeks: times(0), Months: times(0), Once: true}} {
		if err := s.SetRetention(t.Context(), change, quiet); err == nil || !strings.Contains(err.Error(), "say everything") || count(local, "a.test") != here {
			t.Errorf("without the file: %v", err)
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

	// More: some go nevertheless, because there was no night yet. After one, there is no question.
	more := RetentionChange{Weeks: times(8), Months: times(3)}
	hasAll(t, plan(more).Question(), "backups on this server, the oldest from")
	if err := s.SetRetention(t.Context(), more, quiet); err != nil {
		t.Fatal(err)
	}
	s.backUp(t)
	s.setClock(r, s.now().AddDate(0, 0, 1))
	s.backUp(t)
	if text := plan(RetentionChange{Weeks: times(9)}).Question(); text != "" {
		t.Errorf("more is asked about: %s", text)
	}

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

// With a clock that is not certain, the nights delete nothing. So more weeks can still delete something at once, and root is asked.
func TestMoreWeeksWithAClockThatIsNotCertain(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[localAddress].snapshots = append(daily(s, "gone.test", 14, 1), madeAt("gone.test", api.BackupBeforeDeletion, s.now()))
	before := len(r.repos[localAddress].snapshots)
	s.write(retentionPath, "14 days 8 weeks 12 months\n")
	s.synchronized = "no"
	s.setClock(r, s.now().AddDate(0, 2, 0))
	s.backUp(t)
	if n := count(r.repos[localAddress], "gone.test"); n != before {
		t.Fatalf("%d of %d are left after a night", n, before)
	}
	plan, err := s.PlanRetention(t.Context(), RetentionChange{Weeks: times(20)})
	if err != nil || plan.Places[0].Gone != before || !strings.Contains(plan.Question(), "at once, although it is not certain that the clock") {
		t.Errorf("%+v, %v: %s", plan, err, plan.Question())
	}
}

// Root gives an answer while nothing is ever deleted in the place of the lost server, and is not asked about it. Once that changes,
// it waits for one of its own.
func TestNoAnswerAboutAnAppendOnlyPlace(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: daily(s, "shop.test", 400, 1)}
	before := count(r.repos[remoteAddress], "shop.test")
	connect := func(appendOnly bool) string {
		t.Helper()
		config := s3Config()
		config.AppendOnly = appendOnly
		result, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, RecoveryKey: "old key"}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		return result.Elsewhere
	}
	connect(true)
	plan, err := s.PlanRetention(t.Context(), forDays(7))
	if err != nil || strings.Contains(plan.Question(), "remote") {
		t.Errorf("%v: %s", err, plan.Question())
	}
	if err := s.SetRetention(t.Context(), forDays(7), quiet); err != nil {
		t.Fatal(err)
	}
	if text := connect(false); !strings.Contains(text, "Nothing is deleted there until you say") {
		t.Errorf("the setup says %q", text)
	}
	for range 2 {
		s.setClock(r, s.now().AddDate(0, 0, 1))
		s.backUp(t)
	}
	if n := count(r.repos[remoteAddress], "shop.test"); n != before {
		t.Errorf("%d of %d are left", n, before)
	}
}

// Append-only is turned off. Whatever root has said until then was not about this place, also if there is nothing in it but the
// backups of this server, so it waits.
func TestAPlaceThatWasAppendOnlyWaits(t *testing.T) {
	for name, tt := range map[string]struct{ answered, lowered, damaged bool }{
		"always": {}, "with a lower number": {lowered: true}, "answered before": {answered: true, lowered: true}, "the settings cannot be read": {answered: true, damaged: true},
	} {
		s, r, _ := backupServer(t)
		connect := func(appendOnly bool) string {
			t.Helper()
			config := s3Config()
			config.AppendOnly = appendOnly
			result, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, Create: true}, quiet)
			if err != nil {
				t.Fatal(name, err)
			}
			return result.Elsewhere
		}
		say := func(days int) {
			t.Helper()
			if err := s.SetRetention(t.Context(), forDays(days), quiet); err != nil {
				t.Fatal(name, err)
			}
		}
		nights := func(n int) int {
			for range n {
				s.setClock(r, s.now().AddDate(0, 0, 1))
				s.backUp(t)
			}
			return len(r.repos[remoteAddress].snapshots)
		}
		say(30)
		if connect(!tt.answered); tt.answered {
			say(30)
		}
		nights(20)
		connect(true)
		if tt.lowered {
			say(7)
		}
		before := nights(20)
		if tt.damaged {
			s.write(remotePath, "{")
		}
		if text := connect(false); !strings.Contains(text, "Nothing is deleted there until you say") {
			t.Errorf("%s: the setup says %q", name, text)
		}
		if text := connect(false); text == "" {
			t.Errorf("%s: it does not say so once more", name)
		}
		if n := nights(30); n < before {
			t.Errorf("%s: %d of %d are left", name, n, before)
		}
		plan, err := s.PlanRetention(t.Context(), forDays(7))
		if err != nil || !plan.Places[1].Asks || plan.Places[1].Gone == 0 {
			t.Errorf("%s: %+v, %v", name, plan, err)
		}
		say(7)
		if text := connect(false); text != "" {
			t.Errorf("%s, with an answer: %q", name, text)
		}
		if n := nights(1); n >= before {
			t.Errorf("%s, with an answer: %d of %d are left", name, n, before)
		}
	}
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
		if !place.Asks || !strings.Contains(plan.Question(), "Nobody has said yet how many backups are to be kept in the remote place.") {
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
		hasAll(t, plan.Question(), "Nobody has said yet how many backups are to be kept in the remote place.", "How many are deleted in the remote place is not known: ", "network is unreachable")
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
