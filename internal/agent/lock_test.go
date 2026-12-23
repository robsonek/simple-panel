package agent

import (
	"context"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// A command of root must not have nginx read the files of a site that is half applied:
// if PHP then does not start, the site puts its files back, but nginx has the new ones.
func TestCommandsWaitForTheChangeOfASite(t *testing.T) {
	s := newServer(t)
	s.write("/run/x", "")
	spec := phpSite(t, "a.test")
	starting, start := make(chan struct{}), make(chan struct{})
	s.before = func(line string) {
		if line == systemctl+" restart "+fpmUnit(spec.User.String())+".service" {
			close(starting)
			<-start
		}
	}
	applied := make(chan error, 1)
	go func() {
		_, err := exclusively(s.Agent, s.applySite)(context.Background(), spec, func(string) {})
		applied <- err
	}()
	<-starting

	other := New(&sysruntest.Fake{})
	other.root = s.root
	entered := make(chan struct{})
	go func() {
		release, err := other.acquire(context.Background(), changeLock)
		if err == nil {
			release()
		}
		close(entered)
	}()
	select {
	case <-entered:
		t.Error("another command did not wait")
	case <-time.After(3 * lockPoll):
	}
	close(start)
	if err := <-applied; err != nil {
		t.Error(err)
	}
	<-entered
}

func TestOperationsWaitForOtherCommands(t *testing.T) {
	s := newServer(t)
	s.write("/run/x", "")
	release, err := s.acquire(t.Context(), changeLock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	remove := exclusively(s.Agent, s.deleteSite)
	go func() {
		_, err := remove(t.Context(), api.SiteRef{Domain: domain(t, "a.test")}, func(string) {})
		done <- err
	}()
	select {
	case <-done:
		t.Error("it did not wait")
	case <-time.After(3 * lockPoll):
	}
	release()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
