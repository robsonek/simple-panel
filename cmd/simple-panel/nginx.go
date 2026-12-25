package main

import (
	"context"
	"fmt"
	"io"
	"slices"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/setup"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const nginxUsage = `usage: simple-panel nginx reload

Tests the configuration of the sites and of the panel, also the directives of your
own in /etc/nginx/simple-panel.d, and has nginx use it if it is right. If not,
nginx goes on with the one before. "nginx -t" alone tests another file, which this
server does not use.`

func nginxCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if !slices.Equal(args, []string{"reload"}) {
		fmt.Fprintln(stderr, nginxUsage)
		return 2
	}
	return asRoot(ctx, "nginx reload", stderr, func(ctx context.Context) error {
		if err := operations.New(sysrun.Exec{}).ReloadNginx(ctx); err != nil {
			return reason(err)
		}
		fmt.Fprintln(stdout, "The configuration is right, and nginx uses it.")
		setup.Audit(ctx, sysrun.Exec{}, stdout, "nginx.reload", "")
		return nil
	})
}
