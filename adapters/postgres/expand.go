package postgres

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
	"github.com/jackc/pgx/v5"
)

const (
	CodeExpandSuggested    = "EXPAND_SUGGESTED"
	CodeExpandRefused      = "EXPAND_REFUSED"
	CodeExpandNoKey        = "EXPAND_NO_KEY"
	CodeExpandConversion   = "EXPAND_CONVERSION"
	CodeExpandInProgress   = "EXPAND_IN_PROGRESS"
	CodeExpandSpecChanged  = "EXPAND_SPEC_CHANGED"
	CodeExpandStateChanged = "EXPAND_STATE_CHANGED"
	CodeExpandLockTimeout  = "EXPAND_LOCK_TIMEOUT"
	CodeExpandVerify       = "EXPAND_VERIFY_FAILED"
	CodeExpandUnfilled     = "EXPAND_UNFILLED"
)

const (
	HazardExpandTriggers = "EXPAND_FIRES_TRIGGERS"
	HazardExpandSpace    = "EXPAND_SPACE"
	HazardExpandHidden   = "EXPAND_DATA_HIDDEN"
	HazardExpandCompat   = "EXPAND_APP_COMPAT"
)

const (
	PhaseNone       = "none"
	PhaseExpanded   = "expanded"
	PhaseBackfilled = "backfilled"
	PhaseReady      = "ready"
	PhaseSwapped    = "swapped"
	PhaseAborting   = "aborting"
)

const (
	syncTrigger   = "~rizome_sync"
	retireTrigger = "~rizome_retire"
)

var outputSettings = []string{"extra_float_digits = 1", "IntervalStyle = 'postgres'", "bytea_output = 'hex'"}

type ExpandColumn struct {
	Node, TableNode     string
	Schema, Table, Name string
	From, To, Using     string
	Collation           string
	Default             string
	NotNull             bool
	Hash                string
}

type KeyColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type Twin struct {
	Name string `json:"name"`
	Was  string `json:"was"`
	Def  string `json:"def"`
}

type ExpandStatements struct {
	Prepare  []string `json:"prepare"`
	Indexes  []string `json:"indexes"`
	Validate []string `json:"validate"`
	Swap     []string `json:"swap"`
	Contract []string `json:"contract"`
}

type ExpandSpec struct {
	Table        string            `json:"table"`
	Column       string            `json:"column"`
	Schema       string            `json:"schema"`
	Relation     string            `json:"relation"`
	Name         string            `json:"name"`
	From         string            `json:"from"`
	To           string            `json:"to"`
	Using        string            `json:"using"`
	Collation    string            `json:"collation,omitempty"`
	ID           string            `json:"id"`
	Key          []KeyColumn       `json:"key"`
	Twins        []Twin            `json:"twin_indexes"`
	Constraints  []Twin            `json:"twin_constraints"`
	NotNull      bool              `json:"not_null"`
	SkipBackfill bool              `json:"skip_backfill"`
	Statements   ExpandStatements  `json:"statements"`
	Hidden       []string          `json:"hidden"`
	Expect       map[string]string `json:"expect"`
	Watch        string            `json:"watch"`
	Xmin         string            `json:"xmin"`
	Triggers     []string          `json:"fires_triggers,omitempty"`
	Rows         int64             `json:"rows_estimate"`
}

type columnGrant struct {
	Priv, Who string
	Option    bool
}

type indexFact struct {
	Name, Unique, Constraint, Type, AM, Comment, ConComment, Def string
	Clustered                                                    bool
}

type constraintFact struct {
	Name, Type, Comment, Def string
}

type sequenceFact struct {
	Name    string
	Default bool
}

type dependentFact struct {
	Class string
	OID   int64
	ID    string
	Def   string
	Keep  []string
}

type ColumnFacts struct {
	rel, num    int64
	Type        string
	NotNull     bool
	Default     string
	Comment     string
	Settings    []string
	Grants      []columnGrant
	Indexes     []indexFact
	Constraints []constraintFact
	Sequences   []sequenceFact
	Dependents  []dependentFact
	NotNullName string
	key         []KeyColumn
	triggers    []string
	rows        int64
	refusals    []string
}

func (f *ColumnFacts) refuse(format string, args ...any) {
	f.refusals = append(f.refusals, fmt.Sprintf(format, args...))
}

