package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/eularixs/rizome/internal/core/model"
)

type renamedTable struct {
	schema, name, was string
	cols              map[string]string
}

type ownedName struct {
	table              *renamedTable
	name, kind, column string
}

func renameObjects(ctx context.Context, db *sql.DB, renames map[string]string, from, to *Catalog) ([]string, error) {
	var out []string
	run := func(q string) error {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
		out = append(out, q)
		return nil
	}
	ids := sortedKeys(renames)

	current := maps.Clone(from.Tables)
	touched := map[string]*renamedTable{}
	for _, id := range ids {
		old, want := from.Tables[renames[id]], to.Tables[id]
		if old == nil || want == nil || from.Tables[id] != nil {
			continue
		}
		if err := run("ALTER TABLE " + quoted(old.Schema, old.Name) + " RENAME TO " + quoted(want.Name)); err != nil {
			return nil, err
		}
		current[id] = old
		touched[id] = &renamedTable{schema: old.Schema, name: want.Name, was: old.Name, cols: map[string]string{}}
	}

	for _, id := range ids {
		if !strings.HasPrefix(id, "column:") {
			continue
		}
		tableID, name := splitColumnID(id)
		_, was := splitColumnID(renames[id])
		t, want := current[tableID], to.Tables[tableID]
		if t == nil || want == nil || !hasColumn(t, was) || hasColumn(t, name) || !hasColumn(want, name) {
			continue
		}
		rt := touched[tableID]
		if rt == nil {
			rt = &renamedTable{schema: t.Schema, name: t.Name, was: t.Name, cols: map[string]string{}}
			touched[tableID] = rt
		}
		if err := run("ALTER TABLE " + quoted(rt.schema, rt.name) + " RENAME COLUMN " + quoted(was) + " TO " + quoted(name)); err != nil {
			return nil, err
		}
		rt.cols[name] = was
	}

	var constraints, sequences []ownedName
	for _, tableID := range sortedKeys(touched) {
		t := touched[tableID]
		if err := eachName(ctx, db, t, `SELECT co.conname, co.contype::text, coalesce((SELECT string_agg(a.attname, E'\x1f' ORDER BY k.o)
			FROM unnest(co.conkey) WITH ORDINALITY k(num, o) JOIN pg_attribute a ON a.attrelid = co.conrelid AND a.attnum = k.num), '')
			FROM pg_constraint co JOIN pg_class c ON c.oid = co.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE co.contype IN ('p', 'u', 'c', 'x', 'f') AND n.nspname = $1 AND c.relname = $2`, &constraints); err != nil {
			return nil, err
		}
		if err := eachName(ctx, db, t, `SELECT s.relname, 's', a.attname FROM pg_depend d
			JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S'
			JOIN pg_class c ON c.oid = d.refobjid JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.refobjsubid
			WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'a'
			AND n.nspname = $1 AND c.relname = $2`, &sequences); err != nil {
			return nil, err
		}
	}
	byName := func(a, b ownedName) int {
		return cmp.Or(strings.Compare(a.name, b.name), strings.Compare(a.table.name, b.table.name))
	}
	slices.SortFunc(constraints, byName)
	slices.SortFunc(sequences, byName)
	for _, k := range constraints {
		want, ok := k.renamedTo()
		if !ok || hasConstraint(to.Tables[model.ID(model.KindTable, k.table.schema, k.table.name, "")], k.name) {
			continue
		}
		if err := run("ALTER TABLE " + quoted(k.table.schema, k.table.name) + " RENAME CONSTRAINT " + quoted(k.name) + " TO " + quoted(want)); err != nil {
			return nil, err
		}
	}
	for _, s := range sequences {
		if want, ok := s.renamedTo(); ok {
			if err := run("ALTER SEQUENCE " + quoted(s.table.schema, s.name) + " RENAME TO " + quoted(want)); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func (c *Catalog) DeclaredConstraints(source, name string, renames map[string]string, declared func(id string) bool) []string {
	t := c.Tables[source]
	if t == nil {
		return nil
	}
	tableID := model.ID(model.KindTable, t.Schema, name, "")
	after := &renamedTable{schema: t.Schema, name: name, was: t.Name, cols: map[string]string{}}
	newName := map[string]string{}
	for id, old := range renames {
		if !strings.HasPrefix(id, "column:") {
			continue
		}
		table, col := splitColumnID(id)
		_, was := splitColumnID(old)
		if table == tableID && declared(id) && hasColumn(t, was) && !hasColumn(t, col) {
			after.cols[col], newName[was] = was, col
		}
	}
	var out []string
	for _, k := range t.Constraints {
		cols := make([]string, len(k.columns))
		for i, col := range k.columns {
			cols[i] = cmp.Or(newName[col], col)
		}
		want, renamed := ownedName{table: after, name: k.Name, kind: k.Type, column: strings.Join(cols, "\x1f")}.renamedTo()
		if declared(model.ID(k.kind(), t.Schema, name, k.Name)) || (renamed && declared(model.ID(k.kind(), t.Schema, name, want))) {
			out = append(out, k.ID)
		}
	}
	return out
}

func eachName(ctx context.Context, db *sql.DB, t *renamedTable, query string, out *[]ownedName) error {
	rows, err := db.QueryContext(ctx, query, t.schema, t.name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		n := ownedName{table: t}
		if err := rows.Scan(&n.name, &n.kind, &n.column); err != nil {
			return err
		}
		*out = append(*out, n)
	}
	return rows.Err()
}

func (n ownedName) renamedTo() (string, bool) {
	var cols, was []string
	if n.column != "" {
		cols = strings.Split(n.column, "\x1f")
	}
	for _, c := range cols {
		was = append(was, cmp.Or(n.table.cols[c], c))
	}
	old, want := postgresName(n.kind, n.table.was, was), postgresName(n.kind, n.table.name, cols)
	return want, n.name == old && old != want
}

func postgresName(kind, table string, cols []string) string {
	label := map[string]string{"p": "pkey", "u": "key", "c": "check", "x": "excl", "f": "fkey", "s": "seq"}[kind]
	if kind == "p" || (kind == "c" && len(cols) != 1) {
		cols = nil
	}
	col := strings.Join(cols, "_")
	room := maxIdent - len(label) - 1
	if col != "" {
		room--
	}
	n, m := len(table), len(col)
	for n+m > room {
		if n > m {
			n--
		} else {
			m--
		}
	}
	name := clip(table, n)
	if col != "" {
		name += "_" + clip(col, m)
	}
	return name + "_" + label
}

func clip(s string, n int) string {
	for n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:min(n, len(s))]
}

func splitColumnID(id string) (table, column string) {
	i := strings.LastIndex(id, ".")
	return "table:" + strings.TrimPrefix(id[:i], "column:"), id[i+1:]
}

func hasColumn(t *Table, name string) bool {
	return slices.ContainsFunc(t.Columns, func(c *Column) bool { return c.Name == name })
}

func hasConstraint(t *Table, name string) bool {
	if t == nil {
		return false
	}
	named := func(k *Constraint) bool { return k.Name == name }
	return slices.ContainsFunc(t.Constraints, named) ||
		slices.ContainsFunc(t.Columns, func(c *Column) bool { return slices.ContainsFunc(c.Inline, named) })
}

func quoted(parts ...string) string {
	for i, p := range parts {
		parts[i] = `"` + strings.ReplaceAll(p, `"`, `""`) + `"`
	}
	return strings.Join(parts, ".")
}
