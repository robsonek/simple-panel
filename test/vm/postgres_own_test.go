//go:build vm

package vm

import (
	"os"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// The owner has settings of his own for PostgreSQL, with the commands of docs/own-settings.md. A mistake in them stops nobody.
func TestOwnSettingsOfPostgres(t *testing.T) {
	webServer(t)
	needSandbox(t)
	aptGet(t, "update")
	spec := phpSpec(t, "a.test", "8.5")
	mustApply(t, spec)
	installPostgres(t)
	password := createPG(t, spec, "shop", "shop")
	restart := func() error {
		_, err := call[struct{}](t, api.OpServiceRestart, api.ServiceRef{Name: api.ServicePostgreSQL, Site: &spec.Domain})
		return err
	}
	show := func(setting string) string {
		t.Helper()
		return strings.TrimSpace(asSite(t, spec, inPG("user=shop dbname=shop", password, "SHOW "+setting)))
	}

	asRootTypes(t, docBlock(t, "own-settings.md", "sh", "shared_buffers"))
	if err := restart(); err != nil || show("shared_buffers") != "256MB" {
		t.Errorf("with the line of the page: %q, %v", show("shared_buffers"), err)
	}
	command := strings.NewReplacer("USER", "shop", "NAME", "shop").Replace(docBlock(t, "own-settings.md", "sh", "ALTER DATABASE"))
	if out := asSite(t, spec, "export PGPASSWORD="+password+"\n"+command); !strings.Contains(out, "ALTER DATABASE") || show("work_mem") != "32MB" {
		t.Errorf("for one database: %s, then %q", out, show("work_mem"))
	}

	pid := property(t, postgresUnit(spec), "MainPID")
	if err := os.WriteFile("/etc/simple-panel/postgresql/own.conf", []byte("shared_buffers = nonsense\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := restart()
	t.Logf("with a mistake: %v", err)
	if err == nil || property(t, postgresUnit(spec), "MainPID") != pid || show("shared_buffers") != "256MB" {
		t.Errorf("with a mistake: %v, and then %q", err, show("shared_buffers"))
	}
}
