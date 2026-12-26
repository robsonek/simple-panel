package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// RedisList is what the panel wants the instances of Redis of a site to be.
type RedisList struct {
	Instances []api.RedisInstance // in the order of ident.RedisNames
	// Going are those whose removal was asked for, and is not known to have succeeded. The server may
	// still have them with all of their data. Until then no new one can have the name.
	Going []ident.RedisName
	// Adding are those that the last job was to add, if it has not succeeded. The server can have
	// others with these names, which nobody has seen: see api.RedisApply.New.
	Adding []ident.RedisName
	Applied
}

// ErrNeedsPHP means that a site without PHP was to get an instance of Redis or a program.
var ErrNeedsPHP = errors.New("only a site with PHP can have Redis and programs")

// ErrHasRedis means that a site with instances of Redis was to be one without PHP.
var ErrHasRedis = errors.New("the site has Redis, which only sites with PHP can have")

// Redis returns the instances of a site, or ErrNotFound if there is no site.
func (s *Store) Redis(ctx context.Context, siteID int64) (RedisList, error) {
	var list RedisList
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		list, err = readRedis(ctx, tx, siteID)
		return err
	})
	if err != nil {
		return RedisList{}, fmt.Errorf("instances of Redis of site %d: %w", siteID, err)
	}
	return list, nil
}

func readRedis(ctx context.Context, tx *sql.Tx, siteID int64) (list RedisList, err error) {
	if list.Applied, err = appliedBy(ctx, tx, redisJobColumn, siteID); err != nil {
		return list, err
	}
	if list.Going, err = pendingRemovals[ident.RedisName](ctx, tx, redisJobColumn, siteID); err != nil {
		return list, err
	}
	if last := list.Apply; last != nil && last.Status != JobSucceeded {
		var request struct{ New []ident.RedisName }
		if err := json.Unmarshal(last.Payload, &request); err != nil {
			return list, fmt.Errorf("job %d: %w", last.ID, err)
		}
		list.Adding = request.New
	}
	list.Instances, err = redisInstances(ctx, tx, siteID)
	return list, err
}

