package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eularixs/rizome/internal/core/model"
	"github.com/jackc/pgx/v5/pgconn"
)

const expandDDL = `
CREATE TABLE IF NOT EXISTS ` + StateSchema + `.expand (
  table_id   text PRIMARY KEY,
  column_id  text NOT NULL,
  phase      text NOT NULL,
  spec       jsonb NOT NULL,
  cursor     jsonb,
  rows_done  bigint NOT NULL DEFAULT 0,
  last_error text,
  started_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);`

type ExpandRow struct {
	Spec     *ExpandSpec
	Phase    string
	RowsDone int64
}

func (t *Target) Expands(ctx context.Context) ([]ExpandRow, error) {
	var exists bool
	if err := t.DB.QueryRowContext(ctx, `SELECT to_regclass('`+StateSchema+`.expand') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return nil, err
	}
	var out []ExpandRow
	err := each(ctx, t.DB, `SELECT spec::text, phase, rows_done FROM `+StateSchema+`.expand ORDER BY column_id COLLATE "C"`, nil, func(r *sql.Rows) error {
		row := ExpandRow{Spec: &ExpandSpec{}}
		var spec string
		if err := r.Scan(&spec, &row.Phase, &row.RowsDone); err != nil {
			return err
		}
		out = append(out, row)
		return json.Unmarshal([]byte(spec), row.Spec)
	})
	return out, err
}

type ExpandRun struct {
	Spec       *ExpandSpec
	Column     ExpandColumn
	Record     Record
	Declared   Declared
	Last       bool
	Force      bool
	BatchSize  int
	BatchDelay time.Duration
	Hook       func(point string)
}

type expander struct {
	s *Session
	ExpandRun
}

func (e *expander) hook(point string) {
	if e.Hook != nil {
		e.Hook(point)
	}
}

func refused(code, node, msg, fix string) error {
	return model.Errors{{Code: code, Node: node, Msg: msg, Fix: fix}}
}

func (e *expander) fail(code, msg, fix string) error { return refused(code, e.Spec.Column, msg, fix) }

func (e *expander) changed(msg string) error {
	return e.fail(CodeExpandStateChanged, msg, "abort the change (rizome apply --abort) and start again")
}

func (e *expander) exec(ctx context.Context, q string) error {
	if _, err := e.s.Conn.ExecContext(ctx, q); err != nil {
		return fmt.Errorf("%s: %w", firstLine(q), err)
	}
	return nil
}

func (e *expander) prepareSession(ctx context.Context) error {
	session := []string{"SET search_path = public", "SET row_security = off", "SET statement_timeout = 0",
		"SET DateStyle = 'ISO'", "SET TimeZone = 'UTC'"}
	for _, set := range outputSettings {
		session = append(session, "SET "+set)
	}
	for _, q := range session {
		if err := e.exec(ctx, q); err != nil {
			return err
		}
	}
	if err := e.exec(ctx, stateDDL); err != nil {
		return fmt.Errorf("create %s: %w", StateSchema, err)
	}
	return e.exec(ctx, expandDDL)
}

func transient(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "55P03" || pe.Code == "40P01" || pe.Code == "40001")
}

func (e *expander) retry(ctx context.Context, fn func() error) error {
	wait := time.Second
	for i := 0; ; i++ {
		err := fn()
		if !transient(err) {
			return err
		}
		if i == 10 {
			return e.fail(CodeExpandLockTimeout, err.Error(), "run apply again when the table is quieter")
		}
		e.hook("retry")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, 30*time.Second)
	}
}

func (e *expander) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	return e.retry(ctx, func() error {
		tx, err := e.s.Conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for _, q := range []string{"SET LOCAL lock_timeout = '2s'", "SET LOCAL search_path = public"} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func execAll(ctx context.Context, tx *sql.Tx, statements []string) error {
	for _, q := range statements {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", firstLine(q), err)
		}
	}
	return nil
}

func (e *expander) row(ctx context.Context) (string, error) {
	var phase, spec string
	err := e.s.Conn.QueryRowContext(ctx, `SELECT phase, spec::text FROM `+StateSchema+`.expand WHERE table_id = $1`, e.Spec.Table).Scan(&phase, &spec)
	if errors.Is(err, sql.ErrNoRows) {
		return PhaseNone, nil
	}
	if err != nil {
		return "", err
	}
	s := &ExpandSpec{}
	if err := json.Unmarshal([]byte(spec), s); err != nil {
		return "", err
	}
	e.Spec = s
	return phase, nil
}

func (e *expander) setPhase(ctx context.Context, q execer, phase string) error {
	_, err := q.ExecContext(ctx, `UPDATE `+StateSchema+`.expand SET phase = $2, updated_at = now() WHERE table_id = $1`, e.Spec.Table, phase)
	return err
}

func (s *Session) Expand(ctx context.Context, run ExpandRun) error {
	e := &expander{s: s, ExpandRun: run}
	if err := e.prepareSession(ctx); err != nil {
		return err
	}
	phase, err := e.row(ctx)
	if err != nil {
		return err
	}
	steps := []struct {
		at  string
		run func(context.Context) error
	}{{PhaseNone, e.prepare}, {PhaseExpanded, e.backfill}, {PhaseBackfilled, e.build}, {PhaseReady, e.swap}}
	for _, step := range steps {
		if step.at != phase {
			continue
		}
		if err := step.run(ctx); err != nil {
			_, _ = s.Conn.ExecContext(ctx, `UPDATE `+StateSchema+`.expand SET last_error = $2 WHERE table_id = $1`, e.Spec.Table, err.Error())
			s.audit(ctx, run.Record, "failed: "+err.Error())
			return err
		}
		if phase, err = e.row(ctx); err != nil {
			return err
		}
	}
	if phase == PhaseAborting {
		return e.fail(CodeExpandInProgress, "an abort of this change did not finish", "rizome apply --abort")
	}
	return nil
}

type batch struct{ lo, hi []string }

func (e *expander) where(b batch) (string, []any) {
	var args []any
	var names []string
	for _, k := range e.Spec.Key {
		names = append(names, e.Spec.table()+"."+QuoteIdent(k.Name))
	}
	side := func(op string, values []string) string {
		var params []string
		for i, v := range values {
			args = append(args, v)
			params = append(params, "$"+strconv.Itoa(len(args))+"::text::"+e.Spec.Key[i].Type)
		}
		return "(" + strings.Join(names, ", ") + ") " + op + " (" + strings.Join(params, ", ") + ")"
	}
	parts := []string{"true"}
	if b.lo != nil {
		parts = append(parts, side(">", b.lo))
	}
	if b.hi != nil {
		parts = append(parts, side("<=", b.hi))
	}
	return strings.Join(parts, " AND "), args
}

func (e *expander) keyAt(ctx context.Context, tx *sql.Tx, b batch, n int) ([]string, error) {
	var cols, order []string
	for _, k := range e.Spec.Key {
		name := e.Spec.table() + "." + QuoteIdent(k.Name)
		cols = append(cols, name+"::text")
		order = append(order, name)
	}
	where, args := e.where(b)
	out := make([]string, len(cols))
	dest := make([]any, len(cols))
	for i := range out {
		dest[i] = &out[i]
	}
	err := tx.QueryRowContext(ctx, "SELECT "+strings.Join(cols, ", ")+" FROM "+e.Spec.table()+" WHERE "+where+
		" ORDER BY "+strings.Join(order, ", ")+" OFFSET "+strconv.Itoa(n-1)+" LIMIT 1", args...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return out, err
}

func (e *expander) walk(ctx context.Context, start []string, fn func(*sql.Tx, batch) error) error {
	size := max(e.BatchSize, 1)
	for lo := start; ; {
		var hi []string
		err := e.tx(ctx, func(tx *sql.Tx) error {
			var err error
			if hi, err = e.keyAt(ctx, tx, batch{lo: lo}, size); err != nil {
				return err
			}
			return fn(tx, batch{lo, hi})
		})
		if err != nil || hi == nil {
			return err
		}
		lo = hi
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(e.BatchDelay):
		}
	}
}

func dataError(err error) (string, bool) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "22") || strings.HasPrefix(pe.Code, "23") || pe.Code == "P0001") {
		return pe.Message, true
	}
	return "", false
}

var errRollback = errors.New("rollback")

func (e *expander) probe(ctx context.Context, b batch) error {
	s := e.Spec
	err := e.tx(ctx, func(tx *sql.Tx) error {
		kind := s.To
		if s.Collation != "" {
			kind += " COLLATE " + QuoteIdent(s.Collation)
		}
		if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE rz_probe (v "+kind+") ON COMMIT DROP"); err != nil {
			return err
		}
		where, args := e.where(b)
		if _, err := tx.ExecContext(ctx, "INSERT INTO rz_probe SELECT "+s.Using+" FROM "+s.table()+" WHERE "+where, args...); err != nil {
			return err
		}
		return errRollback
	})
	if errors.Is(err, errRollback) {
		return nil
	}
	return err
}

func (e *expander) badKey(ctx context.Context, b batch, size int, cause error) error {
	for size > 1 {
		half := size / 2
		var mid []string
		if err := e.tx(ctx, func(tx *sql.Tx) error {
			var err error
			mid, err = e.keyAt(ctx, tx, b, half)
			return err
		}); err != nil {
			return err
		}
		if mid == nil {
			size = half
			continue
		}
		err := e.probe(ctx, batch{b.lo, mid})
		switch {
		case err != nil:
			b.hi, size, cause = mid, half, err
		default:
			b.lo, size = mid, size-half
		}
	}
	var key []string
	if err := e.tx(ctx, func(tx *sql.Tx) error {
		var err error
		key, err = e.keyAt(ctx, tx, b, 1)
		return err
	}); err != nil {
		return err
	}
	msg, _ := dataError(cause)
	return e.conversion("value at key " + e.keyText(key) + " cannot be converted: " + msg)
}

func (e *expander) keyText(key []string) string {
	var parts []string
	for i, v := range key {
		parts = append(parts, e.Spec.Key[i].Name+"="+v)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

func (e *expander) conversion(msg string) error {
	return e.fail(CodeExpandConversion, msg, "fix the data or the using expression")
}

func (e *expander) preflight(ctx context.Context) error {
	s := e.Spec
	if !s.SkipBackfill {
		var lo []string
		size := max(e.BatchSize, 1)
		for {
			var hi []string
			if err := e.tx(ctx, func(tx *sql.Tx) error {
				var err error
				hi, err = e.keyAt(ctx, tx, batch{lo: lo}, size)
				return err
			}); err != nil {
				return err
			}
			b := batch{lo, hi}
			if err := e.probe(ctx, b); err != nil {
				if _, ok := dataError(err); !ok {
					return err
				}
				return e.badKey(ctx, b, size, err)
			}
			if s.NotNull {
				var key []string
				if err := e.tx(ctx, func(tx *sql.Tx) error {
					where, args := e.where(b)
					var one int
					err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+s.table()+" WHERE "+where+" AND (("+s.Using+")::"+s.To+") IS NULL", args...).Scan(&one)
					if err == nil && one > 0 {
						key = []string{strconv.Itoa(one)}
					}
					return err
				}); err != nil {
					return err
				}
				if key != nil {
					return e.conversion(key[0] + " value(s) convert to null, but the column is NOT NULL")
				}
			}
			if hi == nil {
				break
			}
			lo = hi
		}
	}
	return e.collisions(ctx)
}

func (e *expander) collisions(ctx context.Context) error {
	s := e.Spec
	err := e.tx(ctx, func(tx *sql.Tx) error {
		var columns []string
		if err := each(ctx, tx, `SELECT attname FROM pg_attribute WHERE attrelid = to_regclass($1) AND attnum > 0 AND NOT attisdropped
			ORDER BY attnum`, []any{s.table()}, func(r *sql.Rows) error {
			var name string
			if err := r.Scan(&name); err != nil {
				return err
			}
			column := QuoteIdent(name)
			if name == s.Name {
				column = "(" + s.Using + ")::" + s.To
				if s.Collation != "" {
					column += " COLLATE " + QuoteIdent(s.Collation)
				}
				column += " AS " + QuoteIdent(name)
			}
			columns = append(columns, column)
			return nil
		}); err != nil {
			return err
		}
		for _, twin := range s.Twins {
			var keys []string
			var where string
			var distinct bool
			if err := each(ctx, tx, `SELECT '(' || pg_get_indexdef(i.indexrelid, k, true) || ')', coalesce(pg_get_expr(i.indpred, i.indrelid), 'true'),
				coalesce(to_jsonb(i) ->> 'indnullsnotdistinct', 'false') <> 'true'
				FROM pg_index i, generate_series(1, i.indnkeyatts) k WHERE i.indexrelid = to_regclass($1) AND i.indisunique ORDER BY k`,
				[]any{s.inSchema(twin.Was)}, func(r *sql.Rows) error {
					var key string
					err := r.Scan(&key, &where, &distinct)
					keys = append(keys, key)
					return err
				}); err != nil {
				return err
			}
			if len(keys) == 0 {
				continue
			}
			if distinct {
				for _, key := range keys {
					where = "(" + where + ") AND " + key + " IS NOT NULL"
				}
			}
			var found bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM (SELECT "+strings.Join(columns, ", ")+" FROM "+s.table()+
				") AS v WHERE "+where+" GROUP BY "+strings.Join(keys, ", ")+" HAVING count(*) > 1)").Scan(&found); err != nil {
				return err
			}
			if found {
				return e.conversion("two rows collide in unique index " + twin.Was + " after the conversion")
			}
		}
		return nil
	})
	if msg, ok := dataError(err); ok {
		return e.conversion("a row cannot be converted: " + msg)
	}
	return err
}

func (e *expander) prepare(ctx context.Context) error {
	if err := e.preflight(ctx); err != nil {
		return err
	}
	e.hook("preflight")
	s := e.Spec
	phase := PhaseExpanded
	if s.SkipBackfill {
		phase = PhaseBackfilled
	}
	err := e.tx(ctx, func(tx *sql.Tx) error {
		if err := execAll(ctx, tx, s.Statements.Prepare); err != nil {
			return err
		}
		xmin, err := triggerXmin(ctx, tx, s, syncTrigger, s.syncFn())
		if err != nil {
			return err
		}
		s.Xmin = xmin
		_, err = tx.ExecContext(ctx, `INSERT INTO `+StateSchema+`.expand (table_id, column_id, phase, spec) VALUES ($1, $2, $3, $4)`,
			s.Table, s.Column, phase, string(mustJSON(s)))
		return err
	})
	if err != nil {
		return err
	}
	e.hook("prepared")
	return nil
}

func triggerXmin(ctx context.Context, tx *sql.Tx, s *ExpandSpec, trigger, function string) (string, error) {
	var out string
	err := tx.QueryRowContext(ctx, `SELECT t.xmin::text || '/' || p.xmin::text FROM pg_trigger t JOIN pg_proc p ON p.oid = t.tgfoid
		WHERE t.tgrelid = to_regclass($1) AND t.tgname = $2 AND t.tgenabled = 'A' AND p.oid = to_regprocedure($3)`,
		s.table(), trigger, function+"()").Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return out, err
}

func (e *expander) backfill(ctx context.Context) error {
	s := e.Spec
	var cursor []string
	var raw sql.NullString
	if err := e.s.Conn.QueryRowContext(ctx, `SELECT cursor::text FROM `+StateSchema+`.expand WHERE table_id = $1`, s.Table).Scan(&raw); err != nil {
		return err
	}
	if raw.Valid {
		if err := json.Unmarshal([]byte(raw.String), &cursor); err != nil {
			return err
		}
	}
	err := e.walk(ctx, cursor, func(tx *sql.Tx, b batch) error {
		where, args := e.where(b)
		res, err := tx.ExecContext(ctx, s.backfillSQL(where), args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if b.hi == nil {
			_, err = tx.ExecContext(ctx, `UPDATE `+StateSchema+`.expand SET rows_done = rows_done + $2, phase = 'backfilled', updated_at = now()
				WHERE table_id = $1`, s.Table, n)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE `+StateSchema+`.expand SET cursor = $3, rows_done = rows_done + $2, updated_at = now()
				WHERE table_id = $1`, s.Table, n, string(mustJSON(b.hi)))
		}
		if err == nil {
			e.hook("batch-uncommitted")
		}
		return err
	})
	if msg, ok := dataError(err); ok {
		return e.conversion("the backfill cannot convert a row: " + msg)
	}
	if err == nil {
		e.hook("backfilled")
	}
	return err
}

