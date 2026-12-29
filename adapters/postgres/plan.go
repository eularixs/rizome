package postgres

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
	"github.com/stripe/pg-schema-diff/pkg/diff"
)

// Step is one execution unit of a plan.
type Step struct {
	Online     bool     `json:"online"`         // runs outside the transaction
	Node       string   `json:"node,omitempty"` // online steps: the index node
	Before     bool     `json:"before,omitempty"`
	Statements []string `json:"statements"` // without trailing semicolons
	Hazards    []string `json:"hazards,omitempty"`
}

// Hazard is a named risk that needs approval (AP-3).
type Hazard struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Plan moves a database from one schema to another.
type Plan struct {
	Steps   []Step   `json:"steps"`
	Hazards []Hazard `json:"hazards"`
	Cost    string   `json:"cost"`
	Dropped []string `json:"recreated,omitempty"` // dependents dropped and recreated (AP-4)
}

func (s Step) dropsInvalid() bool {
	return s.Before && len(s.Statements) == 1 && strings.HasPrefix(s.Statements[0], dropInvalidIndex)
}

// Empty reports whether the plan does nothing.
func (p *Plan) Empty() bool {
	for _, s := range p.Steps {
		if len(s.Statements) > 0 {
			return false
		}
	}
	return true
}

// SQL renders the plan as a script with step headers.
func (p *Plan) SQL() string {
	var b strings.Builder
	n := len(p.Steps)
	for i, s := range p.Steps {
		if s.Online {
			why := "@rizome:online"
			if s.Before {
				why = "new enum labels"
				if s.dropsInvalid() {
					why = "invalid index of an interrupted apply"
				}
			}
			fmt.Fprintf(&b, "-- step %d of %d · outside transaction (%s)\n", i+1, n, why)
			for _, st := range s.Statements {
				b.WriteString(st + ";\n")
			}
			continue
		}
		fmt.Fprintf(&b, "-- step %d of %d · one transaction\nBEGIN;\n", i+1, n)
		for _, st := range s.Statements {
			b.WriteString(st + ";\n")
		}
		b.WriteString("COMMIT;\n")
	}
	return b.String()
}

// Plan error codes.
const (
	CodePlanFailed  = "PLAN_FAILED"
	CodePlanInvalid = "PLAN_INVALID"
)

var (
	createIndexRe = regexp.MustCompile(`(?is)^\s*CREATE\s+(UNIQUE\s+)?INDEX\s+(CONCURRENTLY\s+)?(IF NOT EXISTS\s+)?("?[^\s"]+"?(\."?[^\s"]+"?)?)\s+ON\s+(?:ONLY\s+)?("?[^\s"(]+"?(\."?[^\s"(]+"?)?)`)
	extUpdateRe   = regexp.MustCompile(`(?is)^\s*ALTER\s+EXTENSION\s+\S+\s+UPDATE`)
	extVersionRe  = regexp.MustCompile(`(?i)^(\s*CREATE\s+EXTENSION\s.*?)\s+VERSION\s+"[^"]*"`)
	typeRe        = regexp.MustCompile(`(?i)^(CREATE|ALTER|DROP)\s+TYPE\s`)
	securityRe    = regexp.MustCompile(`(?is)^\s*((GRANT|REVOKE)\s|(CREATE|ALTER|DROP)\s+POLICY\s|ALTER\s+TABLE\s.*\sROW\s+LEVEL\s+SECURITY\s*$)`)
)

func matviewRebuilt(a, b *View) bool {
	return a.Query != b.Query || a.Options != b.Options || !slices.Equal(a.Columns, b.Columns)
}

