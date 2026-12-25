package store

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// sshKey returns a key of its own for each seed.
func sshKey(t *testing.T, name string, seed byte) api.SSHKey {
	t.Helper()
	private := ed25519.NewKeyFromSeed(slices.Repeat([]byte{seed}, ed25519.SeedSize))
	public, err := ssh.NewPublicKey(private.Public())
	if err != nil {
		t.Fatal(err)
	}
	key, err := ident.ParseSSHKey(string(ssh.MarshalAuthorizedKey(public)))
	if err != nil {
		t.Fatal(err)
	}
	return api.SSHKey{Name: name, Key: key}
}

func keyList(t *testing.T, s *Store, site int64) SSHKeyList {
	t.Helper()
	list, err := s.SSHKeys(t.Context(), site)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// appliedKeys is applied for the keys of a site.
func appliedKeys(t *testing.T, s *Store) api.SSHKeysApply {
	t.Helper()
	job, err := claimOldest(s, t.Context(), testTime)
	if err != nil {
		t.Fatal(err)
	}
	var req api.SSHKeysApply
	if err := json.Unmarshal(job.Payload, &req); err != nil || job.Op != api.OpSSHKeysApply {
		t.Fatalf("job %+v: %v", job, err)
	}
	if err := s.FinishJob(t.Context(), job.ID, JobSucceeded, "", testTime); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestSSHKeysAreStoredWithTheJobThatAppliesThem(t *testing.T) {
	s := openTemp(t)
	a, b := createSite(t, s, "a.example"), createSite(t, s, "b.example")
	finish(t, s, JobSucceeded)
	finish(t, s, JobSucceeded)
	if list := keyList(t, s, a.ID); len(list.Keys) != 0 || list.Apply != nil || list.Version() != 0 {
		t.Errorf("a new site: %+v", list)
	}

	one, two := sshKey(t, "one", 1), sshKey(t, "two", 2)
	commented, err := ident.ParseSSHKey(two.Key.String() + " of the laptop")
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.AddSSHKey(t.Context(), a.ID, 0, one, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	list := keyList(t, s, a.ID)
	if len(list.Keys) != 1 || list.Keys[0].SSHKey != one || !list.Keys[0].AddedAt.Equal(testTime) || list.Version() != first || list.Apply.Status != JobQueued {
		t.Errorf("list %+v", list)
	}
	second, err := s.AddSSHKey(t.Context(), a.ID, first, api.SSHKey{Name: "two", Key: commented}, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if req := appliedKeys(t, s); req.Site != a.Spec.Domain || req.User != a.Spec.User || !slices.Equal(req.Keys, []api.SSHKey{one}) {
		t.Errorf("request %+v", req)
	}
	// The comment of a key is not part of it.
	if req := appliedKeys(t, s); !slices.Equal(req.Keys, []api.SSHKey{one, two}) {
		t.Errorf("request %+v", req)
	}

	jobs := s.count(t, "jobs")
	if _, err := s.AddSSHKey(t.Context(), a.ID, second, api.SSHKey{Name: "again", Key: one.Key}, "Add", 0, testTime); !errors.Is(err, ErrSSHKeyExists) {
		t.Errorf("the same key again: %v", err)
	}
	if _, err := s.AddSSHKey(t.Context(), a.ID, first, sshKey(t, "x", 3), "Add", 0, testTime); !errors.Is(err, ErrSiteChanged) {
		t.Errorf("an old form: %v", err)
	}
	if _, err := s.DeleteSSHKey(t.Context(), b.ID, 0, list.Keys[0].ID, "Delete", 0, testTime); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete through another site: %v", err)
	}
	if s.count(t, "jobs") != jobs || len(keyList(t, s, a.ID).Keys) != 2 {
		t.Error("a refused change left something")
	}
	// Another site can have the same key.
	if _, err := s.AddSSHKey(t.Context(), b.ID, 0, one, "Add", 0, testTime); err != nil {
		t.Error(err)
	}
	appliedKeys(t, s)

	// The cron jobs have a version of their own.
	if _, _, err := s.AddCronJob(t.Context(), a.ID, 0, cronJob(t, "true"), "Add", 0, testTime); err != nil {
		t.Error(err)
	}
	applied(t, s)
	version, err := s.DeleteSSHKey(t.Context(), a.ID, second, list.Keys[0].ID, "Delete", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	if req := appliedKeys(t, s); !slices.Equal(req.Keys, []api.SSHKey{two}) {
		t.Errorf("request %+v", req)
	}
	if _, err := s.DeleteSSHKey(t.Context(), a.ID, version, keyList(t, s, a.ID).Keys[0].ID, "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if req := appliedKeys(t, s); len(req.Keys) != 0 {
		t.Errorf("request %+v", req)
	}
	if _, err := s.ApplySSHKeys(t.Context(), a.ID, keyList(t, s, a.ID).Version(), "Apply", 0, testTime); err != nil {
		t.Fatal(err)
	}
	appliedKeys(t, s)
}

func TestSSHKeysOfASite(t *testing.T) {
	s := openTemp(t)
	a := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	version := int64(0)
	for i := range api.MaxSSHKeys {
		var err error
		if version, err = s.AddSSHKey(t.Context(), a.ID, version, sshKey(t, fmt.Sprint(i), byte(i)), "Add", 0, testTime); err != nil {
			t.Fatal(err)
		}
		finish(t, s, JobSucceeded)
	}
	if _, err := s.AddSSHKey(t.Context(), a.ID, version, sshKey(t, "x", 200), "Add", 0, testTime); !errors.Is(err, ErrTooManySSHKeys) {
		t.Errorf("one too many: %v", err)
	}
	if _, err := s.DeleteSite(t.Context(), a.ID, a.Version(), "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplySSHKeys(t.Context(), a.ID, version, "Apply", 0, testTime); !errors.Is(err, ErrSiteBusy) {
		t.Errorf("during the deletion: %v", err)
	}
	finish(t, s, JobSucceeded)
	if s.count(t, "ssh_keys") != 0 {
		t.Error("keys are left of a deleted site")
	}
	if _, err := s.SSHKeys(t.Context(), a.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("keys of a site that is gone: %v", err)
	}
}

func TestAFailedDeletionOfAKeyIsRepeated(t *testing.T) {
	s := openTemp(t)
	site := createSite(t, s, "a.example")
	finish(t, s, JobSucceeded)
	key := sshKey(t, "Ola", 1)
	version, err := s.AddSSHKey(t.Context(), site.ID, 0, key, "Add", 0, testTime)
	if err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobSucceeded)
	remove := func() []string {
		t.Helper()
		var req api.SSHKeysApply
		if err := json.Unmarshal(keyList(t, s, site.ID).Apply.Payload, &req); err != nil {
			t.Fatal(err)
		}
		return req.Remove
	}
	if version, err = s.DeleteSSHKey(t.Context(), site.ID, version, keyList(t, s, site.ID).Keys[0].ID, "Delete", 0, testTime); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobInterrupted)
	print := key.Key.Fingerprint()
	if got := remove(); !slices.Equal(got, []string{print}) {
		t.Errorf("the deletion removes %q", got)
	}
	if version, err = s.ApplySSHKeys(t.Context(), site.ID, version, "Apply", 0, testTime, "other"); err != nil {
		t.Fatal(err)
	}
	finish(t, s, JobFailed)
	if got := remove(); !slices.Equal(got, []string{print, "other"}) {
		t.Errorf("the next change removes %q", got)
	}
	// Added again, it must not be named as one that goes.
	if _, err = s.AddSSHKey(t.Context(), site.ID, version, key, "Add", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if got := remove(); !slices.Equal(got, []string{"other"}) {
		t.Errorf("after the key was added again: %q", got)
	}
	finish(t, s, JobSucceeded)
	if _, err := s.ApplySSHKeys(t.Context(), site.ID, keyList(t, s, site.ID).Version(), "Apply", 0, testTime); err != nil {
		t.Fatal(err)
	}
	if got := remove(); len(got) > 0 || got == nil { // the agent refuses a request that does not say
		t.Errorf("a request that removes nothing has %#v", got)
	}
}
