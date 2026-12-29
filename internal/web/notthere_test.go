package web

import (
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// What somebody asks for can be gone, or be something that no page offers. Each time the panel says what that is, and nothing else.
func TestWhatIsNotThereIsSaid(t *testing.T) {
	p := newServerPanel(t)
	php, static := p.activeSite("a.example", "kind", "php", "php", "8.4"), p.activeSite("b.example", "kind", "static")
	site, other := sitePath(php), sitePath(static)
	jobs := p.jobs()
	versions := func(path string, more ...string) []string {
		form := []string{cronVersionField, "0", sshVersionField, "0", firewallVersionField, "0"}
		page := p.get(path)
		for _, field := range []string{redisVersionField, cronVersionField, sshVersionField, firewallVersionField} {
			if version := page.inputs().Get(field); version != "" {
				form = append(form, field, version)
			}
		}
		return append(form, more...)
	}
	for name, tt := range map[string]struct {
		silent string // the operation that the agent does not answer
		get    string
		post   string
		page   string // from which the form is
		form   []string
		status int
		says   string
	}{
		"a site":                        {get: "/sites/99", status: 404, says: "This site does not exist. It may have been deleted."},
		"no number of a site":           {get: "/sites/x/settings", status: 404, says: "This site does not exist. It may have been deleted."},
		"a cron job":                    {get: site + "/cron/99", status: 404, says: "This cron job does not exist. It may have been deleted."},
		"a cron job, without an answer": {silent: api.OpCronStatus, post: site + "/cron/99/delete", page: site + "/cron", status: 503, says: "The panel does not know this cron job, and the server could not be asked about it. Nothing was deleted. Try again in a moment."},
		"a key":                         {post: site + "/ssh/99/delete", page: site + "/ssh", status: 404, says: "This SSH key does not exist. It may have been deleted."},
		"a key on the server":           {post: site + "/ssh/unlisted/delete", page: site + "/ssh", form: []string{"key", "SHA256:1"}, status: 404, says: "The server does not have this SSH key any more, or the panel knows it by now. Nothing was deleted."},
		"a key, without an answer":      {silent: api.OpSSHKeysStatus, post: site + "/ssh/unlisted/delete", page: site + "/ssh", form: []string{"key", "SHA256:1"}, status: 503, says: "The server could not be asked about its SSH keys, so nothing was deleted. Try again in a moment."},
		"a Redis":                       {post: site + "/redis/main/remove", page: site + "/redis", status: 404, says: "This site has no such Redis. It may have been removed."},
		"a Redis, without an answer":    {silent: api.OpRedisStatus, post: site + "/redis/main/remove", page: site + "/redis", status: 503, says: "The panel does not know this Redis, and the server could not be asked about it. Nothing was removed. Try again in a moment."},
		"a program":                     {get: site + "/program/queue", status: 404, says: "This site has no such program. It may have been deleted."},
		"a program, without an answer":  {silent: api.OpProgramsStatus, get: site + "/program/queue", status: 503, says: "The panel does not know this program, and the server could not be asked about it. Nothing was done. Try again in a moment."},
		"PHP":                           {get: other + "/redis", status: 404, says: "This site does not run PHP."},
		"a rule":                        {post: "/firewall/99/delete", page: "/firewall", status: 404, says: "This rule does not exist. It may have been deleted."},
		"no rule at all":                {post: "/firewall/unlisted/delete", page: "/firewall", form: []string{"port", "x"}, status: 400, says: "This is no rule of the firewall."},
		"a service":                     {post: "/server/services/restart", form: []string{"service", "ssh"}, status: 400, says: "The panel cannot restart this."},
		"updates":                       {post: "/server/updates/install", form: []string{"source", "x"}, status: 400, says: "The panel does not know what is to be updated."},
		"how updates are installed":     {post: "/server/updates/mode", form: []string{"source", api.SourceSecurity, "mode", "manual"}, status: 400, says: "These updates cannot be changed."},
		"a recommendation":              {post: "/server/advice/hide", form: []string{"key", "x", "state", "x"}, status: 400, says: "The panel has no such recommendation."},
		"a hidden recommendation":       {post: "/server/advice/show", form: []string{"key", "x"}, status: 400, says: "The panel has no such recommendation."},
	} {
		p.silent[tt.silent] = tt.silent != ""
		var res response
		if tt.get != "" {
			res = p.get(tt.get)
		} else if tt.page != "" {
			res = p.post(tt.post, versions(tt.page, tt.form...)...)
		} else {
			res = p.post(tt.post, tt.form...)
		}
		p.silent[tt.silent] = false
		if res.StatusCode != tt.status || !strings.Contains(res.text(), " "+tt.says+" ") {
			t.Errorf("%s: %d %s", name, res.StatusCode, res.text())
		}
	}
	if p.jobs() != jobs {
		t.Error("something was queued")
	}
}

// The question before automatic updates are turned off says whose updates these are, and where they come from.
func TestWhereUpdatesComeFrom(t *testing.T) {
	p := newServerPanel(t)
	asked := map[string]string{
		api.SourceSury: "PHP, which come from packages.sury.org.", api.SourceNginx: "nginx, which come from nginx.org.", api.SourceMariaDB: "MariaDB, which come from dlm.mariadb.com.",
		api.SourceRedis: "Redis, which come from packages.redis.io.", api.SourcePanel: "this panel, which come from the repository of the panel.",
	}
	for _, source := range api.ManualSources {
		question := p.post("/server/updates/mode", "source", source, "mode", "manual")
		if asked[source] == "" || !question.isQuestion() {
			t.Fatalf("%s: %d", source, question.StatusCode)
		}
		wantText(t, source, question, "This turns off the automatic updates of "+asked[source])
	}
}
