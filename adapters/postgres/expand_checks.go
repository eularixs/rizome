package postgres

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func (c ExpandColumn) With(using string) ExpandColumn {
	c.Using = using
	return c
}

func (c ExpandColumn) WithType(typ string) ExpandColumn {
	c.To = typ
	return c
}

func (f *ColumnFacts) Refusals() []string { return f.refusals }

func (f *ColumnFacts) HasKey() bool { return len(f.key) > 0 }

func (f *ColumnFacts) Watch() string { return f.watch() }

func (f *ColumnFacts) Names() []string {
	var out []string
	for _, x := range f.Indexes {
		out = append(out, "index "+x.Name+" "+x.Constraint)
	}
	for _, k := range f.Constraints {
		out = append(out, "constraint "+k.Name)
	}
	for _, d := range f.Dependents {
		out = append(out, d.ID)
	}
	slices.Sort(out)
	return out
}

var integerMax = map[string]int64{"smallint": 32767, "integer": 2147483647, "bigint": 9223372036854775807}

func (f *ColumnFacts) SequenceProblem(ctx context.Context, db *sql.DB, c ExpandColumn) (string, error) {
	for _, s := range f.Sequences {
		limit, ok := integerMax[c.To]
		switch {
		case !ok:
			return "the column owns the sequence " + s.Name + " and " + c.To + " is not an integer type", nil
		case s.Default && !strings.HasPrefix(c.Default, "nextval("):
			return "the sequence " + s.Name + " would be dropped with the old column", nil
		}
		var last int64
		if err := db.QueryRowContext(ctx, "SELECT last_value FROM "+s.Name).Scan(&last); err != nil {
			return "", err
		}
		if last > limit {
			return "the sequence " + s.Name + " is past the largest " + c.To, nil
		}
	}
	return "", nil
}

func (s *ExpandSpec) NameTaken(ctx context.Context, db *sql.DB) (string, error) {
	names := []string{s.newName(), s.oldName(), s.nnName()}
	for _, t := range append(slices.Clone(s.Twins), s.Constraints...) {
		names = append(names, t.Name)
	}
	for _, name := range names {
		var taken bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass($1) AND attname = $2)
			OR EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = $2)
			OR to_regclass($3) IS NOT NULL`, s.table(), name, s.inSchema(name)).Scan(&taken)
		if err != nil || taken {
			return name, err
		}
	}
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM (
		SELECT tgname::text AS name FROM pg_trigger WHERE tgrelid = to_regclass($1) AND tgname IN ('`+syncTrigger+`', '`+retireTrigger+`')
		UNION ALL SELECT proname::text FROM pg_proc WHERE oid IN (to_regprocedure($2), to_regprocedure($3))) x LIMIT 1`,
		s.table(), s.syncFn()+"()", s.retireFn()+"()").Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

func (s *ExpandSpec) Scratch(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	run := append([]string{"SET search_path = public", "CREATE SCHEMA IF NOT EXISTS " + StateSchema}, s.Statements.Prepare...)
	run = append(run, s.Statements.Indexes...)
	run = append(run, s.Statements.Validate...)
	run = append(run, "BEGIN")
	run = append(run, s.Statements.Swap...)
	run = append(run, "COMMIT")
	run = append(run, s.Statements.Contract...)
	for _, q := range run {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
			return errors.New(firstLine(q) + ": " + err.Error())
		}
	}
	return nil
}

func RewritesLarge(ctx context.Context, db *sql.DB, c ExpandColumn, to string, size int64) (bool, error) {
	var total int64
	var binary bool
	err := db.QueryRowContext(ctx, `SELECT pg_total_relation_size(to_regclass($1)),
		to_regtype($2) = to_regtype($3) OR EXISTS (SELECT 1 FROM pg_cast WHERE castsource = to_regtype($2) AND casttarget = to_regtype($3) AND castmethod = 'b')`,
		qname(c.Schema, c.Table), c.From, to).Scan(&total, &binary)
	if err != nil || total < size {
		return false, err
	}
	return !binary || !widens(c.From, to), nil
}

var typmodRe = regexp.MustCompile(`\((\d+)(,\d+)?\)`)

func widens(from, to string) bool {
	a, b := typmodRe.FindStringSubmatch(from), typmodRe.FindStringSubmatch(to)
	if b == nil || a == nil {
		return b == nil
	}
	old, _ := strconv.Atoi(a[1])
	size, _ := strconv.Atoi(b[1])
	return a[2] == b[2] && size >= old
}