// MakePlan plans from -> to. from must be a scratch database holding the
// current state (it is modified: the plan is executed on it to validate
// it). to holds the desired state. declared decides constraint folding
// (see ReadCatalog) on both sides. online lists index nodes to build
// CONCURRENTLY in their own steps.
func MakePlan(ctx context.Context, from, to *TempDB, declared Declared, online map[string]bool, renames map[string]string,
	target ...TargetFacts) (*Plan, model.Errors) {
	var facts TargetFacts
	if len(target) > 0 {
		facts = target[0]
	}
	fail := func(err error) model.Errors {
		return model.Errors{{Code: CodePlanFailed, Msg: err.Error(), Fix: "report this plan failure; the schemas involved build fine on their own"}}
	}
	toCat, err := ReadCatalog(ctx, to.DB, declared)
	if err != nil {
		return nil, fail(err)
	}
	fromCat, err := ReadCatalog(ctx, from.DB, declared)
	if err != nil {
		return nil, fail(err)
	}
	renamed, err := renameObjects(ctx, from.DB, renames, fromCat, toCat)
	if err != nil {
		return nil, fail(err)
	}
	if len(renamed) > 0 {
		if fromCat, err = ReadCatalog(ctx, from.DB, declared); err != nil {
			return nil, fail(err)
		}
	}

	if errs := partitionChanges(fromCat, toCat); len(errs) > 0 {
		return nil, errs
	}
	kinds, errs := diffKinds(fromCat, toCat)
	if len(errs) > 0 {
		return nil, errs
	}

	// Pass 1 (AP-4): drop dependents of nodes whose interface changes or
	// that go away; pass 2 recreates them.
	var changed []string
	dropSet := map[string]bool{}
	for id, n := range fromCat.Graph.Nodes {
		m := toCat.Graph.Nodes[id]
		rebuilt := m != nil && n.Kind == model.KindMatview && matviewRebuilt(fromCat.Matviews[id], toCat.Matviews[id])
		if m == nil || string(m.Iface) != string(n.Iface) || rebuilt {
			changed = append(changed, id)
		}
		if rebuilt || (n.Kind == model.KindPolicy && (m == nil || string(m.Def) != string(n.Def))) {
			dropSet[id] = true
		}
	}
	slices.Sort(changed)
	order, err := fromCat.Graph.Order()
	if err != nil {
		return nil, fail(err)
	}
	var deps []string
	for _, id := range changed {
		deps = append(deps, fromCat.Graph.Dependents(id)...)
	}
	for _, id := range deps {
		switch fromCat.Graph.Nodes[id].Kind {
		case model.KindView, model.KindTrigger, model.KindMatview, model.KindPolicy:
			dropSet[id] = true
		case model.KindIndex:
			// Postgres would rebuild it inside the transaction; an online
			// index is dropped there and rebuilt CONCURRENTLY afterwards.
			dropSet[id] = dropSet[id] || online[id]
		case model.KindFunction, model.KindProcedure:
			if fromCat.Functions[id].Lang == "sql" {
				dropSet[id] = true
			}
		}
	}
	enumDeps := map[string]bool{}
	for _, id := range kinds.replaced {
		for _, d := range fromCat.Graph.Dependents(id) {
			enumDeps[d] = true
			switch fromCat.Graph.Nodes[d].Kind {
			case model.KindView, model.KindTrigger, model.KindMatview, model.KindIndex, model.KindFunction, model.KindProcedure,
				model.KindFK, model.KindConstraint, model.KindPolicy:
				dropSet[d] = true
			}
		}
	}
	p := &Plan{Steps: []Step{{Statements: renamed}}}
	for i := len(order) - 1; i >= 0; i-- {
		id := order[i]
		if !dropSet[id] {
			continue
		}
		stmt := fromCat.dropSQL(id)
		if stmt == "" {
			stmt = fromCat.dropConstraintSQL(id)
		}
		if stmt == "" {
			continue
		}
		if _, err := from.DB.ExecContext(ctx, stmt); err != nil {
			return nil, fail(fmt.Errorf("drop dependent %s: %w", id, err))
		}
		p.Steps[0].Statements = append(p.Steps[0].Statements, stmt)
		if fromCat.Policies[id] == nil || toCat.Policies[id] != nil {
			p.Dropped = append(p.Dropped, id)
		}
	}
	slices.Sort(p.Dropped)

	pre := func(q string) error {
		if _, err := from.DB.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", firstLine(q), err)
		}
		return nil
	}
	affected := maps.Clone(enumDeps)
	for _, id := range changed {
		affected[id] = true
	}
	released, removedPublications := fromCat.releasePublications(toCat, affected)
	for _, q := range released {
		if err := pre(q); err != nil {
			return nil, fail(err)
		}
	}
	p.Steps[0].Statements = append(p.Steps[0].Statements, released...)
	for _, s := range kinds.labels {
		for _, q := range s.Statements {
			if err := pre(q); err != nil {
				return nil, fail(err)
			}
		}
	}
	var oldTypes []string
	if len(kinds.replaced) > 0 {
		stmts := fromCat.releaseColumns(enumDeps)
		for _, q := range stmts {
			if err := pre(q); err != nil {
				return nil, fail(err)
			}
		}
		p.Steps[0].Statements = append(p.Steps[0].Statements, stmts...)
		for _, id := range kinds.replaced {
			stmts, dropOld, err := replaceEnum(ctx, from.DB, fromCat, toCat, id)
			if err != nil {
				return nil, fail(err)
			}
			for _, q := range stmts {
				if err := pre(q); err != nil {
					return nil, fail(err)
				}
			}
			p.Steps[0].Statements = append(p.Steps[0].Statements, stmts...)
			oldTypes = append(oldTypes, dropOld)
		}
	}
	ran := len(p.Steps[0].Statements)
	p.Steps[0].Statements = append(p.Steps[0].Statements, kinds.creates...)

	schemas := map[string]bool{DefaultSchema: true}
	for _, c := range []*Catalog{fromCat, toCat} {
		for _, n := range c.Graph.Nodes {
			if n.Kind == model.KindPublication {
				continue
			}
			schemas[strings.SplitN(strings.SplitN(n.ID, ":", 2)[1], ".", 2)[0]] = true
		}
	}
	gen, err := diff.Generate(ctx, diff.DBSchemaSource(from.DB), diff.DBSchemaSource(to.DB),
		diff.WithDoNotValidatePlan(), diff.WithNoConcurrentIndexOps(), diff.WithIncludeSchemas(sortedSet(schemas)...))
	if err != nil {
		return nil, fail(err)
	}

	seen := map[string]bool{}
	addHazard := func(h Hazard) {
		k := h.Type + "|" + h.Message
		if !seen[k] {
			seen[k] = true
			p.Hazards = append(p.Hazards, h)
		}
	}
	for _, s := range gen.Statements {
		ddl := strings.TrimSuffix(strings.TrimSpace(s.DDL), ";")
		if extUpdateRe.MatchString(ddl) {
			continue // extension versions follow the server, not the schema
		}
		if typeRe.MatchString(ddl) || securityRe.MatchString(ddl) {
			continue // planned by rizome
		}
		ddl = extVersionRe.ReplaceAllString(ddl, "$1")
		if strings.HasPrefix(ddl, "CREATE MATERIALIZED VIEW") {
			ddl = strings.TrimSuffix(ddl, "\nWITH NO DATA")
		}
		var hz []string
		m := createIndexRe.FindStringSubmatch(ddl)
		goesOnline := m != nil && online[indexID(m[4], m[6])]
		for _, h := range s.Hazards {
			if goesOnline && h.Type == "ACQUIRES_SHARE_LOCK" {
				continue // built CONCURRENTLY instead
			}
			if h.Type == "HAS_UNTRACKABLE_DEPENDENCIES" && strings.HasPrefix(ddl, "CREATE SEQUENCE") {
				continue
			}
			hz = append(hz, h.Type)
			addHazard(Hazard{Type: h.Type, Message: h.Message})
		}
		if m != nil {
			id := indexID(m[4], m[6])
			if goesOnline {
				conc := createIndexRe.ReplaceAllStringFunc(ddl, func(h string) string {
					return strings.Replace(h, "INDEX ", "INDEX CONCURRENTLY ", 1)
				})
				if m[2] != "" {
					conc = ddl
				}
				p.Steps = append(p.Steps, Step{Online: true, Node: id, Statements: []string{conc}, Hazards: hz})
				continue
			}
		}
		p.Steps[0].Statements = append(p.Steps[0].Statements, ddl)
		p.Steps[0].Hazards = append(p.Steps[0].Hazards, hz...)
	}
	p.Steps[0].Statements = append(append(p.Steps[0].Statements, kinds.drops...), oldTypes...)
	hazard := func(h Hazard) {
		p.Steps[0].Hazards = append(p.Steps[0].Hazards, h.Type)
		addHazard(h)
	}
	for _, id := range kinds.replaced {
		hazard(Hazard{Type: hazardEnumReplaced, Message: id + " loses or reorders labels, so the type is replaced; " +
			"rows that still hold a removed label make the apply fail and roll back"})
	}
	for _, id := range removedPublications {
		hazard(Hazard{Type: hazardPublicationDropped, Message: id + " is dropped; its subscribers stop receiving changes"})
	}
	for _, id := range p.Dropped {
		if toCat.Matviews[id] != nil {
			hazard(Hazard{Type: "IMPACTS_DATABASE_PERFORMANCE", Message: id + " is dropped and created again, and its query runs during the apply"})
		}
	}
	for _, s := range p.Steps[1:] {
		if fromCat.Graph.Nodes[s.Node] != nil {
			addHazard(Hazard{Type: "INDEX_GAP", Message: fmt.Sprintf("queries using %s run without it between step %d and step %d",
				s.Node, len(kinds.labels)+1, len(kinds.labels)+len(p.Steps))})
		}
	}
	if len(p.Steps[0].Statements) == 0 && len(p.Steps) > 1 {
		p.Steps = p.Steps[1:]
	}
	slices.SortFunc(p.Hazards, func(a, b Hazard) int { return strings.Compare(a.Type+a.Message, b.Type+b.Message) })
	p.Cost = cost(p)

	// Validate: run the plan on the copy and compare every node with the target.
	if err := p.runOn(ctx, from, ran); err != nil {
		return nil, model.Errors{{Code: CodePlanInvalid, Msg: "plan fails on the scratch copy: " + err.Error() + "\n" + p.SQL(),
			Fix: "update or drop the dependents the error names, then rizome check"}}
	}
	after, err := ReadCatalog(ctx, from.DB, declared)
	if err != nil {
		return nil, fail(err)
	}
	// Row level security, policies and privileges: rizome plans them itself,
	// and a recreated object starts from the default, so compare after the DDL.
	var found []Hazard
	note := func(h Hazard) { found = append(found, h) }
	fix := append(policyFixes(fromCat, after, toCat, note), privilegeFixes(fromCat, after, toCat, facts, note)...)
	fix = append(fix, publicationFixes(fromCat, after, toCat, facts.Publications, note)...)
	if len(fix) > 0 {
		if p.Steps[0].Online {
			p.Steps = append([]Step{{}}, p.Steps...)
		}
		for _, f := range fix {
			p.Steps[0].Statements = append(p.Steps[0].Statements, f.sql)
			if f.onlyRun {
				continue // its role may only exist on the target
			}
			if _, err := from.DB.ExecContext(ctx, f.sql); err != nil {
				return nil, fail(fmt.Errorf("%s: %w", f.sql, err))
			}
		}
		for _, h := range found {
			if !slices.Contains(p.Steps[0].Hazards, h.Type) {
				p.Steps[0].Hazards = append(p.Steps[0].Hazards, h.Type)
			}
			addHazard(h)
		}
		slices.SortFunc(p.Hazards, func(a, b Hazard) int { return strings.Compare(a.Type+a.Message, b.Type+b.Message) })
		p.Cost = cost(p)
		if after, err = ReadCatalog(ctx, from.DB, declared); err != nil {
			return nil, fail(err)
		}
	}
	errs = nil
	for _, id := range toCat.Graph.IDs() {
		a, want := after.Graph.Nodes[id], toCat.Graph.Nodes[id]
		if a == nil || string(a.Def) != string(want.Def) {
			errs = append(errs, &model.Error{Code: CodePlanInvalid, Node: id,
				Msg: "after the plan, the node does not match the desired schema", Fix: "report this plan; it needs a manual step"})
		}
	}
	for id := range after.Graph.Nodes {
		if toCat.Graph.Nodes[id] == nil {
			errs = append(errs, &model.Error{Code: CodePlanInvalid, Node: id,
				Msg: "after the plan, the node still exists", Fix: "report this plan; it needs a manual step"})
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	if len(kinds.labels) > 0 {
		if !p.Steps[0].Online && len(p.Steps[0].Statements) == 0 {
			p.Steps = p.Steps[1:]
		}
		p.Steps = append(kinds.labels, p.Steps...)
		p.Cost = cost(p)
	}
	return p, nil
}

// indexID names the index node of a CREATE INDEX. An unqualified index name
// lives in its table's schema.
func indexID(name, table string) string {
	name = strings.ReplaceAll(name, `"`, "")
	if !strings.Contains(name, ".") {
		schema := DefaultSchema
		if s, _, ok := strings.Cut(strings.ReplaceAll(table, `"`, ""), "."); ok {
			schema = s
		}
		name = schema + "." + name
	}
	return "index:" + name
}

func cost(p *Plan) string {
	var parts []string
	online, before, invalid := 0, 0, 0
	for _, s := range p.Steps {
		switch {
		case s.dropsInvalid():
			invalid++
		case s.Before:
			before++
		case s.Online:
			online++
		}
	}
	if before > 0 {
		parts = append(parts, fmt.Sprintf("%d enum step(s) before the transaction", before))
	}
	if invalid > 0 {
		parts = append(parts, fmt.Sprintf("%d invalid index(es) dropped first", invalid))
	}
	switch {
	case p.Empty():
		return "nothing to do"
	case online == 0 && before+invalid == len(p.Steps):
	case online == 0:
		parts = append(parts, "catalog-only · 1 transaction")
	default:
		parts = append(parts, fmt.Sprintf("1 transaction + %d online step(s)", online))
	}
	for _, h := range p.Hazards {
		if h.Type == "IMPACTS_DATABASE_PERFORMANCE" && strings.Contains(strings.ToLower(h.Message), "rewrite") {
			parts = append(parts, "may rewrite a table")
			break
		}
	}
	if len(p.Dropped) > 0 {
		parts = append(parts, fmt.Sprintf("%d dependent(s) recreated", len(p.Dropped)))
	}
	return strings.Join(parts, " · ")
}

// Recost recomputes Cost after steps or hazards were added.
func (p *Plan) Recost() { p.Cost = cost(p) }

// runOn executes the plan on the scratch copy (renames and pass-1 drops already ran).
// Inside the transaction step, a statement that fails is retried after the
// others, and the order that worked becomes the plan's order: pg-schema-diff
// can emit a BEGIN ATOMIC function before a table its body reads.
func (p *Plan) runOn(ctx context.Context, db *TempDB, ran int) error {
	for i := range p.Steps {
		s := &p.Steps[i]
		if s.Online {
			for _, st := range s.Statements {
				if _, err := db.DB.ExecContext(ctx, st); err != nil {
					return fmt.Errorf("%s: %w", firstLine(st), err)
				}
			}
			continue
		}
		skip := 0
		if i == 0 {
			skip = ran
		}
		done := slices.Clone(s.Statements[:skip])
		pending := s.Statements[skip:]
		var lastErr error
		for len(pending) > 0 {
			var next []string
			for _, st := range pending {
				if _, err := db.DB.ExecContext(ctx, st); err != nil {
					next = append(next, st)
					lastErr = fmt.Errorf("%s: %w", firstLine(st), err)
					continue
				}
				done = append(done, st)
			}
			if len(next) == len(pending) {
				return lastErr
			}
			pending = next
		}
		s.Statements = done
	}
	return nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " ..."
	}
	return s
}