func (f *ColumnFacts) watch() string {
	b, _ := json.Marshal(f)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func each(ctx context.Context, q queryer, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read catalog: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func lit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func inspectColumn(ctx context.Context, q queryer, c ExpandColumn) (*ColumnFacts, error) {
	f := &ColumnFacts{}
	var kind, typ, gen, ident, storage, typStorage, compression string
	var inherits, owns, filtered bool
	var maxNum, stats int
	var options string
	err := q.QueryRowContext(ctx, `SELECT c.oid::bigint, a.attnum, c.relkind::text, c.relispartition OR EXISTS (
			SELECT 1 FROM pg_inherits i WHERE i.inhrelid = c.oid OR i.inhparent = c.oid),
		pg_has_role(c.relowner, 'USAGE'), row_security_active(c.oid),
		(SELECT max(attnum) FROM pg_attribute m WHERE m.attrelid = c.oid),
		format_type(a.atttypid, a.atttypmod), a.attnotnull, coalesce(pg_get_expr(d.adbin, d.adrelid), ''),
		a.attgenerated::text, a.attidentity::text, coalesce(col_description(c.oid, a.attnum), ''),
		coalesce(a.attstattarget, -1), coalesce(array_to_string(a.attoptions, ', '), ''),
		a.attstorage::text, t.typstorage::text, coalesce(to_jsonb(a) ->> 'attcompression', ''), greatest(c.reltuples, 0)::bigint
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = $3 AND NOT a.attisdropped
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE n.nspname = $1 AND c.relname = $2`, c.Schema, c.Table, c.Name).Scan(&f.rel, &f.num, &kind, &inherits, &owns, &filtered, &maxNum,
		&typ, &f.NotNull, &f.Default, &gen, &ident, &f.Comment, &stats, &options, &storage, &typStorage, &compression, &f.rows)
	if err != nil {
		return nil, fmt.Errorf("read column %s: %w", c.Node, err)
	}
	f.Type = typ
	switch {
	case kind != "r" || inherits:
		f.refuse("%s is partitioned, a partition or part of an inheritance tree", c.TableNode)
	case !owns:
		f.refuse("the apply role does not own %s", c.TableNode)
	case filtered:
		f.refuse("row level security would filter rows of %s for the apply role", c.TableNode)
	}
	if gen != "" {
		f.refuse("the column is generated")
	}
	if ident != "" {
		f.refuse("the column is an identity column")
	}
	if maxNum >= 1600 {
		f.refuse("%s has used all 1600 column numbers", c.TableNode)
	}
	if stats >= 0 {
		f.Settings = append(f.Settings, "SET STATISTICS "+strconv.Itoa(stats))
	}
	if options != "" {
		f.Settings = append(f.Settings, "SET ("+options+")")
	}
	if storage != typStorage {
		f.Settings = append(f.Settings, "SET STORAGE "+map[string]string{"p": "PLAIN", "e": "EXTERNAL", "x": "EXTENDED", "m": "MAIN"}[storage])
	}
	if compression != "" {
		f.Settings = append(f.Settings, "SET COMPRESSION "+map[string]string{"p": "pglz", "l": "lz4"}[compression])
	}
	rel, num := []any{f.rel}, []any{f.rel, f.num}

	err = each(ctx, q, `SELECT x.privilege_type, CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(x.grantee)) END, x.is_grantable
		FROM pg_attribute a, aclexplode(a.attacl) x WHERE a.attrelid = $1 AND a.attnum = $2 ORDER BY 2, 1`, num, func(r *sql.Rows) error {
		var g columnGrant
		err := r.Scan(&g.Priv, &g.Who, &g.Option)
		f.Grants = append(f.Grants, g)
		return err
	})
	if err != nil {
		return nil, err
	}

	uses := `(EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = i.indexrelid
			AND d.refclassid = 'pg_class'::regclass AND d.refobjid = $1 AND d.refobjsubid = $2)
		OR $2::int2 = ANY (i.indkey::int2[]) OR $2::int2 = ANY (co.conkey)
		OR EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_constraint'::regclass AND d.objid = co.oid
			AND d.refclassid = 'pg_class'::regclass AND d.refobjid = $1 AND d.refobjsubid = $2))`
	err = each(ctx, q, `SELECT ic.relname, CASE WHEN i.indisunique THEN 'u' ELSE '' END, coalesce(co.conname, ''), coalesce(co.contype::text, ''),
			am.amname, coalesce(obj_description(ic.oid, 'pg_class'), ''), coalesce(obj_description(co.oid, 'pg_constraint'), ''),
			i.indisclustered, i.indisvalid AND i.indisready, i.indisreplident, ic.reltablespace <> 0, coalesce(co.condeferrable, false),
			EXISTS (SELECT 1 FROM pg_attribute x WHERE x.attrelid = i.indexrelid AND coalesce(x.attstattarget, -1) >= 0),
			pg_get_indexdef(i.indexrelid)
		FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_am am ON am.oid = ic.relam
		LEFT JOIN pg_constraint co ON co.conindid = i.indexrelid AND co.conrelid = i.indrelid AND co.contype IN ('p', 'u', 'x')
		WHERE i.indrelid = $1 AND `+uses+` ORDER BY ic.relname COLLATE "C"`, num, func(r *sql.Rows) error {
		var x indexFact
		var valid, replident, space, deferrable, statistics bool
		if err := r.Scan(&x.Name, &x.Unique, &x.Constraint, &x.Type, &x.AM, &x.Comment, &x.ConComment, &x.Clustered,
			&valid, &replident, &space, &deferrable, &statistics, &x.Def); err != nil {
			return err
		}
		switch {
		case x.Type == "x":
			f.refuse("exclusion constraint %s cannot be built concurrently", x.Constraint)
		case !slices.Contains([]string{"btree", "hash", "gin", "gist", "brin"}, x.AM):
			f.refuse("index %s uses %s, which is not supported", x.Name, x.AM)
		case !valid:
			f.refuse("index %s is invalid", x.Name)
		case replident:
			f.refuse("index %s is the replica identity", x.Name)
		case space:
			f.refuse("index %s is in a tablespace of its own", x.Name)
		case deferrable:
			f.refuse("constraint %s is deferrable", x.Constraint)
		case statistics:
			f.refuse("index %s has its own statistics target", x.Name)
		}
		f.Indexes = append(f.Indexes, x)
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = each(ctx, q, `SELECT co.conname, co.contype::text, co.confupdtype::text, co.confdeltype::text,
			coalesce(obj_description(co.oid, 'pg_constraint'), ''), pg_get_constraintdef(co.oid)
		FROM pg_constraint co WHERE co.conrelid = $1 AND co.contype IN ('c', 'f') AND ($2::int2 = ANY (co.conkey) OR EXISTS (
			SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_constraint'::regclass AND d.objid = co.oid
			AND d.refclassid = 'pg_class'::regclass AND d.refobjid = $1 AND d.refobjsubid = $2))
		ORDER BY co.conname COLLATE "C"`, num, func(r *sql.Rows) error {
		var k constraintFact
		var upd, del string
		if err := r.Scan(&k.Name, &k.Type, &upd, &del, &k.Comment, &k.Def); err != nil {
			return err
		}
		if k.Type == "f" && (!slices.Contains([]string{"a", "r"}, upd) || !slices.Contains([]string{"a", "r", "c"}, del)) {
			f.refuse("foreign key %s changes rows ON UPDATE or ON DELETE", k.Name)
		}
		f.Constraints = append(f.Constraints, k)
		return nil
	})
	if err != nil {
		return nil, err
	}

	refusing := []struct{ query, format string }{
		{`SELECT co.conname || ' on ' || co.conrelid::regclass::text FROM pg_constraint co
			WHERE co.contype = 'f' AND co.confrelid = $1 AND $2::int2 = ANY (co.confkey)`, "foreign key %s references the column"},
		{`SELECT p.pubname FROM pg_publication_tables p JOIN pg_class c ON c.relname = p.tablename
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = p.schemaname WHERE c.oid = $1 AND $2::int > 0`,
			"the table is in publication %s"},
		{`SELECT rulename::text FROM pg_rewrite WHERE ev_class = $1 AND $2::int > 0`, "the table has rule %s"},
		{`SELECT tgname::text FROM pg_trigger WHERE tgrelid = $1 AND $2::int > 0 AND NOT tgisinternal AND tgtype & 3 = 3 AND tgtype & 20 <> 0
			AND tgname::text COLLATE "C" > '` + syncTrigger + `' AND tgname <> '` + retireTrigger + `'`,
			"BEFORE trigger %s runs after " + syncTrigger},
	}
	for _, r := range refusing {
		err = each(ctx, q, r.query, num, func(rows *sql.Rows) error {
			var s string
			err := rows.Scan(&s)
			f.refuse(r.format, s)
			return err
		})
		if err != nil {
			return nil, err
		}
	}

	err = each(ctx, q, `SELECT tgname::text FROM pg_trigger WHERE tgrelid = $1 AND NOT tgisinternal AND tgtype & 16 <> 0
		AND tgenabled <> 'D' AND cardinality(tgattr::int2[]) = 0 AND tgname NOT IN ('`+syncTrigger+`', '`+retireTrigger+`')
		ORDER BY 1`, rel, func(r *sql.Rows) error {
		var s string
		err := r.Scan(&s)
		f.triggers = append(f.triggers, s)
		return err
	})
	if err != nil {
		return nil, err
	}

	err = each(ctx, q, `SELECT s.oid::regclass::text, coalesce(pg_get_expr(a.adbin, a.adrelid) =
			'nextval(' || quote_literal(s.oid::regclass::text) || '::regclass)', false)
		FROM pg_depend d JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S'
		LEFT JOIN pg_attrdef a ON a.adrelid = d.refobjid AND a.adnum = d.refobjsubid
		WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = $1 AND d.refobjsubid = $2
			AND d.deptype = 'a' ORDER BY 1`, num, func(r *sql.Rows) error {
		var s sequenceFact
		err := r.Scan(&s.Name, &s.Default)
		f.Sequences = append(f.Sequences, s)
		return err
	})
	if err != nil {
		return nil, err
	}

	if err := each(ctx, q, `SELECT coalesce((SELECT conname FROM pg_constraint WHERE conrelid = $1 AND contype = 'n'
		AND conkey = ARRAY[$2]::int2[]), '')`, num, func(r *sql.Rows) error { return r.Scan(&f.NotNullName) }); err != nil {
		return nil, err
	}

	err = each(ctx, q, `SELECT (SELECT json_agg(json_build_object('name', a.attname, 'type', format_type(a.atttypid, a.atttypmod),
			'ok', a.attnotnull AND i.indcollation[k.o::int - 1] = a.attcollation AND o.opcdefault) ORDER BY k.o)
			FROM unnest(i.indkey::int2[]) WITH ORDINALITY k(n, o)
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.n
			JOIN pg_opclass o ON o.oid = i.indclass[k.o::int - 1]
			WHERE k.o <= i.indnkeyatts)::text
		FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = $1 AND i.indisunique AND i.indisvalid AND i.indisready AND i.indimmediate AND i.indpred IS NULL
			AND i.indexprs IS NULL AND left(ic.relname, 5) <> '__rz_'
		ORDER BY i.indisprimary DESC, ic.relname COLLATE "C"`, rel, func(r *sql.Rows) error {
		var raw string
		if err := r.Scan(&raw); err != nil || f.key != nil {
			return err
		}
		var cols []struct {
			Name, Type string
			OK         bool
		}
		if err := json.Unmarshal([]byte(raw), &cols); err != nil {
			return err
		}
		var key []KeyColumn
		for _, c := range cols {
			if !c.OK {
				return nil
			}
			key = append(key, KeyColumn{Name: c.Name, Type: c.Type})
		}
		f.key = key
		return nil
	})
	if err != nil {
		return nil, err
	}
	return f, f.dependents(ctx, q)
}

type objRef struct {
	class string
	oid   int64
	sub   int64
}

func (f *ColumnFacts) dependents(ctx context.Context, q queryer) error {
	queue := []objRef{{"pg_class", f.rel, f.num}}
	seen := map[objRef]bool{}
	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]
		type row struct {
			class, what, deptype, relkind, rule string
			oid, on, reltype                    int64
			internal                            bool
		}
		var found []row
		query := `SELECT d.classid::regclass::text, d.objid::bigint, d.deptype::text, pg_describe_object(d.classid, d.objid, d.objsubid),
				coalesce(c.relkind::text, rc.relkind::text, ''), coalesce(r.rulename::text, ''),
				coalesce(r.ev_class, co.conrelid, a.adrelid, 0)::bigint, coalesce(tg.tgisinternal, false), coalesce(rc.reltype, 0)::bigint
			FROM pg_depend d
			LEFT JOIN pg_class c ON d.classid = 'pg_class'::regclass AND c.oid = d.objid
			LEFT JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
			LEFT JOIN pg_class rc ON rc.oid = r.ev_class
			LEFT JOIN pg_constraint co ON d.classid = 'pg_constraint'::regclass AND co.oid = d.objid
			LEFT JOIN pg_attrdef a ON d.classid = 'pg_attrdef'::regclass AND a.oid = d.objid
			LEFT JOIN pg_trigger tg ON d.classid = 'pg_trigger'::regclass AND tg.oid = d.objid
			WHERE d.refclassid = $1::text::regclass AND d.refobjid = $2 AND ($3 = 0 OR d.refobjsubid = $3)
			ORDER BY 1, 2`
		err := each(ctx, q, query, []any{ref.class, ref.oid, ref.sub}, func(r *sql.Rows) error {
			var x row
			err := r.Scan(&x.class, &x.oid, &x.deptype, &x.what, &x.relkind, &x.rule, &x.on, &x.internal, &x.reltype)
			found = append(found, x)
			return err
		})
		if err != nil {
			return err
		}
		for _, x := range found {
			key := objRef{x.class, x.oid, 0}
			if seen[key] {
				continue
			}
			keep := func(next ...objRef) {
				seen[key] = true
				f.Dependents = append(f.Dependents, dependentFact{Class: x.class, OID: x.oid})
				queue = append(queue, next...)
			}
			switch x.class {
			case "pg_attrdef":
				if x.on != f.rel || ref.sub == 0 || !f.ownDefault(ctx, q, x.oid) {
					f.refuse("%s depends on the column", x.what)
				}
			case "pg_class":
				if x.relkind != "i" && x.relkind != "S" {
					f.refuse("%s depends on the column", x.what)
				}
			case "pg_constraint":
				if x.on != f.rel {
					f.refuse("%s depends on the column", x.what)
				}
			case "pg_rewrite":
				switch {
				case x.on == ref.oid && ref.class == "pg_class" && ref.sub == 0:
				case x.relkind == "v" && x.rule == "_RETURN":
					seen[key] = true
					view := objRef{"pg_class", x.on, 0}
					if !seen[view] {
						seen[view] = true
						f.Dependents = append(f.Dependents, dependentFact{Class: "pg_class", OID: x.on})
						queue = append(queue, view, objRef{"pg_type", x.reltype, 0})
					}
				default:
					f.refuse("%s depends on the column (materialized views and rules are not rebuilt)", x.what)
				}
			case "pg_proc":
				keep(objRef{"pg_proc", x.oid, 0})
			case "pg_trigger":
				if !x.internal {
					keep()
				}
			case "pg_policy":
				keep()
			case "pg_type":
				if x.deptype != "i" {
					f.refuse("%s depends on the column", x.what)
				}
			default:
				f.refuse("%s depends on the column", x.what)
			}
		}
	}
	slices.SortFunc(f.Dependents, func(a, b dependentFact) int {
		return cmp.Or(strings.Compare(a.Class, b.Class), cmp.Compare(a.OID, b.OID))
	})
	return nil
}

func (f *ColumnFacts) ownDefault(ctx context.Context, q queryer, oid int64) bool {
	var own bool
	_ = q.QueryRowContext(ctx, `SELECT adnum = $2 FROM pg_attrdef WHERE oid = $1`, oid, f.num).Scan(&own)
	return own
}

func (f *ColumnFacts) restore(ctx context.Context, q queryer, cat *Catalog) error {
	for i := range f.Dependents {
		d := &f.Dependents[i]
		d.ID = cat.resolve(objKey{d.Class, d.OID, 0})
		if d.ID == "" || cat.Graph.Nodes[d.ID] == nil {
			f.refuse("an object rizome does not manage depends on the column (%s %d)", d.Class, d.OID)
			continue
		}
		d.Def = string(cat.Graph.Nodes[d.ID].Def)
		var owner bool
		var query string
		switch {
		case cat.Views[d.ID] != nil:
			v := cat.Views[d.ID]
			name := qname(v.Schema, v.Name)
			query = `WITH v AS (SELECT c.oid, c.relowner, c.relacl FROM pg_class c WHERE c.oid = $1),
				grants AS (
					SELECT 1 AS o, format('REVOKE ALL ON %s FROM %s', ` + lit(name) + `, x.who) AS q FROM v,
						(SELECT 'PUBLIC' AS who UNION SELECT quote_ident(pg_get_userbyid(relowner)) FROM v) x WHERE v.relacl IS NOT NULL
					UNION ALL
					SELECT 2, format('GRANT %s ON %s TO %s%s', x.privilege_type, ` + lit(name) + `,
						CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(x.grantee)) END,
						CASE WHEN x.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END) FROM v, aclexplode(v.relacl) x
					UNION ALL
					SELECT 3, format('GRANT %s (%I) ON %s TO %s%s', x.privilege_type, a.attname, ` + lit(name) + `,
						CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(x.grantee)) END,
						CASE WHEN x.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END)
						FROM v JOIN pg_attribute a ON a.attrelid = v.oid, aclexplode(a.attacl) x
					UNION ALL
					SELECT 4, format('COMMENT ON VIEW %s IS %L', ` + lit(name) + `, obj_description(v.oid, 'pg_class')) FROM v
						WHERE obj_description(v.oid, 'pg_class') IS NOT NULL
					UNION ALL
					SELECT 5, format('COMMENT ON COLUMN %s.%I IS %L', ` + lit(name) + `, a.attname, col_description(v.oid, a.attnum))
						FROM v JOIN pg_attribute a ON a.attrelid = v.oid WHERE col_description(v.oid, a.attnum) IS NOT NULL)
				SELECT q FROM grants ORDER BY o, q`
			if err := q.QueryRowContext(ctx, `SELECT pg_get_userbyid(relowner) = current_user FROM pg_class WHERE oid = $1`, d.OID).Scan(&owner); err != nil {
				return err
			}
		case cat.Functions[d.ID] != nil:
			fn := cat.Functions[d.ID]
			name := fn.keyword() + " " + fn.signature()
			query = `WITH p AS (SELECT oid, proowner, proacl FROM pg_proc WHERE oid = $1),
				grants AS (
					SELECT 1 AS o, format('REVOKE ALL ON %s FROM %s', ` + lit(name) + `, x.who) AS q FROM p,
						(SELECT 'PUBLIC' AS who UNION SELECT quote_ident(pg_get_userbyid(proowner)) FROM p) x WHERE p.proacl IS NOT NULL
					UNION ALL
					SELECT 2, format('GRANT %s ON %s TO %s%s', x.privilege_type, ` + lit(name) + `,
						CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(x.grantee)) END,
						CASE WHEN x.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END) FROM p, aclexplode(p.proacl) x
					UNION ALL
					SELECT 3, format('COMMENT ON %s IS %L', ` + lit(name) + `, obj_description(p.oid, 'pg_proc')) FROM p
						WHERE obj_description(p.oid, 'pg_proc') IS NOT NULL)
				SELECT q FROM grants ORDER BY o, q`
			if err := q.QueryRowContext(ctx, `SELECT pg_get_userbyid(proowner) = current_user FROM pg_proc WHERE oid = $1`, d.OID).Scan(&owner); err != nil {
				return err
			}
		case cat.Triggers[d.ID] != nil:
			tg := cat.Triggers[d.ID]
			t := cat.Tables[tg.Table]
			on := qname(t.Schema, t.Name)
			name := QuoteIdent(d.ID[strings.LastIndex(d.ID, ".")+1:])
			owner = true
			query = `SELECT format('ALTER TABLE %s %s TRIGGER %s', ` + lit(on) + `,
					CASE tgenabled WHEN 'D' THEN 'DISABLE' WHEN 'R' THEN 'ENABLE REPLICA' ELSE 'ENABLE ALWAYS' END, ` + lit(name) + `)
					FROM pg_trigger WHERE oid = $1 AND tgenabled <> 'O'
				UNION ALL SELECT format('COMMENT ON TRIGGER %s ON %s IS %L', ` + lit(name) + `, ` + lit(on) + `, obj_description(oid, 'pg_trigger'))
					FROM pg_trigger WHERE oid = $1 AND obj_description(oid, 'pg_trigger') IS NOT NULL`
		case cat.Policies[d.ID] != nil:
			owner = true
			query = `SELECT format('COMMENT ON POLICY %I ON %s IS %L', polname, polrelid::regclass::text, obj_description(oid, 'pg_policy'))
				FROM pg_policy WHERE oid = $1 AND obj_description(oid, 'pg_policy') IS NOT NULL`
		default:
			f.refuse("%s depends on the column and cannot be rebuilt", d.ID)
			continue
		}
		if !owner {
			f.refuse("%s depends on the column and the apply role does not own it", d.ID)
		}
		d.Keep = nil
		if err := each(ctx, q, query, []any{d.OID}, func(r *sql.Rows) error {
			var s string
			err := r.Scan(&s)
			d.Keep = append(d.Keep, s)
			return err
		}); err != nil {
			return err
		}
	}
	slices.SortFunc(f.Dependents, func(a, b dependentFact) int { return strings.Compare(a.ID, b.ID) })
	for i := range f.Dependents {
		f.Dependents[i].OID = 0
	}
	return nil
}

func (f *ColumnFacts) kept() string {
	var b strings.Builder
	for _, d := range f.Dependents {
		b.WriteString(d.ID + "\n" + strings.Join(d.Keep, "\n") + "\n")
	}
	return b.String()
}

func InspectColumn(ctx context.Context, db *sql.DB, cat *Catalog, c ExpandColumn) (*ColumnFacts, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "SET search_path = public"); err != nil {
		return nil, err
	}
	f, err := inspectColumn(ctx, conn, c)
	if err != nil {
		return nil, err
	}
	return f, f.restore(ctx, conn, cat)
}

func enclosed(text string) bool {
	toks, lexErr := lex(text)
	if lexErr != nil || strings.Contains(text, "\r") {
		return false
	}
	depth, code := 0, false
	for _, t := range toks {
		code = code || t.kind != tComment
		if t.kind != tPunct {
			continue
		}
		switch t.val {
		case "(":
			depth++
		case ")":
			depth--
		case ";":
			return false
		}
		if depth < 0 {
			return false
		}
	}
	return code && depth == 0
}

func CanonicalType(ctx context.Context, db *sql.DB, typ string) (string, error) {
	if !enclosed(typ) {
		return "", errors.New("the type is not valid")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path = public"); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE rz_type (v "+typ+"\n)", pgx.QueryExecModeExec); err != nil {
		return "", err
	}
	var out string
	err = tx.QueryRowContext(ctx, `SELECT format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 'pg_temp.rz_type'::regclass AND attnum = 1`).Scan(&out)
	return out, err
}

func Conversion(ctx context.Context, db *sql.DB, c ExpandColumn) (string, error) {
	if c.Using != "" && !enclosed(c.Using) {
		return "", errors.New("the expression is not valid")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path = public"); err != nil {
		return "", err
	}
	name := QuoteIdent(c.Name)
	var domain bool
	err = tx.QueryRowContext(ctx, `WITH RECURSIVE d AS (
			SELECT t.oid, t.typbasetype, t.typtype, t.typnotnull, t.typdefault FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
			WHERE a.attrelid = to_regclass($1) AND a.attname = $2
			UNION ALL SELECT t.oid, t.typbasetype, t.typtype, t.typnotnull, t.typdefault FROM d JOIN pg_type t ON t.oid = d.typbasetype)
		SELECT coalesce(bool_or(typtype = 'd' AND (typnotnull OR typdefault IS NOT NULL
			OR EXISTS (SELECT 1 FROM pg_constraint co WHERE co.contypid = d.oid))), false) FROM d`, qname(c.Schema, c.Table), c.Name).Scan(&domain)
	if err != nil {
		return "", err
	}
	if domain {
		return "", fmt.Errorf("%s is a domain with constraints or a default", c.To)
	}
	using := c.Using
	if using == "" {
		using = name
	}
	q := "CREATE TEMP TABLE rz_using (" + name + " " + c.From + ", rz_value " + c.To + " GENERATED ALWAYS AS (\n" + using + "\n) STORED)"
	if _, err := tx.ExecContext(ctx, q, pgx.QueryExecModeExec); err != nil {
		return "", err
	}
	var expr string
	var implicit bool
	err = tx.QueryRowContext(ctx, `WITH RECURSIVE base(side, oid) AS (
			SELECT attnum, atttypid FROM pg_attribute WHERE attrelid = 'pg_temp.rz_using'::regclass AND attnum IN (1, 2)
			UNION ALL SELECT b.side, t.typbasetype FROM base b JOIN pg_type t ON t.oid = b.oid WHERE t.typtype = 'd'),
		plain AS (SELECT side, b.oid FROM base b JOIN pg_type t ON t.oid = b.oid WHERE t.typtype <> 'd')
		SELECT (SELECT pg_get_expr(adbin, adrelid) FROM pg_attrdef WHERE adrelid = 'pg_temp.rz_using'::regclass),
			o.oid = n.oid OR EXISTS (SELECT 1 FROM pg_cast WHERE castsource = o.oid AND casttarget = n.oid AND castcontext IN ('i', 'a'))
		FROM plain o, plain n WHERE o.side = 1 AND n.side = 2`).Scan(&expr, &implicit)
	if err != nil {
		return "", err
	}
	if c.Using == "" && !implicit {
		return "", fmt.Errorf("there is no assignment cast from %s to %s: write @rizome:expand from %s using <expression>", c.From, c.To, c.From)
	}
	if strings.Contains(expr, "$rz$") || strings.Contains(expr, "tableoid") {
		return "", fmt.Errorf("the expression %s cannot be used", expr)
	}
	return expr, nil
}

func expandID(node, hash string) string {
	h := sha256.Sum256([]byte(node + " " + hash))
	return hex.EncodeToString(h[:4])
}

func (s *ExpandSpec) table() string    { return qname(s.Schema, s.Relation) }
func (s *ExpandSpec) newName() string  { return "__rz_new_" + s.ID }
func (s *ExpandSpec) oldName() string  { return "__rz_old_" + s.ID }
func (s *ExpandSpec) nnName() string   { return "__rz_nn_" + s.ID }
func (s *ExpandSpec) syncFn() string   { return StateSchema + ".sync_" + s.ID }
func (s *ExpandSpec) retireFn() string { return StateSchema + ".retire_" + s.ID }

func (s *ExpandSpec) inSchema(name string) string {
	return qname(s.Schema, name)
}

func TwinDefs(ctx context.Context, db *sql.DB, spec *ExpandSpec, f *ColumnFacts) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	run := func(q string) error {
		_, err := conn.ExecContext(ctx, q)
		return err
	}
	if err := run("SET search_path = public"); err != nil {
		return err
	}
	if err := run("ALTER TABLE " + spec.table() + " RENAME COLUMN " + QuoteIdent(spec.Name) + " TO " + QuoteIdent(spec.newName())); err != nil {
		return err
	}
	for i, x := range f.Indexes {
		twin := Twin{Name: fmt.Sprintf("__rz_ix%d_%s", i+1, spec.ID), Was: x.Name}
		if err := run("ALTER INDEX " + spec.inSchema(x.Name) + " RENAME TO " + QuoteIdent(twin.Name)); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, `SELECT pg_get_indexdef(to_regclass($1))`, spec.inSchema(twin.Name)).Scan(&twin.Def); err != nil {
			return err
		}
		spec.Twins = append(spec.Twins, twin)
	}
	for i, k := range f.Constraints {
		twin := Twin{Name: fmt.Sprintf("__rz_con%d_%s", i+1, spec.ID), Was: k.Name}
		if err := run("ALTER TABLE " + spec.table() + " RENAME CONSTRAINT " + QuoteIdent(k.Name) + " TO " + QuoteIdent(twin.Name)); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = to_regclass($1) AND conname = $2`,
			spec.table(), twin.Name).Scan(&twin.Def); err != nil {
			return err
		}
		spec.Constraints = append(spec.Constraints, twin)
	}
	return nil
}

func NewExpandSpec(c ExpandColumn, skipBackfill bool) *ExpandSpec {
	return &ExpandSpec{Table: c.TableNode, Column: c.Node, Schema: c.Schema, Relation: c.Table, Name: c.Name,
		From: c.From, To: c.To, Using: c.Using, Collation: c.Collation, ID: expandID(c.Node, c.Hash),
		NotNull: c.NotNull, SkipBackfill: skipBackfill, Twins: []Twin{}, Constraints: []Twin{}}
}

func (s *ExpandSpec) Build(c ExpandColumn, f *ColumnFacts, want *Catalog, major int) []string {
	t, col, fresh, old := s.table(), QuoteIdent(s.Name), QuoteIdent(s.newName()), QuoteIdent(s.oldName())
	alter := "ALTER TABLE " + t + " "
	s.Key, s.Triggers, s.Rows = f.key, f.triggers, f.rows

	add := alter + "ADD COLUMN " + fresh + " " + s.To
	if s.Collation != "" {
		add += " COLLATE " + QuoteIdent(s.Collation)
	}
	prepare := []string{add}
	varlena := s.To == "text" || s.To == "jsonb" || s.To == "bytea" || strings.HasPrefix(s.To, "character") || strings.HasPrefix(s.To, "numeric")
	for _, set := range f.Settings {
		if (strings.HasPrefix(set, "SET STORAGE") || strings.HasPrefix(set, "SET COMPRESSION")) && !varlena {
			continue
		}
		prepare = append(prepare, alter+"ALTER COLUMN "+fresh+" "+set)
	}
	for _, g := range f.Grants {
		q := "GRANT " + g.Priv + " (" + fresh + ") ON " + t + " TO " + g.Who
		if g.Option {
			q += " WITH GRANT OPTION"
		}
		prepare = append(prepare, q)
	}
	prepare = append(prepare,
		"CREATE FUNCTION "+s.syncFn()+"() RETURNS trigger\nLANGUAGE plpgsql SET search_path = public SET "+strings.Join(outputSettings, " SET ")+
			" AS $rz$\n#variable_conflict use_column\nBEGIN\n  NEW."+
			fresh+" := (SELECT "+s.Using+" FROM (SELECT NEW."+col+" AS "+col+") AS v);\n  RETURN NEW;\nEND $rz$",
		"CREATE TRIGGER "+QuoteIdent(syncTrigger)+" BEFORE INSERT OR UPDATE ON "+t+" FOR EACH ROW EXECUTE FUNCTION "+s.syncFn()+"()",
		alter+"ENABLE ALWAYS TRIGGER "+QuoteIdent(syncTrigger))

	indexes := []string{}
	for _, x := range s.Twins {
		indexes = append(indexes, createIndexRe.ReplaceAllStringFunc(x.Def, func(h string) string {
			return strings.Replace(h, "INDEX ", "INDEX CONCURRENTLY ", 1)
		}))
	}
	validate := []string{}
	for _, k := range s.Constraints {
		validate = append(validate, alter+"ADD CONSTRAINT "+QuoteIdent(k.Name)+" "+strings.TrimSuffix(k.Def, " NOT VALID")+" NOT VALID",
			alter+"VALIDATE CONSTRAINT "+QuoteIdent(k.Name))
	}
	if s.NotNull {
		nn := QuoteIdent(s.nnName())
		validate = append(validate, alter+"ADD CONSTRAINT "+nn+" CHECK ("+fresh+" IS NOT NULL) NOT VALID", alter+"VALIDATE CONSTRAINT "+nn,
			alter+"ALTER COLUMN "+fresh+" SET NOT NULL", alter+"DROP CONSTRAINT "+nn)
	}

	swap := []string{}
	ids := map[string]bool{}
	for _, d := range f.Dependents {
		ids[d.ID] = true
	}
	order, _ := want.Graph.Order()
	for i := len(order) - 1; i >= 0; i-- {
		if ids[order[i]] {
			swap = append(swap, want.dropSQL(order[i]))
		}
	}
	swap = append(swap, "DROP TRIGGER "+QuoteIdent(syncTrigger)+" ON "+t, "DROP FUNCTION "+s.syncFn()+"()")
	for _, k := range f.Constraints {
		swap = append(swap, alter+"DROP CONSTRAINT "+QuoteIdent(k.Name))
	}
	for _, x := range f.Indexes {
		if x.Constraint != "" {
			swap = append(swap, alter+"DROP CONSTRAINT "+QuoteIdent(x.Constraint))
		} else {
			swap = append(swap, "DROP INDEX "+s.inSchema(x.Name))
		}
	}
	if f.Default != "" {
		swap = append(swap, alter+"ALTER COLUMN "+col+" DROP DEFAULT")
	}
	if f.NotNull {
		swap = append(swap, alter+"ALTER COLUMN "+col+" DROP NOT NULL")
	}
	swap = append(swap, alter+"RENAME COLUMN "+col+" TO "+old, alter+"RENAME COLUMN "+fresh+" TO "+col)
	def := c.Default
	for _, q := range f.Sequences {
		if q.Default {
			swap = append(swap, "ALTER SEQUENCE "+q.Name+" AS "+s.To)
			def = "nextval(" + lit(q.Name) + "::regclass)"
		}
	}
	if def != "" {
		swap = append(swap, alter+"ALTER COLUMN "+col+" SET DEFAULT "+def)
	}
	for _, q := range f.Sequences {
		swap = append(swap, "ALTER SEQUENCE "+q.Name+" OWNED BY "+t+"."+col)
	}
	comment := func(on, text string) {
		if text != "" {
			swap = append(swap, "COMMENT ON "+on+" IS "+lit(text))
		}
	}
	for i, x := range f.Indexes {
		twin := QuoteIdent(s.Twins[i].Name)
		if x.Constraint == "" {
			swap = append(swap, "ALTER INDEX "+s.inSchema(s.Twins[i].Name)+" RENAME TO "+QuoteIdent(x.Name))
		} else {
			kind := map[string]string{"p": "PRIMARY KEY", "u": "UNIQUE"}[x.Type]
			swap = append(swap, alter+"ADD CONSTRAINT "+QuoteIdent(x.Constraint)+" "+kind+" USING INDEX "+twin)
		}
		comment("INDEX "+s.inSchema(x.Name), x.Comment)
		comment("CONSTRAINT "+QuoteIdent(x.Constraint)+" ON "+t, x.ConComment)
		if x.Clustered {
			swap = append(swap, alter+"CLUSTER ON "+QuoteIdent(x.Name))
		}
	}
	for i, k := range f.Constraints {
		swap = append(swap, alter+"RENAME CONSTRAINT "+QuoteIdent(s.Constraints[i].Name)+" TO "+QuoteIdent(k.Name))
		comment("CONSTRAINT "+QuoteIdent(k.Name)+" ON "+t, k.Comment)
	}
	if major >= 18 && s.NotNull && f.NotNullName != "" {
		swap = append(swap, "DO $rz$ DECLARE c name; BEGIN\n  SELECT conname INTO c FROM pg_catalog.pg_constraint WHERE contype = 'n' AND conrelid = "+
			lit(t)+"::regclass\n    AND conkey = ARRAY[(SELECT attnum FROM pg_catalog.pg_attribute WHERE attrelid = "+lit(t)+"::regclass AND attname = "+
			lit(s.Name)+")];\n  IF c IS NOT NULL AND c <> "+lit(f.NotNullName)+" THEN\n    EXECUTE format('ALTER TABLE %s RENAME CONSTRAINT %I TO %I', "+
			lit(t)+", c, "+lit(f.NotNullName)+");\n  END IF;\nEND $rz$")
	}
	comment("COLUMN "+t+"."+col, f.Comment)
	for _, id := range order {
		if !ids[id] {
			continue
		}
		if st, ok := want.renderNode(id, func(string) bool { return true }, nil); ok {
			swap = append(swap, st.SQL)
		}
	}
	for _, d := range f.Dependents {
		swap = append(swap, d.Keep...)
	}
	positional := "    RAISE EXCEPTION USING MESSAGE = " + lit("rizome: the old value of "+t+"."+col+
		" cannot be written; name the columns in INSERT and COPY until rizome apply --phase contract has run") + ";\n"
	swap = append(swap,
		"CREATE FUNCTION "+s.retireFn()+"() RETURNS trigger\nLANGUAGE plpgsql SET search_path = public AS $rz$\nBEGIN\n"+
			"  IF TG_OP = 'INSERT' THEN\n    IF NEW."+old+"::text IS NOT NULL THEN\n  "+positional+"    END IF;\n    RETURN NEW;\n  END IF;\n"+
			"  IF NEW."+old+"::text IS NOT NULL AND NEW."+old+"::text IS DISTINCT FROM OLD."+old+"::text THEN\n"+positional+"  END IF;\n"+
			"  IF NEW."+col+"::text IS DISTINCT FROM OLD."+col+"::text THEN\n    NEW."+old+" := NULL;\n  END IF;\n  RETURN NEW;\nEND $rz$",
		"CREATE TRIGGER "+QuoteIdent(retireTrigger)+" BEFORE INSERT OR UPDATE ON "+t+" FOR EACH ROW EXECUTE FUNCTION "+s.retireFn()+"()",
		alter+"ENABLE ALWAYS TRIGGER "+QuoteIdent(retireTrigger))

	s.Statements = ExpandStatements{Prepare: prepare, Indexes: indexes, Validate: validate, Swap: swap,
		Contract: []string{"DROP TRIGGER " + QuoteIdent(retireTrigger) + " ON " + t, "DROP FUNCTION " + s.retireFn() + "()",
			alter + "DROP COLUMN " + old}}

	hidden := []string{
		model.ID(model.KindColumn, s.Schema, s.Relation, s.newName()), model.ID(model.KindColumn, s.Schema, s.Relation, s.oldName()),
		model.ID(model.KindTrigger, s.Schema, s.Relation, syncTrigger), model.ID(model.KindTrigger, s.Schema, s.Relation, retireTrigger),
		model.ID(model.KindConstraint, s.Schema, s.Relation, s.nnName()),
	}
	for _, x := range s.Twins {
		hidden = append(hidden, model.ID(model.KindIndex, s.Schema, x.Name, ""))
	}
	for _, k := range s.Constraints {
		hidden = append(hidden, model.ID(model.KindConstraint, s.Schema, s.Relation, k.Name), model.ID(model.KindFK, s.Schema, s.Relation, k.Name))
	}
	s.Hidden = hidden
	return hidden
}

func (s *ExpandSpec) Script() string {
	var b strings.Builder
	phase := func(name string, statements []string) {
		if len(statements) == 0 {
			return
		}
		fmt.Fprintf(&b, "-- expand %s · %s\n", s.Column, name)
		for _, q := range statements {
			b.WriteString(q + ";\n")
		}
	}
	phase("prepare", s.Statements.Prepare)
	if !s.SkipBackfill {
		fmt.Fprintf(&b, "-- expand %s · backfill, in batches\n-- %s;\n", s.Column, s.backfillSQL("<range>"))
	}
	phase("indexes", s.Statements.Indexes)
	phase("validate", s.Statements.Validate)
	phase("swap", s.Statements.Swap)
	phase("contract (rizome apply --phase contract)", s.Statements.Contract)
	return b.String()
}

func (s *ExpandSpec) stale() string {
	return QuoteIdent(s.newName()) + "::text IS DISTINCT FROM (" + s.Using + ")::" + s.To + "::text"
}

func (s *ExpandSpec) backfillSQL(where string) string {
	return "UPDATE " + s.table() + " SET " + QuoteIdent(s.newName()) + " = NULL WHERE " + where + " AND " + s.stale()
}