// SitesWithRedis returns the instances of all sites that have any, or one that still goes, by the ID of the
// site.
func (s *Store) SitesWithRedis(ctx context.Context) (map[int64]RedisList, error) {
	all := map[int64]RedisList{}
	err := s.read(ctx, func(tx *sql.Tx) error {
		var sites []int64
		rows, err := tx.QueryContext(ctx, "SELECT site_id FROM redis_instances UNION SELECT id FROM sites WHERE redis_job_id IS NOT NULL")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var site int64
			if err := rows.Scan(&site); err != nil {
				return err
			}
			sites = append(sites, site)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, site := range sites {
			list, err := readRedis(ctx, tx, site)
			if err != nil {
				return err
			}
			if len(list.Instances)+len(list.Going) > 0 {
				all[site] = list
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("instances of Redis of all sites: %w", err)
	}
	return all, nil
}

// AddRedis stores a new instance of a site together with the job that sets it up, and returns
// the ID of that job. takeOver is for one that the server has already, with its data. Otherwise the server
// must not have it, see api.RedisApply.New.
//
// version is the Applied.Version that the user saw. If the list has another one by now, or the site has
// an instance with this name or one that still goes, the error is ErrSiteChanged and nothing happens. It
// can also be ErrNotFound, ErrNeedsPHP, and ErrSiteBusy while the site is being deleted.
//
// Like the methods below it does not start the job: see jobs.Queue.Wake.
func (s *Store) AddRedis(ctx context.Context, siteID, version int64, instance api.RedisInstance, takeOver bool, title string, actorID int64, now time.Time) (int64, error) {
	asked := redisChange{instances: []api.RedisInstance{instance}}
	if !takeOver {
		asked.isNew = []ident.RedisName{instance.Name}
	}
	return s.changeRedis(ctx, siteID, version, asked, title, actorID, now, func(tx *sql.Tx) error {
		if site, err := siteBy(ctx, tx, "sites.id", siteID); err != nil {
			return err
		} else if site.Spec.PHP == nil {
			return ErrNeedsPHP
		}
		going, err := pendingRemovals[ident.RedisName](ctx, tx, redisJobColumn, siteID)
		if err != nil {
			return err
		}
		if slices.Contains(going, instance.Name) {
			return ErrSiteChanged
		}
		return changedOne(tx.ExecContext(ctx, "INSERT INTO redis_instances (site_id, name, memory_mb, refuse) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
			siteID, instance.Name.String(), instance.MemoryMB, instance.Refuse))
	})
}

// ChangeRedis gives the instance with the name of this one its settings. See AddRedis.
func (s *Store) ChangeRedis(ctx context.Context, siteID, version int64, instance api.RedisInstance, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeRedis(ctx, siteID, version, redisChange{instances: []api.RedisInstance{instance}}, title, actorID, now, func(tx *sql.Tx) error {
		return changedOne(tx.ExecContext(ctx, "UPDATE redis_instances SET memory_mb = ?, refuse = ? WHERE site_id = ? AND name = ?",
			instance.MemoryMB, instance.Refuse, siteID, instance.Name.String()))
	})
}

// RemoveRedis removes an instance with all of its data, also one that only the server has. See AddRedis.
func (s *Store) RemoveRedis(ctx context.Context, siteID, version int64, name ident.RedisName, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeRedis(ctx, siteID, version, redisChange{remove: []ident.RedisName{name}}, title, actorID, now, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM redis_instances WHERE site_id = ? AND name = ?", siteID, name.String())
		return err
	})
}

// ApplyRedis adds a job that brings all instances to what is listed here. See AddRedis.
func (s *Store) ApplyRedis(ctx context.Context, siteID, version int64, title string, actorID int64, now time.Time) (int64, error) {
	return s.changeRedis(ctx, siteID, version, redisChange{all: true}, title, actorID, now, func(*sql.Tx) error { return nil })
}

// redisChange is what a request for the server has.
type redisChange struct {
	instances []api.RedisInstance // to set up or change, unless all
	all       bool
	remove    []ident.RedisName
	isNew     []ident.RedisName // see api.RedisApply.New
}

// changeRedis asks the server for what somebody has just confirmed, and for nothing about another instance:
// that can be different there, for example after root has restored an older backup, and nobody has said
// which of the two is right.
//
// A removal that has not succeeded so far is in every request. Somebody has confirmed it, the agent finishes
// one that it has begun at the next change anyway, and the panel knows of it only by its last job.
func (s *Store) changeRedis(ctx context.Context, siteID, version int64, asked redisChange, title string, actorID int64, now time.Time, change func(*sql.Tx) error) (int64, error) {
	job := NewJob{Op: api.OpRedisApply, Title: title, ActorID: actorID}
	applying, err := s.changeList(ctx, redisJobColumn, siteID, version, job, now, change, func(tx *sql.Tx, site Site) (any, error) {
		request := api.RedisApply{Site: site.Spec.Domain, User: site.Spec.User, Instances: asked.instances, New: asked.isNew}
		var err error
		if request.Remove, err = pendingRemovals[ident.RedisName](ctx, tx, redisJobColumn, siteID); err != nil {
			return nil, err
		}
		for _, name := range asked.remove {
			if !slices.Contains(request.Remove, name) {
				request.Remove = append(request.Remove, name)
			}
		}
		if asked.all {
			request.Instances, err = redisInstances(ctx, tx, siteID)
		}
		return request, err
	})
	if err != nil {
		return 0, fmt.Errorf("change the instances of Redis of site %d: %w", siteID, err)
	}
	return applying, nil
}

// changedOne is ErrSiteChanged after a statement that has changed nothing: then the instance is not, or
// is already, what the form was about.
func changedOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrSiteChanged
	}
	return nil
}

func redisInstances(ctx context.Context, tx *sql.Tx, siteID int64) (instances []api.RedisInstance, err error) {
	err = eachRedis(ctx, tx, "WHERE site_id = ?", []any{siteID}, func(_ int64, instance api.RedisInstance) { instances = append(instances, instance) })
	return instances, err
}

// eachRedis calls each with the instances that a condition selects, those of a site in the order of
// ident.RedisNames, which is also that of the alphabet.
func eachRedis(ctx context.Context, tx *sql.Tx, where string, args []any, each func(site int64, instance api.RedisInstance)) error {
	rows, err := tx.QueryContext(ctx, "SELECT site_id, name, memory_mb, refuse FROM redis_instances "+where+" ORDER BY site_id, name", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var site int64
		var name string
		var instance api.RedisInstance
		if err := rows.Scan(&site, &name, &instance.MemoryMB, &instance.Refuse); err != nil {
			return err
		}
		if instance.Name, err = ident.ParseRedisName(name); err != nil {
			return fmt.Errorf("site %d: %w", site, err)
		}
		each(site, instance)
	}
	return rows.Err()
}

// importRedis stores the instances of a site that has none.
func importRedis(ctx context.Context, tx *sql.Tx, siteID int64, instances []api.RedisInstance) error {
	for _, instance := range instances {
		if _, err := tx.ExecContext(ctx, "INSERT INTO redis_instances (site_id, name, memory_mb, refuse) VALUES (?, ?, ?, ?)",
			siteID, instance.Name.String(), instance.MemoryMB, instance.Refuse); err != nil {
			return err
		}
	}
	return nil
}
