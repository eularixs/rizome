package postgres

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

// Privileges are the grants on one object, read owner-independent.
type Privileges struct {
	Object  string
	ACL     string
	Columns map[string]string
	public  string
	oid     int64
}

// Managed says which privileges and row level security Rizome manages, as
// "acl <node>", "rls <table>" and "seq <column>" keys. Nil manages all.
type Managed map[string]bool

func (m Managed) has(aspect, id string) bool { return m == nil || m[aspect+" "+id] }

// ManagedBy lists what a schema declares.
func ManagedBy(s *model.Schema) Managed {
	m := Managed{}
	for _, st := range s.Grants {
		for _, id := range st.Grant.Targets {
			switch {
			case st.Grant.RLS != "":
				m["rls "+id] = true
			case strings.HasPrefix(id, "column:"):
				m["seq "+id] = true
			default:
				m["acl "+id] = true
			}
		}
	}
	for _, n := range s.Nodes {
		if n.Kind == model.KindPolicy {
			m["rls "+n.Parent] = true
		}
	}
	return m
}

// Add marks the aspects a target recorded for a node.
func (m Managed) Add(id, aspects string) {
	for _, a := range strings.Split(aspects, ",") {
		if a != "" {
			m[a+" "+id] = true
		}
	}
}

func (m Managed) recorded() map[string]string {
	out := map[string]string{}
	for _, k := range sortedSet(m) {
		aspect, id, _ := strings.Cut(k, " ")
		if out[id] != "" {
			out[id] += ","
		}
		out[id] += aspect
	}
	return out
}

func aclList(acl, owner string) string {
	return `coalesce((SELECT string_agg(DISTINCT e, ',' ORDER BY e) FROM (
		SELECT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END
		       || '=' || a.privilege_type || CASE WHEN a.is_grantable THEN '*' ELSE '' END AS e
		FROM aclexplode(` + acl + `) a WHERE a.grantee <> ` + owner + `) x), '')`
}

func nonDefault(acl, def string) string {
	switch acl {
	case def:
		return ""
	case "":
		return aclNone
	}
	return acl
}

func (c *Catalog) readPrivileges(q func(string, func(*sql.Rows) error) error, cols map[int64]map[int]*Column) error {
	object := func(id string) string {
		switch {
		case c.Tables[id] != nil:
			return "TABLE " + qname(c.Tables[id].Schema, c.Tables[id].Name)
		case c.view(id) != nil:
			return "TABLE " + qname(c.view(id).Schema, c.view(id).Name)
		case c.Seqs[id] != nil:
			return "SEQUENCE " + qname(c.Seqs[id].Schema, c.Seqs[id].Name)
		case c.Enums[id] != nil:
			return "TYPE " + qname(c.Enums[id].Schema, c.Enums[id].Name)
		case c.Domains[id] != nil:
			return "DOMAIN " + qname(c.Domains[id].Schema, c.Domains[id].Name)
		case c.Schemas[id] != nil:
			return "SCHEMA " + QuoteIdent(c.Schemas[id].Name)
		}
		return ""
	}
	add := func(id string, p *Privileges) {
		if p.Object = object(id); p.Object != "" {
			c.Privs[id] = p
		}
	}
	err := q(`SELECT c.oid::bigint, `+aclList("c.relacl", "c.relowner")+`
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S') AND `+userSchemas, func(r *sql.Rows) error {
		p := &Privileges{}
		if err := r.Scan(&p.oid, &p.ACL); err != nil {
			return err
		}
		add(c.oids[objKey{"pg_class", p.oid, 0}], p)
		return nil
	})
	if err != nil {
		return err
	}
	err = q(`SELECT a.attrelid::bigint, a.attname, `+aclList("a.attacl", "c.relowner")+`
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE a.attacl IS NOT NULL AND NOT a.attisdropped AND `+userSchemas+` ORDER BY 1, a.attnum`, func(r *sql.Rows) error {
		var rel int64
		var name, acl string
		if err := r.Scan(&rel, &name, &acl); err != nil {
			return err
		}
		owner := c.oids[objKey{"pg_class", rel, 0}]
		if t := c.Tables[owner]; t != nil && c.hidden[model.ID(model.KindColumn, t.Schema, t.Name, name)] {
			return nil
		}
		if p := c.Privs[owner]; p != nil && acl != "" {
			if p.Columns == nil {
				p.Columns = map[string]string{}
			}
			p.Columns[name] = acl
		}
		return nil
	})
	if err != nil {
		return err
	}
	err = q(`SELECT s.oid::bigint, d.refobjid::bigint, d.refobjsubid, s.relname, n.nspname, `+aclList("s.relacl", "s.relowner")+`
		FROM pg_depend d JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S' JOIN pg_namespace n ON n.oid = s.relnamespace
		WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'a'`, func(r *sql.Rows) error {
		var rel int64
		var num int
		var name, schema string
		p := &Privileges{}
		if err := r.Scan(&p.oid, &rel, &num, &name, &schema, &p.ACL); err != nil {
			return err
		}
		if col := cols[rel][num]; col != nil && col.seq == name {
			p.Object = "SEQUENCE " + qname(schema, name)
			c.Privs[col.ID] = p
		}
		return nil
	})
	if err != nil {
		return err
	}
	def := aclList("acldefault('T', t.typowner)", "t.typowner")
	err = q(`SELECT t.oid::bigint, `+aclList("coalesce(t.typacl, acldefault('T', t.typowner))", "t.typowner")+`, `+def+`
		FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE t.typtype IN ('e', 'd') AND `+userSchemas, func(r *sql.Rows) error {
		p := &Privileges{public: "USAGE"}
		var acl, def string
		if err := r.Scan(&p.oid, &acl, &def); err != nil {
			return err
		}
		p.ACL = nonDefault(acl, def)
		add(c.oids[objKey{"pg_type", p.oid, 0}], p)
		return nil
	})
	if err != nil {
		return err
	}
	err = q(`SELECT n.oid::bigint, `+aclList("n.nspacl", "n.nspowner")+` FROM pg_namespace n WHERE `+userSchemas, func(r *sql.Rows) error {
		p := &Privileges{}
		if err := r.Scan(&p.oid, &p.ACL); err != nil {
			return err
		}
		add(c.oids[objKey{"pg_namespace", p.oid, 0}], p)
		return nil
	})
	if err != nil {
		return err
	}
	for id, f := range c.Functions {
		c.Privs[id] = &Privileges{Object: f.keyword() + " " + f.signature(), ACL: f.ACL, public: "EXECUTE", oid: f.oid}
	}
	return nil
}