// dropSQL drops one dependent (views, triggers, SQL functions).
func (c *Catalog) dropSQL(id string) string {
	switch {
	case c.Views[id] != nil:
		v := c.Views[id]
		return "DROP VIEW " + qname(v.Schema, v.Name)
	case c.Triggers[id] != nil:
		tg := c.Triggers[id]
		t := c.Tables[tg.Table]
		return "DROP TRIGGER " + QuoteIdent(id[strings.LastIndex(id, ".")+1:]) + " ON " + qname(t.Schema, t.Name)
	case c.Functions[id] != nil:
		f := c.Functions[id]
		return "DROP " + f.keyword() + " " + f.signature()
	case c.Matviews[id] != nil:
		v := c.Matviews[id]
		return "DROP MATERIALIZED VIEW " + qname(v.Schema, v.Name)
	case c.Enums[id] != nil:
		e := c.Enums[id]
		return "DROP TYPE " + qname(e.Schema, e.Name)
	case c.Domains[id] != nil:
		d := c.Domains[id]
		return "DROP DOMAIN " + qname(d.Schema, d.Name)
	case c.Seqs[id] != nil:
		s := c.Seqs[id]
		return "DROP SEQUENCE " + qname(s.Schema, s.Name)
	case c.Schemas[id] != nil:
		return "DROP SCHEMA " + QuoteIdent(c.Schemas[id].Name)
	case c.Publications[id] != nil:
		return "DROP " + c.Publications[id].on()
	case c.Policies[id] != nil:
		return "DROP POLICY " + c.Policies[id].on()
	case c.Indexes[id] != nil:
		return "DROP INDEX " + strings.TrimPrefix(strings.TrimPrefix(id, "index:"), DefaultSchema+".")
	}
	return ""
}