func (e *expander) index(ctx context.Context, twin Twin, create string) error {
	s := e.Spec
	name := s.inSchema(twin.Name)
	var def string
	var valid bool
	err := e.s.Conn.QueryRowContext(ctx, `SELECT pg_get_indexdef(indexrelid), indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, name).Scan(&def, &valid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case !valid:
		if err := e.exec(ctx, "DROP INDEX CONCURRENTLY "+name); err != nil {
			return err
		}
	case def != twin.Def:
		return e.changed("index " + twin.Name + " is not the one rizome builds")
	default:
		return nil
	}
	for _, q := range []string{"SET lock_timeout = 0", create} {
		if err := e.exec(ctx, q); err != nil {
			var invalid bool
			_ = e.s.Conn.QueryRowContext(ctx, `SELECT NOT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, name).Scan(&invalid)
			if invalid {
				_, _ = e.s.Conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+name)
			}
			if msg, ok := dataError(err); ok {
				return e.conversion("index " + twin.Was + " cannot be built: " + msg)
			}
			return err
		}
	}
	return e.exec(ctx, "RESET lock_timeout")
}

func (e *expander) constraint(ctx context.Context, name, add, validate string) error {
	s := e.Spec
	var valid bool
	err := e.s.Conn.QueryRowContext(ctx, `SELECT convalidated FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = $2`, s.table(), name).Scan(&valid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := e.tx(ctx, func(tx *sql.Tx) error { return execAll(ctx, tx, []string{add}) }); err != nil {
			return err
		}
		e.hook("constraint-added:" + name)
	case err != nil:
		return err
	case valid:
		return nil
	}
	err = e.tx(ctx, func(tx *sql.Tx) error { return execAll(ctx, tx, []string{validate}) })
	if msg, ok := dataError(err); ok {
		return e.conversion("constraint " + name + " does not hold: " + msg)
	}
	if err == nil {
		e.hook("constraint-validated:" + name)
	}
	return err
}