func (c *Catalog) restrict(m Managed) {
	for id, p := range c.Privs {
		aspect := "acl"
		if strings.HasPrefix(id, "column:") {
			aspect = "seq"
		}
		if c.Functions[id] != nil || m.has(aspect, id) {
			continue
		}
		c.Unmanaged[id] = &Privileges{Object: p.Object, ACL: p.ACL, Columns: p.Columns, public: p.public}
		p.ACL, p.Columns = "", nil
	}
	for id, t := range c.Tables {
		if !m.has("rls", id) {
			t.RLS = ""
		}
	}
}

func (c *Catalog) acl(id string) string {
	if p := c.Privs[id]; p != nil {
		return p.ACL
	}
	return ""
}

func (c *Catalog) columnACL(id, column string) string {
	if p := c.Privs[id]; p != nil {
		return p.Columns[column]
	}
	return ""
}

func (p *Privileges) entries() []string {
	if p.ACL == "" || p.ACL == aclNone {
		return nil
	}
	return strings.Split(p.ACL, ",")
}

func grantStatement(entry, column, object string) string {
	i := strings.LastIndex(entry, "=")
	who, priv := entry[:i], entry[i+1:]
	q := "GRANT " + strings.TrimSuffix(priv, "*")
	if column != "" {
		q += " (" + QuoteIdent(column) + ")"
	}
	q += " ON " + object + " TO " + who
	if strings.HasSuffix(priv, "*") {
		q += " WITH GRANT OPTION"
	}
	return q
}

func (p *Privileges) grants(object string, keepColumn func(string) bool) []string {
	var out []string
	for _, e := range p.entries() {
		out = append(out, grantStatement(e, "", object))
	}
	for _, col := range sortedKeys(p.Columns) {
		if keepColumn != nil && !keepColumn(col) {
			continue
		}
		for _, e := range strings.Split(p.Columns[col], ",") {
			out = append(out, grantStatement(e, col, object))
		}
	}
	return out
}

func (p *Privileges) statements(object string, keepColumn func(string) bool) []string {
	out := p.grants(object, keepColumn)
	if p.public != "" && p.ACL != "" {
		out = append([]string{"REVOKE ALL ON " + object + " FROM PUBLIC"}, out...)
	}
	return out
}

func (p *Privileges) grantees() map[string]bool {
	out := map[string]bool{}
	for _, list := range append(slices.Collect(maps.Values(p.Columns)), p.ACL) {
		if list == "" || list == aclNone {
			continue
		}
		for _, e := range strings.Split(list, ",") {
			out[e[:strings.LastIndex(e, "=")]] = true
		}
	}
	return out
}

const codeSequenceNotGranted = "SEQUENCE_NOT_GRANTED"

