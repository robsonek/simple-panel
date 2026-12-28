//go:build vm

package vm

import (
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Use the panel's creation path without passing any network or access settings.
// Read the applied settings from the agent instead of constructing expected sites.
func TestSetupFreshSiteDefaults(t *testing.T) {
	b := setUpWith(t, newDeb, newVersion)
	checkGuardUnit(t)
	checkOwnedByPanel(t)
	owners := map[uint32]string{0: "root", credential(t, api.PanelUser).Uid: "panel", credential(t, "www-data").Uid: "nginx"}
	namespaces := map[string]string{}
	for _, kind := range []string{"php", "wordpress", "laravel", "static", "proxy"} {
		t.Run(kind, func(t *testing.T) {
			domain := kind + ".test"
			form := url.Values{"domain": {domain}, "kind": {kind}}
			switch kind {
			case "proxy":
				form.Set("proxy", "https://127.0.0.1:3000")
			case "laravel":
				form.Set("laravel_dir", "current/public")
				form.Set("php", setupPHP)
			case "static":
				form.Set("public_dir", "public")
			default:
				form.Set("php", setupPHP)
				form.Set("public_dir", "public")
			}
			start := b.post(t, "/sites", form)
			if kind == "proxy" {
				start = b.confirm(t, "/sites", start, "The network of the site is closed.")
			}
			b.jobSucceeds(t, domain, start)
			got := networkOf(t, openSpec(t, domain, setupPHP))
			if got.Applied == nil || got.Applied.Domain.String() != domain {
				t.Fatal("missing applied site record")
			}
			spec := *got.Applied
			if got.Rules != api.NetworkRulesLoaded || got.Problem != "" || !got.Network.Closed ||
				len(got.Network.Ports) != 0 || len(got.Network.Networks) != 0 {
				t.Errorf("expected a closed site with no network exceptions, got %s", got.Rules)
			}
			if !spec.Enabled || spec.AnyCertificate {
				t.Error("expected an enabled site without a TLS verification exception")
			}
			uid := siteUser(t, spec).Uid
			if other, ok := owners[uid]; ok {
				t.Fatalf("shared site identity with %s", other)
			}
			owners[uid] = domain
			if len(keysStatus(t, spec).Keys) != 0 || len(databaseNames(t, spec)) != 0 {
				t.Error("unexpected SSH key or database at creation")
			}
			cron, err := call[api.CronStatus](t, api.OpCronStatus, api.SiteRef{Domain: spec.Domain})
			if err != nil || len(cron.Jobs) != 0 {
				t.Error("expected an empty cron list")
			}
			redis, err := call[api.RedisStatus](t, api.OpRedisStatus, api.SiteRef{Domain: spec.Domain})
			if err != nil || len(redis.Instances) != 0 {
				t.Error("expected no Redis instances")
			}
			socket := "/run/" + fpmUnit(spec) + "/fpm.sock"
			if kind == "proxy" || kind == "static" {
				if spec.PHP != nil || exists(socket)() {
					t.Error("unexpected PHP runtime")
				}
				if kind == "proxy" && (spec.Kind != api.KindProxy || spec.Proxy == nil) {
					t.Error("missing reverse proxy")
				}
				if kind == "static" && spec.Kind != api.KindStatic {
					t.Error("expected a static site")
				}
				return
			}
			if spec.PHP == nil || spec.PHP.Preset != map[string]string{"php": api.PresetGeneral, "wordpress": api.PresetWordPress, "laravel": api.PresetLaravel}[kind] {
				t.Fatal("unexpected PHP preset")
			}
			checkOwner(t, socket, 0, uint32(gidOf(t, "www-data")), os.ModeSocket|0o660)
			dir := spec.PublicDir.String()
			if kind == "laravel" {
				dir = "releases/one/public"
				if out := asSite(t, spec, "cd /var/www/laravel.test && mkdir -p releases/one/public && ln -s releases/one current"); out != "" {
					t.Fatal("could not prepare the Laravel fixture")
				}
			}
			put(t, spec, dir+"/index.php", "<?php echo '"+domain+"';")
			eventually(t, "the fresh PHP site serves its own page", func() bool {
				page, err := request("http://"+domain+"/", nil)
				return err == nil && page.status == 200 && page.body == domain
			})
			master := property(t, fpmUnit(spec)+".service", "MainPID")
			children, err := os.ReadFile("/proc/" + master + "/task/" + master + "/children")
			if err != nil || len(strings.Fields(string(children))) == 0 {
				t.Fatal("no active worker")
			}
			for _, name := range []string{"mnt", "ipc", "pid"} {
				ns := phpNamespace(t, master, name)
				if ns == phpNamespace(t, "1", name) || namespaces[ns] != "" {
					t.Errorf("shared %s namespace", name)
				}
				namespaces[ns] = domain
			}
			entries, err := os.ReadDir("/proc/" + master + "/root/var/www")
			if err != nil || len(entries) != 1 || entries[0].Name() != domain {
				t.Error("expected just this site in the PHP mount")
			}
			id := strconv.Itoa(int(uid))
			for _, pid := range append([]string{master}, strings.Fields(string(children))...) {
				state := processStatus(t, pid)
				for key, want := range map[string][]string{
					"Uid": {id, id, id, id}, "NoNewPrivs": {"1"}, "Seccomp": {"2"},
					"CapEff": {"0000000000000000"}, "CapBnd": {"0000000000000000"},
				} {
					if !slices.Equal(state[key], want) {
						t.Errorf("wrong %s for %s", key, pid)
					}
				}
			}
		})
	}
}
