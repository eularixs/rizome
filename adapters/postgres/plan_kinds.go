package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

// Error codes of changes to domains and enums that cannot be planned.
const (
	CodeDomainType   = "DOMAIN_TYPE_CHANGED"
	CodeEnumInDomain = "ENUM_IN_DOMAIN"
)

const hazardEnumReplaced = "ENUM_REPLACED"

type kindPlan struct {
	replaced       []string
	labels         []Step
	creates, drops []string
}

func diffKinds(from, to *Catalog) (kindPlan, model.Errors) {
	var k kindPlan
	var errs model.Errors
	for _, id := range sortedKeys(to.Enums) {
		e, old := to.Enums[id], from.Enums[id]
		switch {
		case old == nil:
			k.creates = append(k.creates, e.createSQL())
		case slices.Equal(old.Labels, e.Labels):
		case subsequence(old.Labels, e.Labels):
			k.labels = append(k.labels, Step{Online: true, Before: true, Node: id, Statements: addValues(old, e)})
		default:
			k.replaced = append(k.replaced, id)
			for _, u := range from.Graph.Dependents(id) {
				if from.Domains[u] != nil {
					errs = append(errs, &model.Error{Code: CodeEnumInDomain, Node: id,
						Msg: "labels are removed or reordered, which replaces the type, and " + u + " is built on it",
						Fix: "keep every label in its order (new ones can be added), or remove " + u + " first"})
				}
			}
		}
	}
	for _, id := range sortedKeys(to.Domains) {
		d, old := to.Domains[id], from.Domains[id]
		switch {
		case old == nil:
			k.creates = append(k.creates, d.createSQL())
		case old.Type != d.Type || old.Collation != d.Collation:
			errs = append(errs, &model.Error{Code: CodeDomainType, Node: id,
				Msg: fmt.Sprintf("the base type changes from %s to %s; Postgres cannot alter it", old.Type, d.Type),
				Fix: "create a domain with a new name and move the columns to it"})
		default:
			k.creates = append(k.creates, alterDomain(old, d)...)
		}
	}
	for _, id := range sortedKeys(from.Domains) {
		if to.Domains[id] == nil {
			k.drops = append(k.drops, from.dropSQL(id))
		}
	}
	for _, id := range sortedKeys(from.Enums) {
		if to.Enums[id] == nil {
			k.drops = append(k.drops, from.dropSQL(id))
		}
	}
	return k, errs
}

func subsequence(old, next []string) bool {
	i := 0
	for _, l := range next {
		if i < len(old) && old[i] == l {
			i++
		}
	}
	return i == len(old)
}

func addValues(old, next *Enum) []string {
	var out []string
	for i, l := range next.Labels {
		if slices.Contains(old.Labels, l) {
			continue
		}
		q := "ALTER TYPE " + qname(next.Schema, next.Name) + " ADD VALUE " + literal(l)
		switch {
		case i > 0:
			q += " AFTER " + literal(next.Labels[i-1])
		case len(old.Labels) > 0:
			q += " BEFORE " + literal(old.Labels[0])
		}
		out = append(out, q)
	}
	return out
}

func alterDomain(old, next *Domain) []string {
	head := "ALTER DOMAIN " + qname(next.Schema, next.Name)
	var out []string
	for _, k := range old.Constraints {
		if !slices.Contains(next.Constraints, k) {
			out = append(out, head+" DROP CONSTRAINT "+QuoteIdent(k[0]))
		}
	}
	switch {
	case old.Default == next.Default:
	case next.Default == "":
		out = append(out, head+" DROP DEFAULT")
	default:
		out = append(out, head+" SET DEFAULT "+next.Default)
	}
	switch {
	case old.NotNull == next.NotNull:
	case next.NotNull:
		out = append(out, head+" SET NOT NULL")
	default:
		out = append(out, head+" DROP NOT NULL")
	}
	for _, k := range next.Constraints {
		if !slices.Contains(old.Constraints, k) {
			out = append(out, head+" ADD CONSTRAINT "+QuoteIdent(k[0])+" "+k[1])
		}
	}
	return out
}

func (c *Catalog) dropConstraintSQL(id string) string {
	t, name := c.parentOf(id)
	if t == nil || !slices.ContainsFunc(t.Constraints, func(k *Constraint) bool {
		return k.ID == id && (k.Type == "c" || k.Type == "x" || k.Type == "f")
	}) {
		return ""
	}
	return "ALTER TABLE " + qname(t.Schema, t.Name) + " DROP CONSTRAINT " + QuoteIdent(name)
}

func (c *Catalog) releaseColumns(deps map[string]bool) []string {
	var out []string
	for _, id := range sortedKeys(deps) {
		if !strings.HasPrefix(id, "column:") {
			continue
		}
		t, name := c.parentOf(id)
		if t == nil {
			continue
		}
		col := column(t, name)
		for _, k := range col.Inline {
			if k.Type == "c" || k.Type == "x" {
				out = append(out, "ALTER TABLE "+qname(t.Schema, t.Name)+" DROP CONSTRAINT "+QuoteIdent(k.Name))
			}
		}
		if col.Default != "" && col.Generated == "" && col.Identity == "" && col.seq == "" {
			out = append(out, "ALTER TABLE "+qname(t.Schema, t.Name)+" ALTER COLUMN "+QuoteIdent(name)+" DROP DEFAULT")
		}
	}
	return out
}

func column(t *Table, name string) *Column {
	if t == nil {
		return nil
	}
	for _, c := range t.Columns {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func replaceEnum(ctx context.Context, db *sql.DB, from, to *Catalog, id string) (stmts []string, dropOld string, err error) {
	e := to.Enums[id]
	rows, err := db.QueryContext(ctx, `SELECT a.atttypid = t.typarray, n.nspname, c.relname, a.attname
		FROM pg_type t JOIN pg_namespace tn ON tn.oid = t.typnamespace
		JOIN pg_attribute a ON a.atttypid IN (t.oid, t.typarray) AND NOT a.attisdropped
		JOIN pg_class c ON c.oid = a.attrelid AND c.relkind = 'r' JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE tn.nspname = $1 AND t.typname = $2 ORDER BY 2, 3, 4`, e.Schema, e.Name)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	old := clip(e.Name, maxIdent-len("_rz_old")) + "_rz_old"
	stmts = []string{"ALTER TYPE " + qname(e.Schema, e.Name) + " RENAME TO " + QuoteIdent(old), e.createSQL()}
	for rows.Next() {
		var array bool
		var schema, table, name string
		if err := rows.Scan(&array, &schema, &table, &name); err != nil {
			return nil, "", err
		}
		tableID := model.ID(model.KindTable, schema, table, "")
		was, want := column(from.Tables[tableID], name), column(to.Tables[tableID], name)
		if was == nil || want == nil || was.Type != want.Type {
			continue
		}
		typ, text := qname(e.Schema, e.Name), "text"
		if array {
			typ, text = typ+"[]", "text[]"
		}
		col := QuoteIdent(name)
		stmts = append(stmts, "ALTER TABLE "+qname(schema, table)+" ALTER COLUMN "+col+" TYPE "+typ+" USING "+col+"::"+text+"::"+typ)
	}
	return stmts, "DROP TYPE " + qname(e.Schema, old), rows.Err()
}
