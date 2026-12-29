package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
)

func (s *Session) Contract(ctx context.Context, run ExpandRun) error {
	e := &expander{s: s, ExpandRun: run}
	phase, err := e.load(ctx)
	if err != nil || phase == PhaseNone {
		return err
	}
	spec := e.Spec
	if phase != PhaseSwapped {
		return e.fail(CodeExpandInProgress, "the change of "+spec.Column+" has not swapped yet ("+phase+")", "finish it with rizome apply, or rizome apply --abort")
	}
	if !run.Force {
		n, err := e.unfilled(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			return e.fail(CodeExpandUnfilled, strconv.FormatInt(n, 10)+" row(s) have an old value in "+spec.oldName()+" and no new one",
				"fill them, or rizome apply --phase contract --force --allow-hazards DELETES_DATA, which loses the old values")
		}
	}
	err = e.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+spec.table()+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
		xmin, err := triggerXmin(ctx, tx, spec, retireTrigger, spec.retireFn())
		if err != nil {
			return err
		}
		if xmin != spec.Xmin {
			return e.fail(CodeExpandStateChanged, "the retire trigger or its function was changed or disabled, so "+spec.oldName()+" may be needed",
				"compare "+spec.oldName()+" with "+spec.Name+" before you remove it by hand")
		}
		if err := execAll(ctx, tx, spec.Statements.Contract); err != nil {
			return err
		}
		if err := e.close(ctx, tx, "contracted", spec.Statements.Contract); err != nil {
			return err
		}
		e.hook("contract-uncommitted")
		return nil
	})
	if err == nil {
		e.hook("contracted")
	}
	return err
}

func (s *Session) Abort(ctx context.Context, run ExpandRun) error {
	e := &expander{s: s, ExpandRun: run}
	phase, err := e.load(ctx)
	if err != nil || phase == PhaseNone {
		return err
	}
	spec := e.Spec
	if phase == PhaseSwapped {
		return e.fail(CodeExpandInProgress, "the change of "+spec.Column+" has swapped; rows written since exist only in the new column, so it cannot be undone",
			"rizome apply --phase contract, then change the column back with another apply")
	}
	table := "ALTER TABLE " + spec.table() + " "
	release := []string{"DROP TRIGGER IF EXISTS " + QuoteIdent(syncTrigger) + " ON " + spec.table(), "DROP FUNCTION IF EXISTS " + spec.syncFn() + "()"}
	for _, k := range spec.Constraints {
		release = append(release, table+"DROP CONSTRAINT IF EXISTS "+QuoteIdent(k.Name))
	}
	release = append(release, table+"DROP CONSTRAINT IF EXISTS "+QuoteIdent(spec.nnName()),
		table+"ALTER COLUMN "+QuoteIdent(spec.newName())+" DROP NOT NULL")
	err = e.tx(ctx, func(tx *sql.Tx) error {
		if err := e.setPhase(ctx, tx, PhaseAborting); err != nil {
			return err
		}
		return execAll(ctx, tx, release)
	})
	if err != nil {
		return err
	}
	e.hook("aborting")
	all := release
	if err := e.exec(ctx, "SET lock_timeout = 0"); err != nil {
		return err
	}
	for _, twin := range spec.Twins {
		q := "DROP INDEX CONCURRENTLY IF EXISTS " + spec.inSchema(twin.Name)
		if err := e.retry(ctx, func() error { return e.exec(ctx, q) }); err != nil {
			return err
		}
		all = append(all, q)
		e.hook("abort-index:" + twin.Was)
	}
	drops := []string{table + "DROP COLUMN IF EXISTS " + QuoteIdent(spec.newName())}
	err = e.tx(ctx, func(tx *sql.Tx) error {
		if err := execAll(ctx, tx, drops); err != nil {
			return err
		}
		return e.close(ctx, tx, "aborted", append(all, drops...))
	})
	if err == nil {
		e.hook("aborted")
	}
	return err
}

func (e *expander) load(ctx context.Context) (string, error) {
	if err := e.prepareSession(ctx); err != nil {
		return "", err
	}
	return e.row(ctx)
}

func (e *expander) unfilled(ctx context.Context) (int64, error) {
	var n int64
	s := e.Spec
	err := e.s.Conn.QueryRowContext(ctx, "SELECT count(*) FROM "+s.table()+" WHERE "+QuoteIdent(s.oldName())+" IS NOT NULL AND "+
		QuoteIdent(s.Name)+" IS NULL").Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count rows without a new value in %s: %w", s.table(), err)
	}
	return n, nil
}

func (e *expander) close(ctx context.Context, tx *sql.Tx, result string, statements []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+StateSchema+`.expand WHERE table_id = $1`, e.Spec.Table); err != nil {
		return err
	}
	plan := ""
	for _, q := range statements {
		plan += q + ";\n"
	}
	rec := e.Record
	_, err := tx.ExecContext(ctx, `INSERT INTO `+StateSchema+`.audit (actor, command, version, from_snapshot, to_snapshot, result, plan)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, rec.Actor, rec.Command, nullIf(rec.Version), rec.From, rec.Snapshot, result, plan)
	return err
}
