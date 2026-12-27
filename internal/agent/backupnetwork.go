package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
	"github.com/robsonek/simple-panel/internal/rpc"
)

const (
	// readingUnit is the service that reads a backup for backupNetwork. There is one at a time.
	readingUnit = "simple-panel-read-backup.service"

	// rememberedNetworks is how many answers of backupNetwork the agent keeps. A snapshot never changes.
	rememberedNetworks = 200
)

// backupNetwork implements api.OpBackupNetwork. A command in a service of its own reads the backup, as for a restore: restic
// can need more memory than the agent may have.
func (a *Agent) backupNetwork(ctx context.Context, req api.SiteRestore, _ rpc.Progress) (api.BackupNetwork, error) {
	var answer api.BackupNetwork
	if err := req.Check(); err != nil {
		return answer, rpc.Invalid(err.Error())
	}
	if err := a.backupsReady(); err != nil {
		return answer, err
	}
	limited, cancel := context.WithTimeout(ctx, api.BackupNetworkWait)
	defer cancel()
	network, err := a.networkInBackup(limited, req)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		err = rpc.Failed("the backup could not be read within a minute", err)
	}
	if err != nil {
		return answer, err
	}
	answer.Network = network
	uses := a.usesOf(ctx, network.Ports)
	answer.Ports, answer.Unknown = uses.tell(network.Ports), uses.unknown
	return answer, nil
}

// networkInBackup has the backup read, unless it was read before.
func (a *Agent) networkInBackup(ctx context.Context, req api.SiteRestore) (network api.NetworkSpec, err error) {
	remembered := func() (known bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		network, known = a.backupNetworks[req]
		return known
	}
	if remembered() {
		return network, nil
	}
	select {
	case a.readingBackup <- struct{}{}:
		defer func() { <-a.readingBackup }()
	case <-ctx.Done():
		return network, ctx.Err()
	}
	if remembered() {
		return network, nil
	}
	if err := a.oncePer("a backup was read to show its settings", maxBackupReads, ". To bring the site back without that, run on the server: sudo simple-panel backup restore --site "+req.Site.String()); err != nil {
		return network, err
	}
	res, err := a.run.Run(ctx, a.commandIn(readingUnit, true,
		[]string{"RuntimeMaxSec=" + fmt.Sprint(int(api.BackupNetworkWait/time.Second)), "OOMScoreAdjust=600"},
		"backup", "network", "--site="+req.Site.String(), "--from="+req.Place, "--snapshot="+req.Snapshot))
	switch {
	case err != nil && ctx.Err() != nil:
		return network, ctx.Err()
	case strings.Contains(complaint(err), "already loaded"): // somebody has gone who wanted another one, and the command goes on
		return network, rpc.Conflict("another backup is being read right now. Try again in a minute")
	case err != nil && complaint(err) != "":
		return network, rpc.Failed("the backup cannot be read: "+commandComplaint(err), withStderr(err))
	case err != nil:
		return network, rpc.Failed("the backup cannot be read, and the reason is in the log: journalctl -u "+readingUnit, err)
	}
	if err := json.Unmarshal([]byte(res.Stdout), &network); err != nil {
		return network, fmt.Errorf("the command that reads a backup said %q: %w", tail(res.Stdout), err)
	}
	if err := errors.Join(ident.RequireSet(network), network.Check()); err != nil {
		return network, fmt.Errorf("the command that reads a backup: %w", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.backupNetworks) >= rememberedNetworks {
		clear(a.backupNetworks)
	}
	a.backupNetworks[req] = network
	return network, nil
}

// NetworkInBackup returns what a site reached when a backup of it was made. Only the command that backupNetwork starts calls
// it.
func (a *Agent) NetworkInBackup(ctx context.Context, req api.SiteRestore) (api.NetworkSpec, error) {
	var none api.NetworkSpec
	if err := req.Check(); err != nil {
		return none, err
	}
	release, err := a.usePlaces(ctx)
	if err != nil {
		return none, err
	}
	defer release()
	r, snap, err := a.findSnapshot(ctx, RestoreOptions{Site: req.Site, Place: req.Place, Snapshot: req.Snapshot}, func(string) {})
	if err != nil {
		return none, err
	}
	record, err := a.readRecord(ctx, r, snap, req.Site)
	if err != nil {
		return none, err
	}
	return record.Spec.Network, nil
}
