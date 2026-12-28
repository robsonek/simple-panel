//go:build vm

package vm

import (
	"crypto/rand"
	"errors"
	"os"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Use the same names at both shops and different contents on every write.
// Only .env belongs in a backup. Never print the contents on failure.
type privateFiles struct {
	env, session, upload string
}

func writePrivateFiles(t *testing.T, spec api.SiteSpec) privateFiles {
	t.Helper()
	files := privateFiles{"SHOP_KEY=" + rand.Text(), rand.Text(), rand.Text()}
	for path, content := range files.paths() {
		put(t, spec, path, content)
		if err := os.Chmod("/var/www/"+spec.Domain.String()+"/"+path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files.check(t, spec)
	return files
}

func (f privateFiles) paths() map[string]string {
	return map[string]string{
		".env": f.env, ".sp/sessions/sess_customer": f.session, ".sp/tmp/report.csv": f.upload,
	}
}

func (f privateFiles) check(t *testing.T, spec api.SiteSpec) {
	t.Helper()
	cred := siteUser(t, spec)
	for rel, want := range f.paths() {
		path := "/var/www/" + spec.Domain.String() + "/" + rel
		if want == "" {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("expected %s to be absent, got %v", path, err)
			}
			continue
		}
		checkOwner(t, path, cred.Uid, cred.Gid, 0o600)
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("wrong private data at %s: %v", path, err)
		}
	}
}
