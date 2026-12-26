package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// ProgramList is what the panel wants the programs of a site to be that run all the time.
type ProgramList struct {
	Programs []api.Program // sorted by name
	// Going are those whose deletion was asked for, and is not known to have succeeded. The server may
	// still run them. Until then no new one can have the name.
	Going []ident.ProgramName
	Applied
}

var (
	// ErrTooManyPrograms means that a site has api.MaxPrograms programs already.
	ErrTooManyPrograms = errors.New("the site has as many programs as it can have")

	// ErrHasPrograms means that a site with programs was to be one without PHP.
	ErrHasPrograms = errors.New("the site has programs, which only sites with PHP can have")
)

// Programs returns the programs of a site, or ErrNotFound if there is no site.
func (s *Store) Programs(ctx context.Context, siteID int64) (ProgramList, error) {
	var list ProgramList
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		list, err = readPrograms(ctx, tx, siteID)
		return err
	})
	if err != nil {
		return ProgramList{}, fmt.Errorf("programs of site %d: %w", siteID, err)
	}
	return list, nil
}

func readPrograms(ctx context.Context, tx *sql.Tx, siteID int64) (list ProgramList, err error) {
	if list.Applied, err = appliedBy(ctx, tx, programJobColumn, siteID); err != nil {
		return list, err
	}
	if list.Going, err = pendingRemovals[ident.ProgramName](ctx, tx, programJobColumn, siteID); err != nil {
		return list, err
	}
	list.Programs, err = programsOf(ctx, tx, siteID)
	return list, err
}