func (e *expander) build(ctx context.Context) error {
	s := e.Spec
	for i, twin := range s.Twins {
		if err := e.index(ctx, twin, s.Statements.Indexes[i]); err != nil {
			return err
		}
		e.hook("index:" + twin.Was)
	}
	v := s.Statements.Validate
	for i, twin := range s.Constraints {
		if err := e.constraint(ctx, twin.Name, v[2*i], v[2*i+1]); err != nil {
			return err
		}
	}
	if s.NotNull {
		nn := v[2*len(s.Constraints):]
		var done bool
		if err := e.s.Conn.QueryRowContext(ctx, `SELECT attnotnull FROM pg_attribute WHERE attrelid = to_regclass($1) AND attname = $2`,
			s.table(), s.newName()).Scan(&done); err != nil {
			return err
		}
		if !done {
			if err := e.constraint(ctx, s.nnName(), nn[0], nn[1]); err != nil {
				return err
			}
			if err := e.tx(ctx, func(tx *sql.Tx) error { return execAll(ctx, tx, nn[2:3]) }); err != nil {
				return err
			}
			e.hook("notnull-set")
		}
		if err := e.tx(ctx, func(tx *sql.Tx) error {
			return execAll(ctx, tx, []string{"ALTER TABLE " + s.table() + " DROP CONSTRAINT IF EXISTS " + QuoteIdent(s.nnName())})
		}); err != nil {
			return err
		}
		e.hook("notnull-done")
	}
	if err := e.tx(ctx, func(tx *sql.Tx) error {
		return execAll(ctx, tx, []string{"ANALYZE " + s.table() + " (" + QuoteIdent(s.newName()) + ")"})
	}); err != nil {
		return err
	}
	e.hook("analyzed")
	if !s.SkipBackfill {
		if err := e.verify(ctx); err != nil {
			return err
		}
	}
	if err := e.setPhase(ctx, e.s.Conn, PhaseReady); err != nil {
		return err
	}
	e.hook("ready")
	return nil
}

