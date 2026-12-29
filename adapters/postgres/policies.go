package postgres

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

// Policy is a row level security policy node.
type Policy struct {
	ID, Table, Name         string
	Command, Using, Check   string
	Permissive              bool
	Roles                   []string
	tableSchema, tableTable string
}

const (
	hazardRLSDisabled   = "RLS_DISABLED"
	hazardPolicyDropped = "POLICY_DROPPED"
)

const (
	rlsEnable = "enable"
	rlsForce  = "force"
)

func rlsState(enabled, forced bool) string {
	var out []string
	if enabled {
		out = append(out, rlsEnable)
	}
	if forced {
		out = append(out, rlsForce)
	}
	return strings.Join(out, ",")
}

func (c *Catalog) readPolicies(q func(string, func(*sql.Rows) error) error, relOID map[int64]string, m Managed) error {
	return q(`SELECT p.oid::bigint, p.polrelid::bigint, p.polname, p.polpermissive, p.polcmd::text,
		coalesce(pg_get_expr(p.polqual, p.polrelid), ''), coalesce(pg_get_expr(p.polwithcheck, p.polrelid), ''),
		(SELECT json_agg(CASE WHEN r = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(r)) END ORDER BY 1)::text FROM unnest(p.polroles) r)
		FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+userSchemas+` ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid, rel int64
		var cmd, roles string
		p := &Policy{}
		if err := r.Scan(&oid, &rel, &p.Name, &p.Permissive, &cmd, &p.Using, &p.Check, &roles); err != nil {
			return err
		}
		t := c.Tables[relOID[rel]]
		if t == nil || t.Parent != "" || !m.has("rls", t.ID) {
			return nil
		}
		if err := json.Unmarshal([]byte(roles), &p.Roles); err != nil {
			return err
		}
		slices.Sort(p.Roles)
		p.Command = map[string]string{"*": "all", "r": "select", "a": "insert", "w": "update", "d": "delete"}[cmd]
		p.Table, p.tableSchema, p.tableTable = t.ID, t.Schema, t.Name
		p.ID = model.ID(model.KindPolicy, t.Schema, t.Name, p.Name)
		c.Policies[p.ID] = p
		c.oids[objKey{"pg_policy", oid, 0}] = p.ID
		return nil
	})
}

func (p *Policy) on() string { return QuoteIdent(p.Name) + " ON " + qname(p.tableSchema, p.tableTable) }

func (p *Policy) createSQL() string {
	s := "CREATE POLICY " + p.on()
	if !p.Permissive {
		s += " AS RESTRICTIVE"
	}
	if p.Command != "all" {
		s += " FOR " + strings.ToUpper(p.Command)
	}
	s += " TO " + strings.Join(p.Roles, ", ")
	if p.Using != "" {
		s += " USING (" + p.Using + ")"
	}
	if p.Check != "" {
		s += " WITH CHECK (" + p.Check + ")"
	}
	return s
}

func rlsSQL(t *Table, what string) string {
	return "ALTER TABLE " + qname(t.Schema, t.Name) + " " + what + " ROW LEVEL SECURITY"
}

func (t *Table) rlsStatements() []string {
	var out []string
	for _, f := range strings.Split(t.RLS, ",") {
		if f != "" {
			out = append(out, rlsSQL(t, strings.ToUpper(f)))
		}
	}
	return out
}

func policyFixes(before, after, to *Catalog, note func(Hazard)) []planFix {
	var out []planFix
	add := func(q string) { out = append(out, planFix{sql: q}) }
	for _, id := range sortedKeys(to.Tables) {
		t, got := to.Tables[id], after.Tables[id]
		if got == nil || got.RLS == t.RLS {
			continue
		}
		existed := before.Tables[id] != nil
		for _, f := range []string{rlsEnable, rlsForce} {
			was, want := strings.Contains(got.RLS, f), strings.Contains(t.RLS, f)
			switch {
			case want && !was:
				add(rlsSQL(t, strings.ToUpper(f)))
				if existed {
					note(Hazard{Type: "AUTHZ_UPDATE", Message: id + " row level security starts to apply"})
				}
			case was && !want:
				verb := map[string]string{rlsEnable: "DISABLE", rlsForce: "NO FORCE"}[f]
				add(rlsSQL(t, verb))
				note(Hazard{Type: hazardRLSDisabled, Message: id + " " + verb + " ROW LEVEL SECURITY lets roles see rows the policies hid"})
			}
		}
	}
	for _, id := range sortedKeys(after.Policies) {
		p, want := after.Policies[id], to.Policies[id]
		if want == nil || want.createSQL() != p.createSQL() {
			add("DROP POLICY " + p.on())
		}
	}
	for _, id := range sortedKeys(to.Policies) {
		p, got := to.Policies[id], after.Policies[id]
		if got == nil || got.createSQL() != p.createSQL() {
			add(p.createSQL())
		}
		if before.Policies[id] == nil && before.Tables[p.Table] != nil {
			note(Hazard{Type: "AUTHZ_UPDATE", Message: id + " is a new policy on an existing table"})
		}
	}
	for _, id := range sortedKeys(before.Policies) {
		p, want := before.Policies[id], to.Policies[id]
		if to.Tables[p.Table] != nil && (want == nil || want.createSQL() != p.createSQL()) {
			note(Hazard{Type: hazardPolicyDropped, Message: id + " is dropped, or replaced by a new definition"})
		}
	}
	return out
}