// SitesWithPrograms returns the programs of all sites that have any, by the ID of the site. That includes
// sites whose last one was to be deleted, as long as that has not succeeded.
func (s *Store) SitesWithPrograms(ctx context.Context) (map[int64]ProgramList, error) {
	all := map[int64]ProgramList{}
	err := s.read(ctx, func(tx *sql.Tx) error {
		sites, err := sitesWithPrograms(ctx, tx)
		if err != nil {
			return err
		}
		for _, site := range sites {
			list, err := readPrograms(ctx, tx, site)
			if err != nil {
				return err
			}
			if len(list.Programs)+len(list.Going) > 0 {
				all[site] = list
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("programs of all sites: %w", err)
	}
	return all, nil
}

func sitesWithPrograms(ctx context.Context, tx *sql.Tx) (sites []int64, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT site_id FROM programs
		UNION SELECT sites.id FROM sites JOIN jobs ON jobs.id = program_job_id WHERE jobs.status <> 'succeeded'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var site int64
		if err := rows.Scan(&site); err != nil {
			return nil, err
		}
		sites = append(sites, site)
	}
	return sites, rows.Err()
}

// AddProgram stores a new program of a site together with the job that applies it, and returns the ID of
// that job. takeOver is for one that the server has already. Otherwise the server must not have it, see
// api.ProgramsApply.New.
//
// version is the Applied.Version that the user saw. If the list has another one by now, or the site has a
// program with this name or one that still goes, the error is ErrSiteChanged and nothing happens. It can
// also be ErrNotFound, ErrNeedsPHP, ErrTooManyPrograms, and ErrSiteBusy while the site is being deleted.
//
// Like the methods below it does not start the job: see jobs.Queue.Wake.
func (s *Store) AddProgram(ctx context.Context, siteID, version int64, program api.Program, takeOver bool, title string, actorID int64, now time.Time) (int64, error) {
	return s.changePrograms(ctx, siteID, version, programChange{program: &program, isNew: !takeOver}, title, actorID, now, func(tx *sql.Tx) error {
		if site, err := siteBy(ctx, tx, "sites.id", siteID); err != nil {
			return err
		} else if site.Spec.PHP == nil {
			return ErrNeedsPHP
		}
		list, err := readPrograms(ctx, tx, siteID)
		switch {
		case err != nil:
			return err
		case slices.Contains(list.Going, program.Name):
			return ErrSiteChanged
		case len(list.Programs) >= api.MaxPrograms:
			return ErrTooManyPrograms
		}
		return changedOne(insertProgram(ctx, tx, siteID, program))
	})
}

// ChangeProgram replaces the program with the name of this one. See AddProgram.
func (s *Store) ChangeProgram(ctx context.Context, siteID, version int64, program api.Program, title string, actorID int64, now time.Time) (int64, error) {
	return s.changePrograms(ctx, siteID, version, programChange{program: &program}, title, actorID, now, func(tx *sql.Tx) error {
		return changedOne(tx.ExecContext(ctx, "UPDATE programs SET command = ?, stop_minutes = ?, enabled = ?, apart = ? WHERE site_id = ? AND name = ?",
			program.Command, program.StopMinutes, program.Enabled, program.Apart, siteID, program.Name.String()))
	})
}

// DeleteProgram removes a program, also one that only the server has. See AddProgram.
func (s *Store) DeleteProgram(ctx context.Context, siteID, version int64, name ident.ProgramName, title string, actorID int64, now time.Time) (int64, error) {
	return s.changePrograms(ctx, siteID, version, programChange{remove: &name}, title, actorID, now, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM programs WHERE site_id = ? AND name = ?", siteID, name.String())
		return err
	})
}

// ApplyPrograms adds a job that applies all programs as they are. See AddProgram.
func (s *Store) ApplyPrograms(ctx context.Context, siteID, version int64, title string, actorID int64, now time.Time) (int64, error) {
	return s.changePrograms(ctx, siteID, version, programChange{all: true}, title, actorID, now, func(*sql.Tx) error { return nil })
}

// programChange is what a request for the server has.
type programChange struct {
	program *api.Program // to set up or change
	all     bool         // every program that is listed
	remove  *ident.ProgramName
	isNew   bool // see api.ProgramsApply.New
}

// changePrograms is changeList for programs. As with Redis, it asks the server for what somebody has just
// confirmed, and for nothing about another program: that can be different there, for example after root has
// restored an older backup, and nobody has said which of the two is right. A deletion that has not succeeded
// so far is in every request.
func (s *Store) changePrograms(ctx context.Context, siteID, version int64, asked programChange, title string, actorID int64, now time.Time, change func(*sql.Tx) error) (int64, error) {
	job := NewJob{Op: api.OpProgramsApply, Title: title, ActorID: actorID}
	applying, err := s.changeList(ctx, programJobColumn, siteID, version, job, now, change, func(tx *sql.Tx, site Site) (any, error) {
		list, err := readPrograms(ctx, tx, siteID)
		if err != nil {
			return nil, err
		}
		req := api.ProgramsApply{Site: site.Spec.Domain, User: site.Spec.User, Remove: list.Going}
		if asked.remove != nil && !slices.Contains(req.Remove, *asked.remove) {
			req.Remove = append(req.Remove, *asked.remove)
		}
		switch {
		case asked.all:
			req.Programs = list.Programs
		case asked.program != nil:
			req.Programs = []api.Program{*asked.program}
		}
		if asked.isNew {
			req.New = []ident.ProgramName{asked.program.Name}
		}
		return req, nil
	})
	if err != nil {
		return 0, fmt.Errorf("change the programs of site %d: %w", siteID, err)
	}
	return applying, nil
}

func programsOf(ctx context.Context, tx *sql.Tx, siteID int64) (programs []api.Program, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT name, command, stop_minutes, enabled, apart FROM programs WHERE site_id = ? ORDER BY name", siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var program api.Program
		if err := rows.Scan(&name, &program.Command, &program.StopMinutes, &program.Enabled, &program.Apart); err != nil {
			return nil, err
		}
		if program.Name, err = ident.ParseProgramName(name); err != nil {
			return nil, err
		}
		programs = append(programs, program)
	}
	return programs, rows.Err()
}

func insertProgram(ctx context.Context, tx *sql.Tx, siteID int64, program api.Program) (sql.Result, error) {
	return tx.ExecContext(ctx, "INSERT INTO programs (site_id, name, command, stop_minutes, enabled, apart) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING",
		siteID, program.Name.String(), program.Command, program.StopMinutes, program.Enabled, program.Apart)
}

// importPrograms stores the programs of a site that has none.
func importPrograms(ctx context.Context, tx *sql.Tx, siteID int64, programs []api.Program) error {
	for _, program := range programs {
		if _, err := insertProgram(ctx, tx, siteID, program); err != nil {
			return err
		}
	}
	return nil
}
