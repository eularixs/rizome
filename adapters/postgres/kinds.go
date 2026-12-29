package postgres

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

// Enum is an enum type node.
type Enum struct {
	ID, Schema, Name string
	Labels           []string
}

// Domain is a domain node.
type Domain struct {
	ID, Schema, Name         string
	Type, Collation, Default string
	NotNull                  bool
	Constraints              [][2]string
}

// Sequence is a standalone sequence node.
type Sequence struct {
	ID, Schema, Name                        string
	Type, Start, Increment, Min, Max, Cache string
	Cycle                                   bool
}

func (c *Catalog) readTypesAndSequences(q func(string, func(*sql.Rows) error) error) error {
	err := q(`SELECT t.oid::bigint, n.nspname, t.typname,
		coalesce((SELECT json_agg(e.enumlabel ORDER BY e.enumsortorder) FROM pg_enum e WHERE e.enumtypid = t.oid)::text, '[]')
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
		WHERE t.typtype = 'e' AND `+userSchemas+` AND `+notExtMember("pg_type", "t.oid")+` ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid int64
		var labels string
		e := &Enum{}
		if err := r.Scan(&oid, &e.Schema, &e.Name, &labels); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(labels), &e.Labels); err != nil {
			return err
		}
		e.ID = model.ID(model.KindEnum, e.Schema, e.Name, "")
		c.Enums[e.ID] = e
		c.oids[objKey{"pg_type", oid, 0}] = e.ID
		return nil
	})
	if err != nil {
		return err
	}
	err = q(`SELECT t.oid::bigint, n.nspname, t.typname, format_type(t.typbasetype, t.typtypmod),
		CASE WHEN t.typcollation <> b.typcollation THEN coalesce(co.collname, '') ELSE '' END,
		coalesce(pg_get_expr(t.typdefaultbin, 0), t.typdefault, ''), t.typnotnull
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace JOIN pg_type b ON b.oid = t.typbasetype
		LEFT JOIN pg_collation co ON co.oid = t.typcollation
		WHERE t.typtype = 'd' AND `+userSchemas+` AND `+notExtMember("pg_type", "t.oid")+` ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid int64
		d := &Domain{Constraints: [][2]string{}}
		if err := r.Scan(&oid, &d.Schema, &d.Name, &d.Type, &d.Collation, &d.Default, &d.NotNull); err != nil {
			return err
		}
		d.ID = model.ID(model.KindDomain, d.Schema, d.Name, "")
		c.Domains[d.ID] = d
		c.oids[objKey{"pg_type", oid, 0}] = d.ID
		return nil
	})
	if err != nil {
		return err
	}
	err = q(`SELECT co.oid::bigint, co.contypid::bigint, co.conname, pg_get_constraintdef(co.oid, true)
		FROM pg_constraint co WHERE co.contype = 'c' AND co.contypid <> 0 ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid, typ int64
		var name, def string
		if err := r.Scan(&oid, &typ, &name, &def); err != nil {
			return err
		}
		if d := c.Domains[c.oids[objKey{"pg_type", typ, 0}]]; d != nil {
			d.Constraints = append(d.Constraints, [2]string{name, def})
			slices.SortFunc(d.Constraints, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
			c.oids[objKey{"pg_constraint", oid, 0}] = d.ID
		}
		return nil
	})
	if err != nil {
		return err
	}
	return q(`SELECT c.oid::bigint, n.nspname, c.relname, format_type(s.seqtypid, NULL), s.seqstart::text,
		s.seqincrement::text, s.seqmin::text, s.seqmax::text, s.seqcache::text, s.seqcycle
		FROM pg_sequence s JOIN pg_class c ON c.oid = s.seqrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userSchemas+` AND `+notExtMember("pg_class", "c.oid")+`
		  AND NOT EXISTS (SELECT 1 FROM pg_depend o WHERE o.classid = 'pg_class'::regclass AND o.objid = c.oid
		    AND o.refclassid = 'pg_class'::regclass AND o.refobjsubid > 0 AND o.deptype IN ('a', 'i'))
		ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid int64
		s := &Sequence{}
		if err := r.Scan(&oid, &s.Schema, &s.Name, &s.Type, &s.Start, &s.Increment, &s.Min, &s.Max, &s.Cache, &s.Cycle); err != nil {
			return err
		}
		s.ID = model.ID(model.KindSequence, s.Schema, s.Name, "")
		c.Seqs[s.ID] = s
		c.oids[objKey{"pg_class", oid, 0}] = s.ID
		return nil
	})
}

func (f *Function) keyword() string {
	if strings.HasPrefix(f.ID, "procedure:") {
		return "PROCEDURE"
	}
	return "FUNCTION"
}

func (f *Function) signature() string {
	_, sig, _ := strings.Cut(f.ID, ":")
	return sig
}

func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (e *Enum) createSQL() string {
	labels := make([]string, len(e.Labels))
	for i, l := range e.Labels {
		labels[i] = literal(l)
	}
	return "CREATE TYPE " + qname(e.Schema, e.Name) + " AS ENUM (" + strings.Join(labels, ", ") + ")"
}

func (d *Domain) createSQL() string {
	s := "CREATE DOMAIN " + qname(d.Schema, d.Name) + " AS " + d.Type
	if d.Collation != "" {
		s += " COLLATE " + QuoteIdent(d.Collation)
	}
	if d.Default != "" {
		s += " DEFAULT " + d.Default
	}
	if d.NotNull {
		s += " NOT NULL"
	}
	for _, k := range d.Constraints {
		s += " CONSTRAINT " + QuoteIdent(k[0]) + " " + k[1]
	}
	return s
}

func (s *Sequence) optionsSQL() string {
	cycle := " NO CYCLE"
	if s.Cycle {
		cycle = " CYCLE"
	}
	return " AS " + s.Type + " START WITH " + s.Start + " INCREMENT BY " + s.Increment +
		" MINVALUE " + s.Min + " MAXVALUE " + s.Max + " CACHE " + s.Cache + cycle
}
