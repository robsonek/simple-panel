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

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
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
		if err := apt.EnsureRepo(ctx, sysrun.Exec{}, repo, progress); err != nil {
			return err
		}
	}
	if err := apt.Install(ctx, sysrun.Exec{}, progress, strings.Fields(webPackages)...); err != nil {
		return err
	}
	// Keeps the clones small.
	return exec.Command("/usr/bin/apt-get", "clean").Run()
}

// needWebBase fails a test that was not started with BASE=web.
func needWebBase(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/usr/sbin/php-fpm8.5"); err != nil {
		t.Fatalf("this test needs the prebaked VM: make vm-test BASE=web RUN=%s", t.Name())
	}
}