func (e *expander) verify(ctx context.Context) error {
	s := e.Spec
	count := func(tx *sql.Tx, b batch) (int, error) {
		where, args := e.where(b)
		var n int
		err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+s.table()+" WHERE "+where+" AND "+s.stale(), args...).Scan(&n)
		return n, err
	}
	err := e.walk(ctx, nil, func(tx *sql.Tx, b batch) error {
		n, err := count(tx, b)
		if err != nil || n == 0 {
			return err
		}
		where, args := e.where(b)
		if _, err := tx.ExecContext(ctx, s.backfillSQL(where), args...); err != nil {
			return err
		}
		if n, err = count(tx, b); err != nil || n == 0 {
			return err
		}
		return e.fail(CodeExpandVerify, fmt.Sprintf("%d row(s) still differ after they were filled again", n),
			"abort the change (rizome apply --abort) and report it")
	})
	if msg, ok := dataError(err); ok {
		return e.conversion("a row cannot be converted: " + msg)
	}
	return err
}

func (e *expander) recheck(ctx context.Context, tx *sql.Tx) (*ColumnFacts, error) {
	s := e.Spec
	xmin, err := triggerXmin(ctx, tx, s, syncTrigger, s.syncFn())
	if err != nil {
		return nil, err
	}
	if xmin != s.Xmin {
		return nil, e.changed("the sync trigger or its function was changed or disabled, so rows may be stale")
	}
	cat, err := ReadCatalogTx(ctx, tx, e.Declared, e.Record.Managed)
	if err != nil {
		return nil, err
	}
	f, err := inspectColumn(ctx, tx, e.Column)
	if err != nil {
		return nil, err
	}
	if err := f.restore(ctx, tx, cat); err != nil {
		return nil, err
	}
	if len(f.refusals) > 0 {
		return nil, e.fail(CodeExpandRefused, strings.Join(f.refusals, "; "), "remove the object, or abort the change")
	}
	if f.watch() != s.Watch {
		return nil, e.changed("the column, its indexes, constraints, grants or dependents changed since the change started")
	}
	for _, twin := range s.Twins {
		var def string
		var valid bool
		err := tx.QueryRowContext(ctx, `SELECT pg_get_indexdef(indexrelid), indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`,
			s.inSchema(twin.Name)).Scan(&def, &valid)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (!valid || def != twin.Def)) {
			return nil, e.changed("index " + twin.Name + " is missing, invalid or changed")
		}
		if err != nil {
			return nil, err
		}
	}
	names := make([]string, len(s.Constraints))
	for i, k := range s.Constraints {
		names[i] = k.Name
	}
	for _, name := range names {
		var valid bool
		err := tx.QueryRowContext(ctx, `SELECT convalidated FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = $2`, s.table(), name).Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !valid) {
			return nil, e.changed("constraint " + name + " is missing or not validated")
		}
		if err != nil {
			return nil, err
		}
	}
	return f, nil
}

