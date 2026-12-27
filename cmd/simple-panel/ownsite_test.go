package main

import (
	"bytes"
	"io"
	"os"
	"os/user"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// Who has called the program decides what a command is about.
func TestTheUserOfASiteHasCommandsOfHisOwn(t *testing.T) {
	domain, err := ident.ParseDomain("a.test")
	if err != nil {
		t.Fatal(err)
	}
	name := ident.DeriveSiteUser(domain).String()
	for _, tt := range []struct {
		u    user.User
		site bool
	}{
		{user.User{Uid: "1001", Username: name, HomeDir: api.WebDir + "/a.test"}, true},
		{user.User{Uid: "1001", Username: name, HomeDir: api.WebDir + "/b.test"}, false},
		{user.User{Uid: "1001", Username: "admin", HomeDir: "/home/admin"}, false},
		{user.User{Uid: "0", Username: "root", HomeDir: "/root"}, false},
		{user.User{Uid: "999", Username: api.PanelUser, HomeDir: "/var/lib/simple-panel/panel"}, false},
	} {
		if site := accountOf(&tt.u); (site != nil) != tt.site || site != nil && (site.domain != domain || site.user != name) {
			t.Errorf("%+v: %+v", tt.u, site)
		}
	}
	if siteOfUser(0) != nil || siteOfUser(os.Getuid()) != nil {
		t.Error("whoever runs this test is taken for the user of a site")
	}

	site := siteAccount{domain, name}
	const own = "this is always about your own site, so it takes no domain"
	for command, want := range map[string]struct {
		code int
		says string // before the usage
	}{
		"":                                       {2, ""},
		"help":                                   {0, ""},
		"--help":                                 {0, ""},
		"site":                                   {2, ""},
		"program":                                {2, ""},
		"program stop":                           {2, ""},
		"program list queue":                     {2, ""},
		"program stop queue other":               {2, ""},
		"program status queue":                   {2, ""},
		"program start --if-paused":              {2, ""},
		"program stop --if-paused x":             {2, ""},
		"site reload a.test":                     {2, own},
		"program list b.test":                    {2, own},
		"program stop b.test queue":              {2, own},
		"program restart a.test queue":           {2, own},
		"program start --if-paused a.test queue": {2, own},
		"site delete a.test":                     {2, `only the administrator of the server can use "site delete"`},
		"backup run":                             {2, `only the administrator of the server can use "backup run"`},
		"setup":                                  {2, `only the administrator of the server can use "setup"`},
		"user add me":                            {2, `only the administrator of the server can use "user add"`},
		"agent":                                  {2, `only the administrator of the server can use "agent"`},
		"hook refresh":                           {2, `unknown command "hook"`},
		"site-reload":                            {2, `unknown command "site-reload"`},
		"reload":                                 {2, `unknown command "reload"`},
		"site reload now":                        {2, own},
	} {
		var stdout, stderr bytes.Buffer
		code := site.ownCommand(t.Context(), strings.Fields(command), &stdout, &stderr)
		text := ownUsage + "\n"
		if want.says != "" {
			text = "simple-panel: " + want.says + "\n" + text
		}
		out, silent := &stderr, &stdout
		if want.code == 0 {
			out, silent = silent, out
		}
		if code != want.code || out.String() != text || silent.Len() > 0 {
			t.Errorf("%q: exit %d, %q, %q", command, code, stdout.String(), stderr.String())
		}
	}
	// He sees nothing of what only root can do.
	for _, word := range []string{"DOMAIN", "setup", "backup", "agent", "sudo"} {
		if strings.Contains(ownUsage, word) {
			t.Errorf("his help names %s", word)
		}
	}
	// What the agent starts with the rights of a site goes on to work.
	for word := range byAgent {
		if code := run([]string{word}, strings.NewReader(""), io.Discard, io.Discard); code == 0 {
			t.Errorf("%s without anything is no error", word)
		}
	}
}

func TestRootNamesTheSite(t *testing.T) {
	for _, args := range [][]string{{"program"}, {"program", "list"}, {"program", "stop", "a.test"}, {"program", "list", "a.test", "queue"}, {"program", "x", "a.test"}, {"program", "stop", "a.test", "queue", "x"}, {"program", "start", "--if-paused", "a.test"}, {"program", "stop", "--if-paused", "a.test", "queue"}} {
		var stderr bytes.Buffer
		if code := run(args, nil, io.Discard, &stderr); code != 2 || stderr.String() != programUsage+"\n" {
			t.Errorf("%q: exit %d, %q", args, code, stderr.String())
		}
	}
	if os.Getuid() != 0 {
		for _, args := range [][]string{{"program", "list", "a.test"}, {"program", "stop", "a.test", "queue"}, {"program", "start", "--if-paused", "a.test", "queue"}, {"site", "reload", "a.test"}} {
			var stderr bytes.Buffer
			if code := run(args, nil, io.Discard, &stderr); code != 1 || !strings.HasPrefix(stderr.String(), "simple-panel "+strings.TrimSuffix(strings.Join(args[:len(args)-1], " "), " a.test")+": run this as root") {
				t.Errorf("%q: exit %d, %q", args, code, stderr.String())
			}
		}
	}
	for name, want := range map[string]string{"none.test": "there is no site none.test on this server", "../x": "", "root": ""} {
		if site, err := siteNamed(name); site != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %+v, %v", name, site, err)
		}
	}
}
