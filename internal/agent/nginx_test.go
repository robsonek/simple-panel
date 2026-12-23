package agent

import (
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/rpc"
)

func TestEnsureNginxBase(t *testing.T) {
	s := newServer(t) // has called it once
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if lines := s.lines(); len(lines) > 0 {
		t.Errorf("a second call ran %q", lines)
	}

	// Another main configuration needs a reload, another unit a restart.
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\n")
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	test := "/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf"
	if want := []string{test, systemctl + " reload-or-restart nginx.service", systemctl + " enable nginx.service"}; !slices.Equal(s.lines(), want) {
		t.Errorf("ran %q, want %q", s.lines(), want)
	}
	s.reset()
	if err := os.Remove(s.at(nginxDropIn)); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureNginxBase(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{test, systemctl + " daemon-reload", systemctl + " restart nginx.service", systemctl + " enable nginx.service"}; !slices.Equal(s.lines(), want) {
		t.Errorf("ran %q, want %q", s.lines(), want)
	}
}

func TestEnsureNginxBaseRollsBack(t *testing.T) {
	s := newServer(t)
	before := s.snapshot()
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\n")
	s.fail["nginx -t"] = "nginx: [emerg] no"
	err := s.ensureNginxBase(t.Context(), nil)
	var reported *rpc.Error
	if !errors.As(err, &reported) || !strings.Contains(reported.Message, "[emerg] no") {
		t.Errorf("error = %v", err)
	}
	if !maps.Equal(before, s.snapshot()) || len(s.lines()) != 1 {
		t.Errorf("not rolled back, or something else ran: %q", s.lines())
	}
}

func TestEnsureNginxBaseNeedsNginx(t *testing.T) {
	s := newServer(t)
	if err := os.Remove(s.at(nginxProgram)); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureNginxBase(t.Context(), nil); err == nil {
		t.Error("no error")
	}
}

func TestEnsureNginxBaseReloadsAgainAfterAFailure(t *testing.T) {
	s := newServer(t)
	old := s.read(nginxConf)
	s.write("/etc/resolv.conf", "nameserver 192.0.2.1\n")
	reloads := 0
	s.before = func(line string) {
		if strings.Contains(line, "reload-or-restart") {
			delete(s.fail, "reload-or-restart")
			if reloads++; reloads == 1 {
				s.fail["reload-or-restart"] = "Job failed"
			} else if s.read(nginxConf) != old {
				t.Error("the second reload does not find the previous file")
			}
		}
	}
	if err := s.ensureNginxBase(t.Context(), nil); err == nil {
		t.Error("no error")
	}
	if reloads != 2 {
		t.Errorf("%d reloads, want 2", reloads)
	}
}

// A new version of the panel may bring another configuration.
func TestUpdateNginxBaseAfterAnUpgrade(t *testing.T) {
	outdate := func(s *server) {
		s.write(nginxConf, strings.Replace(s.read(nginxConf), "$limited_site zone", "$server_name zone", 1))
	}
	test, reload := "/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf", systemctl+" reload-or-restart nginx.service"

	s := newServer(t)
	want := s.read(nginxConf)
	s.running[nginxService] = true
	outdate(s)
	if changed, err := s.updateNginxBase(t.Context()); changed || err != nil || len(s.lines()) > 0 {
		t.Errorf("before the end of the setup: %v, %v, %q", changed, err, s.lines())
	}
	s.write(SetupPath, `{"Email": "a@example.com", "Finished": true}`)
	// The name servers are not part of the version: at the start of the system they
	// may not be known yet.
	s.write("/etc/resolv.conf", "")
	if changed, err := s.updateNginxBase(t.Context()); !changed || err != nil {
		t.Fatalf("%v, %v", changed, err)
	}
	if got := s.read(nginxConf); got != want {
		t.Errorf("configuration:\n%s", got)
	}
	if !slices.Equal(s.lines(), []string{test, reload}) {
		t.Errorf("ran %q", s.lines())
	}
	s.reset()
	if changed, err := s.updateNginxBase(t.Context()); changed || err != nil || len(s.lines()) > 0 {
		t.Errorf("again: %v, %v, %q", changed, err, s.lines())
	}

	// nginx is not started by this.
	outdate(s)
	delete(s.running, nginxService)
	if changed, err := s.updateNginxBase(t.Context()); !changed || err != nil || !slices.Equal(s.lines(), []string{test}) {
		t.Errorf("while nginx does not run: %v, %v, %q", changed, err, s.lines())
	}

	s.running[nginxService] = true
	outdate(s)
	before := s.snapshot()
	s.fail["nginx -t"] = "nginx: [emerg] no"
	if changed, err := s.updateNginxBase(t.Context()); changed || err == nil || !maps.Equal(before, s.snapshot()) {
		t.Errorf("nginx refuses it: %v, %v", changed, err)
	}
}
