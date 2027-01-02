package agent

import (
	"context"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
)

const (
	// createClusterConf keeps the packages from making a PostgreSQL of their own, which would run at once.
	createClusterConf = "/etc/postgresql-common/createcluster.conf"

	// postgresInstalled is there once the packages are.
	postgresInstalled = stateDir + "/postgresql-installed"
	clusterMarker     = "postgresql"
)

// postgresServer only brings programs, which are there once for all sites: nothing of them runs by itself, see postgres.go.
func (a *Agent) postgresServer() databaseServer {
	files := func() ([]file, error) { return []file{clusterFile()}, nil }
	return databaseServer{
		kind: api.PostgreSQL, service: "postgresql", installed: postgresInstalled,
		repo: apt.PostgreSQL, packages: apt.PostgreSQLPackages(), line: apt.PostgreSQLMajor,
		strangers: []string{"postgresql-[0-9]*"}, traces: []string{"/etc/postgresql/*/*", "/var/lib/postgresql/*/*", createClusterConf},
		first: files, marker: clusterMarker, files: files,
		renew: func(context.Context) error {
			if err := a.ensureDir("/etc/postgresql-common", 0o755, 0, 0); err != nil {
				return err
			}
			return a.writeDue(clusterFile())
		},
	}
}

func clusterFile() file {
	return file{path: createClusterConf, data: []byte("# Managed by simple-panel; changes are overwritten.\ncreate_main_cluster = false\n"), mode: 0o644}
}
