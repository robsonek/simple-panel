package agent

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
	"github.com/robsonek/simple-panel/internal/sysrun"
)

const openssl = "/usr/bin/openssl"

func passwordPath(domain ident.Domain) string { return filepath.Join(passwordDir, domain.String()) }

// passwordFile has the user name and password that visitors of a site need. The
// workers of nginx read it for every request.
func passwordFile(domain ident.Domain, auth api.BasicAuth, webGID int) file {
	return file{path: passwordPath(domain), data: []byte(auth.User + ":" + auth.Hash + "\n"), mode: 0o640, gid: webGID}
}

// hashPassword implements api.OpSiteHashPassword.
func (a *Agent) hashPassword(ctx context.Context, req api.SitePassword, _ rpc.Progress) (api.SitePasswordHash, error) {
	if err := api.CheckSitePassword(req.Password); err != nil {
		return api.SitePasswordHash{}, rpc.Invalid(err.Error())
	}
	// On stdin, because everybody can see arguments.
	res, err := a.run.Run(ctx, sysrun.Cmd{Path: openssl, Args: []string{"passwd", "-6", "-stdin"}, Stdin: strings.NewReader(req.Password + "\n")})
	if err != nil {
		return api.SitePasswordHash{}, rpc.Failed("the password could not be hashed", err) // without stderr, which may repeat the input
	}
	return api.SitePasswordHash{Hash: strings.TrimSpace(res.Stdout)}, nil
}
