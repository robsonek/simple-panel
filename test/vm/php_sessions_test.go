//go:build vm

package vm

import (
	"io/fs"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

// Two otherwise identical applications choose the same session ID and file
// name. Both must still see their own data after the pools restart.
func TestPHPSessionAndTemporaryFiles(t *testing.T) {
	webServer(t)
	sites := []api.SiteSpec{phpSpec(t, "a.test", "8.4"), phpSpec(t, "b.test", "8.4")}
	for _, spec := range sites {
		mustApply(t, spec)
		name := spec.Domain.String()
		put(t, spec, "public/index.php", `<?php
session_id('same-id');
session_start();
$path = sys_get_temp_dir() . '/report.txt';
if (isset($_GET['save'])) {
    $_SESSION['owner'] = '`+name+`';
    file_put_contents($path, '`+name+`');
}
echo $_SESSION['owner'], ' ', file_get_contents($path);
`)
		eventually(t, name+" saves data", func() bool {
			r, err := request("http://"+name+"/?save", nil)
			return err == nil && r.status == 200 && r.body == name+" "+name
		})
	}
	for _, spec := range sites {
		output(t, "/usr/bin/systemctl", "restart", fpmUnit(spec)+".service")
	}
	for _, spec := range sites {
		name := spec.Domain.String()
		if got := get(t, "http://"+name+"/"); got.status != 200 || got.body != name+" "+name {
			t.Errorf("%s reads %d %q after the restart", name, got.status, got.body)
		}
		cred := siteUser(t, spec)
		base := "/var/www/" + name + "/.sp/"
		for _, dir := range []string{"sessions", "tmp"} {
			checkOwner(t, base+dir, cred.Uid, cred.Gid, fs.ModeDir|0o700)
		}
		checkOwner(t, base+"sessions/sess_same-id", cred.Uid, cred.Gid, 0o600)
	}
}
