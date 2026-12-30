package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robsonek/simple-panel/internal/cloudflare"
)

// A list that is lost comes back with the next look, also if there is no news.
func TestTheListOfCloudflareDoesNotWaitForNews(t *testing.T) {
	s := installed(t)
	lists := map[bool]string{}
	for _, r := range testRanges("198.51.100.0/24") {
		lists[r.Addr().Is4()] += r.String() + "\n"
	}
	s.download = func(_ context.Context, url string) (string, error) {
		return lists[strings.HasSuffix(url, "/ips-v4/")], nil
	}
	refresh := func() {
		t.Helper()
		if _, _, err := s.refreshCloudflare(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	for name, lose := range map[string]func(){
		"missing": func() {
			if err := os.Remove(s.at(cloudflareList)); err != nil {
				t.Fatal(err)
			}
		},
		"damaged": func() { s.write(cloudflareList, "{") },
		"empty":   func() { s.write(cloudflareList, "[]") },
	} {
		lose()
		if s.reset(); s.RenewFiles(t.Context()) {
			refresh()
		}
		if ranges := s.cloudflare(); !strings.Contains(s.read(cloudflareList), "198.51.100.0/24") || len(ranges) != len(testRanges("198.51.100.0/24")) {
			t.Errorf("%s: %s", name, s.read(cloudflareList))
		}
	}
}

// Nearly always, Cloudflare publishes just what the program has already. A new server must not get
// its first alarm from that.
func TestTheUsualListOfCloudflareIsNoAlarm(t *testing.T) {
	s := installed(t)
	lists := map[bool]string{}
	for _, r := range cloudflare.BuiltIn() {
		lists[r.Addr().Is4()] = r.String() + "\n" + lists[r.Addr().Is4()] // in another order
	}
	s.download = func(_ context.Context, url string) (string, error) {
		return lists[strings.HasSuffix(url, "/ips-v4/")], nil
	}
	for range 2 {
		if _, _, err := s.refreshCloudflare(t.Context()); err != nil {
			t.Fatal(err)
		}
		if list := s.listed(); len(list.Notes)+len(list.Problems) > 0 {
			t.Errorf("after the first look: %+v", list)
		}
	}
	// There is news, and later it is as before again.
	builtIn := lists[true]
	for _, now := range []string{strings.Replace(builtIn, "131.0.72.0/22", "198.51.100.0/24", 1), builtIn} {
		lists[true] = now
		if _, _, err := s.refreshCloudflare(t.Context()); err != nil {
			t.Fatal(err)
		}
		if list := s.listed(); len(list.Notes)+len(list.Problems) > 0 {
			t.Errorf("after news: %+v", list)
		}
	}
}

// The agent runs before the setup has got to nginx. The next look must not take a day.
func TestCloudflareIsAskedSoonAfterTheSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServer(t)
		conf := s.read(nginxConf)
		s.mustRemove(nginxConf)
		var asked atomic.Int32
		s.download = func(context.Context, string) (string, error) { asked.Add(1); return "", errors.New("no") }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s.KeepCloudflare(ctx); close(done) }()
		time.Sleep(10 * time.Minute)
		if asked.Load() > 0 {
			t.Error("asked although nothing needs the list yet")
		}
		s.write(nginxConf, conf)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if asked.Load() == 0 {
			t.Error("not asked after the setup")
		}
		cancel()
		<-done
	})
}
