package postgres

import (
	"context"
	"database/sql"

	"github.com/eularixs/rizome/internal/core/model"
)

// CodeUnsupportedObject is a database object pull cannot write.
const CodeUnsupportedObject = "UNSUPPORTED_OBJECT"

// Unsupported lists the objects state files cannot hold, one warning each.
func Unsupported(ctx context.Context, db *sql.DB) (model.Errors, error) {
	rows, err := db.QueryContext(ctx, `SELECT what, name FROM (
		SELECT CASE WHEN c.relispartition THEN 'partition' WHEN c.relkind = 'p' THEN 'partitioned table' ELSE 'foreign table' END AS what,
			format('%I.%I', n.nspname, c.relname) AS name
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE (c.relkind IN ('p', 'f') OR (c.relkind = 'r' AND c.relispartition)) AND `+userSchemas+` AND `+notExtMember("pg_class", "c.oid")+`
		UNION ALL
		SELECT CASE t.typtype WHEN 'c' THEN 'composite type' WHEN 'r' THEN 'range type' ELSE 'base type' END, format('%I.%I', n.nspname, t.typname)
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace LEFT JOIN pg_class c ON c.oid = t.typrelid
		WHERE (t.typtype = 'r' OR (t.typtype = 'c' AND c.relkind = 'c') OR (t.typtype = 'b' AND t.typcategory <> 'A'))
			AND `+userSchemas+` AND `+notExtMember("pg_type", "t.oid")+`
		UNION ALL
		SELECT 'policy', format('%I on %I.%I', p.polname, n.nspname, c.relname)
		FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userSchemas+`
		UNION ALL
		SELECT 'publication', format('%I', pubname) FROM pg_publication
		UNION ALL
		SELECT 'rule', format('%I on %I.%I', r.rulename, n.nspname, c.relname)
		FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE r.rulename <> '_RETURN' AND `+userSchemas+` AND `+notExtMember("pg_class", "c.oid")+`
		UNION ALL
		SELECT 'event trigger', format('%I', evtname) FROM pg_event_trigger e WHERE `+notExtMember("pg_event_trigger", "e.oid")+`
		UNION ALL
		SELECT CASE p.prokind WHEN 'a' THEN 'aggregate' ELSE 'window function' END, p.oid::regprocedure::text
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prokind IN ('a', 'w') AND `+userSchemas+` AND `+notExtMember("pg_proc", "p.oid")+`
		UNION ALL
		SELECT 'sequence owned by a column without being its default', format('%I.%I', n.nspname, c.relname)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.refclassid = 'pg_class'::regclass
			AND d.refobjsubid > 0 AND d.deptype = 'a'
		WHERE c.relkind = 'S' AND `+userSchemas+` AND `+notExtMember("pg_class", "c.oid")+`
			AND NOT EXISTS (SELECT 1 FROM pg_attrdef a WHERE a.adrelid = d.refobjid AND a.adnum = d.refobjsubid
				AND pg_get_expr(a.adbin, a.adrelid) = 'nextval(' || quote_literal(c.oid::regclass::text) || '::regclass)')
		) u ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out model.Errors
	for rows.Next() {
		var what, name string
		if err := rows.Scan(&what, &name); err != nil {
			return nil, err
		}
		out = append(out, &model.Error{Code: CodeUnsupportedObject, Msg: what + " " + name + " cannot be written to schema files; pull leaves it out",
			Fix: "manage it outside rizome"})
	}
	return out, rows.Err()
}
