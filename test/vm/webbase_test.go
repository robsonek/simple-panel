//go:build vm

package vm

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// prepareWebEnv makes the test binary turn a clone of sp-base into sp-base-web.
const prepareWebEnv = "SP_TEST_PREPARE_WEB"

//go:embed web-packages.txt
var webPackages string

// prepareWeb installs webPackages the way the panel will do it.
func prepareWeb() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	// A fresh VM may still be setting itself up.
	exec.Command("cloud-init", "status", "--wait").Run()
	progress := func(m string) { fmt.Println(m) }
	for _, repo := range []apt.Repo{apt.Sury, apt.Nginx, apt.MariaDB} {
		if err := apt.EnsureRepo(ctx, sysruntest.Changer{Runner: sysrun.Exec{}}, repo, progress); err != nil {
			return err
		}
	}
	if err := apt.Install(ctx, sysruntest.Changer{Runner: sysrun.Exec{}}, progress, strings.Fields(webPackages)...); err != nil {
		return err
	}
	// Keeps the clones small.
	return exec.Command("/usr/bin/apt-get", "clean").Run()
}

const programOfWebBase = "/usr/sbin/php-fpm8.5"

// needWebBase fails a test that was not started with BASE=web.
func needWebBase(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(programOfWebBase); err != nil {
		t.Fatalf("this test needs the prebaked VM: make vm-test BASE=web RUN=%s", t.Name())
	}
	// Its MariaDB is that of the panel, as if db.install had brought it.
	if !exists(agent.MariaDBConf)() {
		writeMariaDBConf(t)
	}
}

// needCleanBase fails a test that was started with BASE=web, because "simple-panel setup" wants a server without nginx.
func needCleanBase(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(programOfWebBase); err == nil {
		t.Fatalf("this test needs the clean VM: make vm-test RUN=%s", t.Name())
	}
}