func (c *Catalog) sequenceWarnings(src *model.Schema) model.Errors {
	holders := func(id string, privileges ...string) map[string]bool {
		out := map[string]bool{}
		p := c.Privs[id]
		if p == nil {
			return out
		}
		for _, list := range append(slices.Collect(maps.Values(p.Columns)), p.ACL) {
			for _, e := range strings.Split(list, ",") {
				if who, priv, ok := strings.Cut(e, "="); ok && slices.Contains(privileges, strings.TrimSuffix(priv, "*")) {
					out[who] = true
				}
			}
		}
		return out
	}
	var out model.Errors
	for _, tableID := range sortedKeys(c.Tables) {
		writers := holders(tableID, "INSERT")
		if len(writers) == 0 {
			continue
		}
		for _, col := range c.Tables[tableID].Columns {
			var seqs []string
			if col.seq != "" {
				seqs = []string{col.ID}
			}
			for _, u := range c.Graph.Uses(col.ID) {
				if c.Seqs[u] != nil {
					seqs = append(seqs, u)
				}
			}
			for _, id := range seqs {
				usage := holders(id, "USAGE", "UPDATE")
				name := qname(c.Tables[tableID].Schema, col.seq)
				if s := c.Seqs[id]; s != nil {
					name = qname(s.Schema, s.Name)
				}
				for _, who := range sortedSet(writers) {
					if usage[who] || usage["PUBLIC"] {
						continue
					}
					e := &model.Error{Code: codeSequenceNotGranted, Node: col.ID,
						Msg: who + " may INSERT into " + tableID + " but may not use the sequence " + name + " that fills this column, so inserts that leave it out fail",
						Fix: "add GRANT USAGE ON SEQUENCE " + name + " TO " + who + ";"}
					if n := src.Nodes[col.ID]; n != nil {
						e.Pos = n.Pos
					}
					out = append(out, e)
				}
			}
		}
	}
	return out
}

// TargetFacts is what a plan needs to know about a target and its schema.
type TargetFacts struct {
	Declared  Managed
	Unmanaged map[string]*Privileges
	Defaults  map[string][]string

	Publications map[string]*Publication
}

// DefaultGrantees lists who the connected role's default privileges grant
// new objects to, keyed by object type and schema ("" for every schema).
func DefaultGrantees(ctx context.Context, db *sql.DB) (map[string][]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT d.defaclobjtype::text, coalesce(n.nspname, ''),
		CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END
		FROM pg_default_acl d LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace, aclexplode(d.defaclacl) a
		WHERE d.defaclrole = (SELECT oid FROM pg_roles WHERE rolname = current_user) AND a.grantee <> d.defaclrole
		ORDER BY 1, 2, 3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var typ, schema, who string
		if err := rows.Scan(&typ, &schema, &who); err != nil {
			return nil, err
		}
		out[typ+" "+schema] = append(out[typ+" "+schema], who)
	}
	return out, rows.Err()
}

func (f TargetFacts) defaults(id string) []string {
	kind, rest, _ := strings.Cut(id, ":")
	schema, _, _ := strings.Cut(rest, ".")
	typ := map[string]string{"table": "r", "view": "r", "matview": "r", "sequence": "S", "column": "S",
		"function": "f", "procedure": "f", "enum": "T", "domain": "T", "schema": "n"}[kind]
	if kind == "schema" {
		schema = ""
	}
	out := slices.Clone(f.Defaults[typ+" "])
	if schema != "" {
		out = append(out, f.Defaults[typ+" "+schema]...)
	}
	return out
}

type planFix struct {
	sql     string
	onlyRun bool
}

func privilegeFixes(before, after, to *Catalog, facts TargetFacts, note func(Hazard)) []planFix {
	var out []planFix
	for _, id := range sortedKeys(to.Privs) {
		want, got, old := to.Privs[id], after.Privs[id], before.Privs[id]
		if got == nil {
			continue
		}
		aspect := "acl"
		if strings.HasPrefix(id, "column:") {
			aspect = "seq"
		}
		declared := facts.Declared[aspect+" "+id]
		created := old == nil || old.oid != got.oid
		var extra []string
		if t := to.Tables[id]; t != nil && t.Parent != "" {
			declared = facts.Declared["acl "+t.Parent] || facts.Declared["rls "+t.Parent]
		}
		if declared && created {
			extra = facts.defaults(id)
		}
		var sqls []planFix
		if got.ACL != want.ACL || !maps.Equal(got.Columns, want.Columns) || len(extra) > 0 {
			have := got.grantees()
			revoke := map[string]bool{}
			maps.Copy(revoke, have)
			for _, who := range extra {
				revoke[who] = true
			}
			if want.public != "" || revoke["PUBLIC"] {
				sqls = append(sqls, planFix{sql: "REVOKE ALL ON " + got.Object + " FROM PUBLIC"})
			}
			for _, who := range sortedSet(revoke) {
				if who != "PUBLIC" {
					sqls = append(sqls, planFix{sql: "REVOKE ALL ON " + got.Object + " FROM " + who, onlyRun: !have[who]})
				}
			}
			if want.ACL == "" && want.public != "" {
				sqls = append(sqls, planFix{sql: "GRANT " + want.public + " ON " + got.Object + " TO PUBLIC"})
			}
			for _, q := range want.grants(got.Object, nil) {
				sqls = append(sqls, planFix{sql: q})
			}
		}
		if keep := facts.Unmanaged[id]; keep != nil && !declared && created && old != nil {
			for _, q := range keep.statements(got.Object, nil) {
				sqls = append(sqls, planFix{sql: q, onlyRun: true})
			}
		}
		if len(sqls) == 0 {
			continue
		}
		msg := id + " privileges change"
		if to.Functions[id] != nil {
			msg = "function privileges change"
		}
		note(Hazard{Type: "AUTHZ_UPDATE", Message: msg})
		out = append(out, sqls...)
	}
	return out
}
