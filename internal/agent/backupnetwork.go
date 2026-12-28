package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	reach, err := a.networkInBackup(limited, req)
	if err != nil {
		return answer, err
	}
	answer.Network, answer.Target = *reach.Network, reach.Target
	// What the backup says is there already, so this has a limit of its own.
	looking, cancelLook := context.WithTimeout(ctx, noteLookups+sshPortsWait+listenersWait)
	defer cancelLook()
	asked := networkAsked{site: req.Site, ports: reach.Network.Ports, networks: reach.Network.Networks}
	uses := a.usesOf(looking, a.whereabouts(), asked)
	answer.Ports, answer.Networks = uses.tell(asked)
	answer.Unknown = uses.unknown
	for i := range answer.Ports { // nobody presses a button for these
		answer.Ports[i].Offer = false
	}
	for i := range answer.Networks {
		answer.Networks[i].Offer = false
	}
	return answer, nil
}

// BackupReach is what a site reached when a backup of it was made.
type BackupReach struct {
	Network *api.NetworkSpec
	Target  *ident.ProxyTarget `json:",omitempty"` // of a proxy site
}

// networkInBackup has the backup read, unless it was read before.
func (a *Agent) networkInBackup(ctx context.Context, req api.SiteRestore) (reach BackupReach, err error) {
	remembered := func() (known bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		reach, known = a.backupNetworks[req]
		return known
	}
	if remembered() {
		return reach, nil
	}
	// Whoever comes to his turn has at least half of the time for his own backup.
	turn, cancel := context.WithTimeout(ctx, api.BackupNetworkWait/2)
	defer cancel()
	select {
	case a.readingBackup <- struct{}{}:
		defer func() { <-a.readingBackup }()
	case <-turn.Done():
		return reach, rpc.Conflict("other backups are being read right now, one after the other. Try again in a minute")
	}
	if remembered() {
		return reach, nil
	}
	if err := ctx.Err(); err != nil {
		return reach, err // whoever has asked did not wait
	}
	if err := a.oncePer("a backup was read to show its settings", maxBackupReads, ". To bring the site back without that, run on the server: sudo simple-panel backup restore --site "+req.Site.String()); err != nil {
		return reach, err
	}
	command := a.commandIn(readingUnit, true, []string{"RuntimeMaxSec=" + fmt.Sprint(int(api.BackupNetworkWait/time.Second)), "OOMScoreAdjust=600"},
		"backup", "network", "--site="+req.Site.String(), "--from="+req.Place, "--snapshot="+req.Snapshot)
	res, err := a.run.Run(ctx, command)
	if strings.Contains(complaint(err), "already loaded") { // that of an agent before this one, for which nobody waits
		a.stopReading(ctx)
		res, err = a.run.Run(ctx, command)
	}
	if err != nil && ctx.Err() != nil {
		// The service would go on without whoever waits for it. It only reads, so it can end at any time.
		a.stopReading(ctx)
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return reach, rpc.Failed("the backup could not be read in time, because its place answers too slowly", ctx.Err())
	case strings.Contains(complaint(err), "already loaded"): // it does not end, whatever it waits for
		return reach, rpc.Conflict("the reading of another backup has not ended yet. Try again in a minute")
	case err != nil && complaint(err) != "":
		return reach, rpc.Failed("the backup cannot be read: "+commandComplaint(err), withStderr(err))
	case err != nil:
		return reach, rpc.Failed("the backup cannot be read, and the reason is in the log: journalctl -u "+readingUnit, err)
	}
	answer := json.NewDecoder(strings.NewReader(res.Stdout))
	answer.DisallowUnknownFields()
	if err := answer.Decode(&reach); err != nil {
		return reach, fmt.Errorf("the command that reads a backup said %q: %w", tail(res.Stdout), err)
	}
	if reach.Network == nil { // which would count as open
		return reach, fmt.Errorf("the command that reads a backup said %q", tail(res.Stdout))
	}
	if err := errors.Join(ident.RequireSet(reach), reach.Network.Check()); err != nil {
		return reach, fmt.Errorf("the command that reads a backup: %w", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.backupNetworks) >= rememberedNetworks {
		clear(a.backupNetworks)
	}
	a.backupNetworks[req] = reach
	return reach, nil
}

func (a *Agent) stopReading(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := a.systemctl(ctx, "stop", readingUnit); err != nil {
		slog.Warn("the reading of a backup goes on for up to a minute, although nobody waits for it", "error", err)
	}
}

// NetworkInBackup returns what a site reached when a backup of it was made. Only the command that backupNetwork starts calls
// it.
func (a *Agent) NetworkInBackup(ctx context.Context, req api.SiteRestore) (BackupReach, error) {
	var none BackupReach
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
	return BackupReach{&record.Spec.Network, record.Spec.Proxy}, nil
}