func (e *expander) swap(ctx context.Context) error {
	s := e.Spec
	err := e.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+s.table()+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
		before, err := e.recheck(ctx, tx)
		if err != nil {
			return err
		}
		if err := execAll(ctx, tx, s.Statements.Swap); err != nil {
			return err
		}
		cat, err := ReadCatalogTx(ctx, tx, e.Declared, e.Record.Managed)
		if err != nil {
			return err
		}
		after, err := inspectColumn(ctx, tx, e.Column)
		if err != nil {
			return err
		}
		if err := after.restore(ctx, tx, cat); err != nil {
			return err
		}
		if !slices.Equal(dependentNames(after), dependentNames(before)) || keptText(after) != keptText(before) ||
			!slices.Equal(after.Grants, before.Grants) || after.Comment != before.Comment {
			return e.changed("grants, comments or dependents would not be the same after the swap")
		}
		xmin, err := triggerXmin(ctx, tx, s, retireTrigger, s.retireFn())
		if err != nil {
			return err
		}
		s.Xmin = xmin
		if err := e.record(ctx, tx, cat); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE `+StateSchema+`.expand SET phase = 'swapped', spec = $2, last_error = NULL, updated_at = now()
			WHERE table_id = $1`, s.Table, string(mustJSON(s))); err != nil {
			return err
		}
		e.hook("swap-uncommitted")
		return nil
	})
	if err != nil {
		return err
	}
	e.hook("swapped")
	return nil
}

func dependentNames(f *ColumnFacts) []string {
	var out []string
	for _, d := range f.Dependents {
		out = append(out, d.ID)
	}
	return out
}

func keptText(f *ColumnFacts) string { return f.kept() }

func (e *expander) record(ctx context.Context, tx *sql.Tx, cat *Catalog) error {
	rec := e.Record
	for _, id := range sortedKeys(e.Spec.Expect) {
		if rec.Hashes[id] == "" {
			continue
		}
		if err := upsert(ctx, tx, cat, rec, id); err != nil {
			return err
		}
	}
	if e.Last {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+StateSchema+`.target (id, version, snapshot, updated_at) VALUES (true, $1, $2, now())
			ON CONFLICT (id) DO UPDATE SET version = $1, snapshot = $2, updated_at = now()`, nullIf(rec.Version), rec.Snapshot); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO `+StateSchema+`.audit (actor, command, version, from_snapshot, to_snapshot, result, plan, nodes)
		VALUES ($1, $2, $3, $4, $5, 'applied', $6, $7)`, rec.Actor, rec.Command, nullIf(rec.Version), rec.From, rec.Snapshot,
		e.Spec.Script(), string(mustJSON(rec.Hashes)))
	return err
}
