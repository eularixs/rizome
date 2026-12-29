package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
)

type ExpandInfo struct {
	Table      string                    `json:"table"`
	Column     string                    `json:"column"`
	From       string                    `json:"from"`
	To         string                    `json:"to"`
	Using      string                    `json:"using"`
	Phase      string                    `json:"phase"`
	RowsDone   int64                     `json:"rows_done"`
	Rows       int64                     `json:"rows_estimate"`
	Statements postgres.ExpandStatements `json:"statements"`
}

type expandJob struct {
	spec    *postgres.ExpandSpec
	scratch *postgres.ExpandSpec
	column  postgres.ExpandColumn
	phase   string
	done    int64
}

func (j *expandJob) info() ExpandInfo {
	s := j.spec
	return ExpandInfo{Table: s.Table, Column: s.Column, From: s.From, To: s.To, Using: s.Using, Phase: j.phase,
		RowsDone: j.done, Rows: s.Rows, Statements: s.Statements}
}

func expandError(code, node, msg, fix string) *model.Error {
	return &model.Error{Code: code, Node: node, Msg: msg, Fix: fix}
}

func columnOf(c *postgres.Catalog, table, name string) *postgres.Column {
	if t := c.Tables[table]; t != nil {
		for _, col := range t.Columns {
			if col.Name == name {
				return col
			}
		}
	}
	return nil
}

func inExpandScope(id, table string, expect map[string]string, catalogs ...*postgres.Catalog) bool {
	if _, ok := expect[id]; ok || id == table {
		return true
	}
	name := strings.TrimPrefix(table, "table:")
	for _, kind := range []string{"column:", "constraint:", "fk:", "trigger:", "policy:"} {
		if strings.HasPrefix(id, kind+name+".") {
			return true
		}
	}
	for _, c := range catalogs {
		if ix := c.Indexes[id]; ix != nil && ix.Table == table {
			return true
		}
	}
	return false
}

func openErrors(r *PlanResult, open []postgres.ExpandRow, catalogs ...*postgres.Catalog) model.Errors {
	var errs model.Errors
	for _, row := range open {
		s := row.Spec
		for _, ch := range r.Changes {
			if !inExpandScope(ch.ID, s.Table, s.Expect, catalogs...) || (ch.Op != "removed" && r.Desired.Hashes[ch.ID] == s.Expect[ch.ID]) {
				continue
			}
			fix := "finish or abort the change of " + s.Column + " first"
			if row.Phase == postgres.PhaseSwapped {
				fix = "rizome apply --phase contract first"
			}
			code := postgres.CodeExpandInProgress
			msg := s.Column + " has an open expand/contract change (" + row.Phase + ")"
			if ch.ID == s.Column {
				code, msg = postgres.CodeExpandSpecChanged, "the files no longer match the open change ("+row.Phase+")"
			}
			errs = append(errs, expandError(code, ch.ID, msg, fix))
		}
	}
	return errs
}

func (p *Project) expandCandidates(ctx context.Context, r *PlanResult, open []postgres.ExpandRow, live, want *postgres.Catalog,
	wantDB *postgres.TempDB, renames map[string]string) ([]postgres.ExpandColumn, model.Errors) {
	d := r.Desired
	annotated := map[string]*model.Node{}
	for _, n := range d.Loaded.Schema.Nodes {
		if n.Expand != nil {
			annotated[model.ID(model.KindColumn, n.Schema, n.Name, n.Sub)] = n
		}
	}
	resume := map[string]postgres.ExpandRow{}
	for _, row := range open {
		if row.Phase != postgres.PhaseSwapped {
			resume[row.Spec.Column] = row
		}
	}
	ids := map[string]bool{}
	for id := range annotated {
		ids[id] = true
	}
	for id := range resume {
		ids[id] = true
	}
	var out []postgres.ExpandColumn
	var errs model.Errors
	tables := map[string]string{}
	for _, id := range slices.Sorted(mapKeys(ids)) {
		row, resumed := resume[id]
		n := annotated[id]
		if d.Hashes[id] == "" {
			if resumed {
				errs = append(errs, expandError(postgres.CodeExpandSpecChanged, id, "the column is no longer in the desired schema", "restore it, or abort the change"))
			}
			continue
		}
		schema, rest, _ := strings.Cut(strings.TrimPrefix(id, "column:"), ".")
		table, name, _ := strings.Cut(rest, ".")
		tableID := model.ID(model.KindTable, schema, table, "")
		wantCol := columnOf(want, tableID, name)
		liveCol := columnOf(live, tableID, name)
		c := postgres.ExpandColumn{Node: id, TableNode: tableID, Schema: schema, Table: table, Name: name, To: wantCol.Type,
			Collation: wantCol.Collation, Default: wantCol.Default, NotNull: wantCol.NotNull, Hash: d.Hashes[id]}
		refuse := func(msg, fix string) {
			errs = append(errs, expandError(postgres.CodeExpandRefused, id, msg, fix))
		}
		if old := cmpOr(renames[id], renames[tableID]); old != "" && liveCol == nil {
			from := columnOf(live, cmpOr(renames[tableID], tableID), lastPart(cmpOr(renames[id], id)))
			if from != nil && from.Type != wantCol.Type {
				refuse("the column is renamed and changes type in one step", "rename in a separate apply")
			}
			continue
		}
		if resumed {
			s := row.Spec
			c.From, c.Using = s.From, s.Using
			if n != nil {
				from, err := postgres.CanonicalType(ctx, wantDB.DB, n.Expand.From)
				same := err == nil && from == s.From
				if same && n.Expand.Using != "" {
					using, err := postgres.Conversion(ctx, wantDB.DB, c.With(n.Expand.Using))
					same = err == nil && using == s.Using
				}
				if !same {
					errs = append(errs, expandError(postgres.CodeExpandSpecChanged, id, "the @rizome:expand annotation changed", "restore it, or abort the change"))
					continue
				}
			}
			if d.Hashes[id] != s.Expect[id] {
				continue
			}
		} else {
			if liveCol == nil || liveCol.Type == wantCol.Type {
				continue
			}
			from, err := postgres.CanonicalType(ctx, wantDB.DB, n.Expand.From)
			if err != nil {
				refuse("expand from "+n.Expand.From+": "+err.Error(), "fix the annotation")
				continue
			}
			if from != liveCol.Type {
				refuse("the annotation says from "+from+" but the column is "+liveCol.Type, "update or remove the annotation")
				continue
			}
			c.From = from
			if c.Using, err = postgres.Conversion(ctx, wantDB.DB, c.With(n.Expand.Using)); err != nil {
				refuse(err.Error(), "fix the annotation or the type")
				continue
			}
		}
		if prev := tables[tableID]; prev != "" {
			refuse("two columns of one table ("+prev+")", "change them in separate applies")
			continue
		}
		tables[tableID] = id
		out = append(out, c)
	}
	return out, errs
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func lastPart(id string) string { return id[strings.LastIndex(id, ".")+1:] }

func (p *Project) expandSpecs(ctx context.Context, r *PlanResult, o PlanOptions, c postgres.ExpandColumn, row *postgres.ExpandRow, major int,
	t *postgres.Target, live, copied, want *postgres.Catalog, clone, wantDB *postgres.TempDB) (*expandJob, model.Errors) {
	refuse := func(code, msg, fix string) (*expandJob, model.Errors) {
		return nil, model.Errors{expandError(code, c.Node, msg, fix)}
	}
	read := func(err error) (*expandJob, model.Errors) { return nil, Fail(CodeTargetDown, err.Error(), "") }
	source, err := postgres.InspectColumn(ctx, clone.DB, copied, c.WithType(c.From))
	if err != nil {
		return read(err)
	}
	facts, skip := source, o.SkipBackfill
	if row == nil {
		if facts, err = postgres.InspectColumn(ctx, t.DB, live, c.WithType(c.From)); err != nil {
			return read(err)
		}
	} else {
		skip = row.Spec.SkipBackfill
	}
	desired, err := postgres.InspectColumn(ctx, wantDB.DB, want, c)
	if err != nil {
		return read(err)
	}
	if problems := append(facts.Refusals(), desired.Refusals()...); len(problems) > 0 {
		return refuse(postgres.CodeExpandRefused, strings.Join(slices.Compact(problems), "; "),
			"remove the object, or remove the annotation and accept the lock")
	}
	if !slices.Equal(facts.Names(), desired.Names()) {
		return refuse(postgres.CodeExpandRefused, "the indexes, constraints or dependents of the column also change", "apply the other changes first")
	}
	if !facts.HasKey() {
		return refuse(postgres.CodeExpandNoKey, c.TableNode+" has no primary key or unique index of NOT NULL columns", "add a primary key")
	}
	if row == nil {
		if msg, err := facts.SequenceProblem(ctx, t.DB, c); err != nil {
			return read(err)
		} else if msg != "" {
			return refuse(postgres.CodeExpandRefused, msg, "keep the column serial with an integer type, or remove the sequence first")
		}
		if skip && c.NotNull {
			return refuse(postgres.CodeExpandRefused, "--skip-backfill leaves old rows null, but the column is NOT NULL", "drop --skip-backfill")
		}
	}
	spec := postgres.NewExpandSpec(c, skip)
	twins, errs := p.Build(ctx, major, r.Desired.Loaded.Schema, r.Desired.keep)
	if len(errs) > 0 {
		return nil, errs
	}
	defer twins.Drop()
	if err := postgres.TwinDefs(ctx, twins.DB, spec, desired); err != nil {
		return refuse(postgres.CodeExpandRefused, "cannot build the twin indexes and constraints: "+err.Error(), "apply the other changes first")
	}
	scratch := *spec
	scratch.Build(c, source, want, major)
	job := &expandJob{scratch: &scratch, column: c.WithType(c.From), phase: postgres.PhaseNone}
	if row != nil {
		job.spec, job.phase, job.done = row.Spec, row.Phase, row.RowsDone
		return job, nil
	}
	if taken, err := spec.NameTaken(ctx, t.DB); err != nil {
		return read(err)
	} else if taken != "" {
		return refuse(postgres.CodeExpandRefused, "the name "+taken+" rizome needs is already used", "rename that object")
	}
	spec.Expect = map[string]string{}
	for id, h := range r.Desired.Hashes {
		if inExpandScope(id, c.TableNode, nil, want) || slices.Contains(facts.Names(), id) {
			spec.Expect[id] = h
		}
	}
	spec.Watch = facts.Watch()
	spec.Build(c, facts, want, major)
	job.spec = spec
	return job, nil
}

func (r *PlanResult) refuseExpand(errs ...*model.Error) {
	r.Errors = append(r.Errors, errs...)
	r.jobs, r.Plan = nil, &postgres.Plan{}
}

func (p *Project) planExpand(ctx context.Context, r *PlanResult, o PlanOptions, t *postgres.Target, major int, live *postgres.Catalog,
	clone, wantDB *postgres.TempDB, declared postgres.Declared, renames map[string]string) (bool, model.Errors) {
	annotated := len(r.open) > 0
	for _, n := range r.Desired.Loaded.Schema.Nodes {
		annotated = annotated || n.Expand != nil
	}
	if !annotated {
		return false, nil
	}
	fail := func(err error) (bool, model.Errors) { return false, Fail(postgres.CodePlanFailed, err.Error(), "") }
	want, err := postgres.ReadCatalog(ctx, wantDB.DB, declared)
	if err != nil {
		return fail(err)
	}
	copied, err := postgres.ReadCatalog(ctx, clone.DB, declared)
	if err != nil {
		return fail(err)
	}
	candidates, errs := p.expandCandidates(ctx, r, r.open, live, want, wantDB, renames)
	errs = append(openErrors(r, r.open, live, want), errs...)
	for _, c := range candidates {
		if len(errs) > 0 {
			break
		}
		var row *postgres.ExpandRow
		for i := range r.open {
			if r.open[i].Spec.Column == c.Node {
				row = &r.open[i]
			}
		}
		job, jobErrs := p.expandSpecs(ctx, r, o, c, row, major, t, live, copied, want, clone, wantDB)
		if errs = append(errs, jobErrs...); job != nil {
			r.jobs = append(r.jobs, job)
		}
	}
	if len(errs) == 0 {
		for _, j := range r.jobs {
			if err := j.scratch.Scratch(ctx, clone.DB); err != nil {
				errs = append(errs, expandError(postgres.CodeExpandRefused, j.spec.Column,
					"the change fails on a copy of the target: "+err.Error(), "apply the other changes first"))
			}
		}
	}
	if len(errs) == 0 && len(r.jobs) > 0 {
		after, err := postgres.ReadCatalog(ctx, clone.DB, declared)
		if err != nil {
			return fail(err)
		}
		got, wanted := columnDefs(after), columnDefs(want)
		for _, j := range r.jobs {
			for _, id := range slices.Sorted(mapKeys(j.spec.Expect)) {
				if got[id] != wanted[id] {
					errs = append(errs, expandError(postgres.CodeExpandRefused, id,
						"the table has other changes than the column type", "apply the other changes first"))
				}
			}
		}
	}
	if len(errs) > 0 {
		r.refuseExpand(errs...)
		return true, nil
	}
	return false, nil
}

func (r *PlanResult) addExpand() {
	if len(r.jobs) == 0 {
		return
	}
	empty := r.Plan.Empty()
	for _, j := range r.jobs {
		r.Expand = append(r.Expand, j.info())
		r.Plan.Hazards = append(r.Plan.Hazards, expandHazards(j.spec)...)
		r.SQL += j.spec.Script()
	}
	if empty {
		r.Plan.Cost = fmt.Sprintf("expand/contract of %d column(s), in several transactions", len(r.jobs))
	}
}

func (r *PlanResult) runExpand(ctx context.Context, sess *postgres.Session, rec postgres.Record, declared postgres.Declared) error {
	hold := map[string]bool{}
	for _, j := range r.jobs {
		for id := range j.spec.Expect {
			hold[id] = true
		}
	}
	if !r.Plan.Empty() || slices.ContainsFunc(r.Changes, func(c graph.Change) bool { return !hold[c.ID] }) {
		first := rec
		first.Hold, first.Version, first.Snapshot, first.PlanSQL = hold, r.Current.Version, r.Current.Snapshot, r.Plan.SQL()
		if err := sess.Execute(ctx, r.Plan, first, postgres.ExecuteOptions{Declared: declared}); err != nil {
			return err
		}
	}
	size := r.options.BatchSize
	if size <= 0 {
		size = 5000
	}
	for i, j := range r.jobs {
		if err := sess.Expand(ctx, postgres.ExpandRun{Spec: j.spec, Column: j.column, Record: rec, Declared: declared,
			Last: i == len(r.jobs)-1, BatchSize: size, BatchDelay: r.options.BatchDelay, Hook: r.options.Hook}); err != nil {
			return err
		}
	}
	return nil
}

func expandHazards(s *postgres.ExpandSpec) []postgres.Hazard {
	out := []postgres.Hazard{{Type: postgres.HazardExpandCompat, Message: s.Column + " changes from " + s.From + " to " + s.To +
		" by expand/contract: the table has an extra column during expand, then the new type and a new column order. " +
		"The application must work with both types; cached plans and SELECT * can break. From the swap until contract, INSERT and COPY without a column list fail. " +
		"While a unique twin index exists, INSERT ... ON CONFLICT can fail with a unique violation"}}
	if s.SkipBackfill {
		return append(out, postgres.Hazard{Type: postgres.HazardExpandHidden,
			Message: s.Column + ": old rows read as NULL after the swap until something fills them"})
	}
	out = append(out, postgres.Hazard{Type: postgres.HazardExpandSpace, Message: s.Column +
		": every row is rewritten once; expect about one extra copy of the table and its indexes, plus WAL and replica lag"})
	if len(s.Triggers) > 0 {
		out = append(out, postgres.Hazard{Type: postgres.HazardExpandTriggers,
			Message: s.Column + ": the backfill fires the triggers " + strings.Join(s.Triggers, ", ")})
	}
	return out
}

func columnDefs(c *postgres.Catalog) map[string]string {
	out := map[string]string{}
	for id, n := range c.Graph.Nodes {
		out[id] = string(n.Def)
	}
	return out
}

func (p *Project) closeExpand(ctx context.Context, url string, o PlanOptions, command string) (*ApplyResult, model.Errors) {
	force := o.ForceContract && (slices.Contains(o.AllowHazards, "all") || slices.Contains(o.AllowHazards, "DELETES_DATA"))
	if o.ForceContract && !force {
		return nil, Fail(CodeHazard, "DATA LOSS: DELETES_DATA: --force drops old values that have no new one",
			"approve it: --allow-hazards DELETES_DATA")
	}
	t, err := postgres.OpenTarget(ctx, url)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "check the target URL and that the database is up")
	}
	defer t.Close()
	sess, errs := lockTarget(ctx, t)
	if len(errs) > 0 {
		return nil, errs
	}
	defer sess.Unlock()
	major, err := postgres.ServerMajor(ctx, t.DB)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	_, ts, err := t.Read(ctx)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	open, err := t.Expands(ctx)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	res := &ApplyResult{PlanResult: PlanResult{Target: o.DB, Major: major, Current: ts, Plan: &postgres.Plan{Cost: "nothing to do"}}}
	ready := slices.DeleteFunc(slices.Clone(open), func(r postgres.ExpandRow) bool { return (r.Phase == postgres.PhaseSwapped) == o.Abort })
	if len(ready) == 0 {
		ready = open
	}
	done := "contracted"
	if o.Abort {
		done = "aborted"
	}
	rec := postgres.Record{Actor: p.author(), Command: command, Version: ts.Version, Snapshot: ts.Snapshot, From: ts.Snapshot}
	for _, row := range ready {
		run := postgres.ExpandRun{Spec: row.Spec, Record: rec, Force: force, Hook: o.Hook}
		step := sess.Contract
		if o.Abort {
			step = sess.Abort
		}
		if err := step(ctx, run); err != nil {
			var refused model.Errors
			if errors.As(err, &refused) {
				res.Errors = append(res.Errors, refused...)
			} else {
				res.Errors = append(res.Errors, &model.Error{Code: CodeApplyFailed, Msg: err.Error(), Fix: "fix the cause, then run the same command again"})
			}
			return res, nil
		}
		info := (&expandJob{spec: row.Spec, phase: done, done: row.RowsDone}).info()
		res.Expand = append(res.Expand, info)
		res.Plan.Cost = "expand/contract: " + done
	}
	res.Applied = true
	return res, nil
}

var expandSuggestSize int64 = 1 << 30

func (p *Project) suggestExpand(ctx context.Context, r *PlanResult, t *postgres.Target, live *postgres.Catalog, wantDB *postgres.TempDB,
	declared postgres.Declared) model.Errors {
	var changed []graph.Change
	for _, ch := range r.Changes {
		if n := r.Desired.Loaded.Schema.Nodes[ch.ID]; ch.Op == "changed" && strings.HasPrefix(ch.ID, "column:") && n != nil && n.Expand == nil {
			changed = append(changed, ch)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	want, err := postgres.ReadCatalog(ctx, wantDB.DB, declared)
	if err != nil {
		return nil
	}
	var out model.Errors
	for _, ch := range changed {
		n := r.Desired.Loaded.Schema.Nodes[ch.ID]
		tableID := model.ID(model.KindTable, n.Schema, n.Name, "")
		from, to := columnOf(live, tableID, n.Sub), columnOf(want, tableID, n.Sub)
		if from == nil || to == nil || from.Type == to.Type {
			continue
		}
		c := postgres.ExpandColumn{Node: ch.ID, TableNode: tableID, Schema: n.Schema, Table: n.Name, Name: n.Sub,
			From: from.Type, To: from.Type, Collation: from.Collation, Default: from.Default, NotNull: from.NotNull}
		if big, err := postgres.RewritesLarge(ctx, t.DB, c, to.Type, expandSuggestSize); err != nil || !big {
			continue
		}
		facts, err := postgres.InspectColumn(ctx, t.DB, live, c)
		if err != nil || len(facts.Refusals()) > 0 || !facts.HasKey() {
			continue
		}
		out = append(out, expandError(postgres.CodeExpandSuggested, ch.ID, "changing "+from.Type+" to "+to.Type+
			" rewrites a large table while it is locked", "add above the column: -- @rizome:expand from "+from.Type))
	}
	return out
}

func (p *Project) checkExpand(ctx context.Context, l *Loaded) model.Errors {
	var nodes []*model.Node
	for _, n := range l.Schema.Nodes {
		if n.Expand != nil {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	db, errs := p.Build(ctx, p.Cfg.Major(), l.Schema, nil)
	if len(errs) > 0 {
		return errs
	}
	defer db.Drop()
	cat, err := postgres.ReadCatalog(ctx, db.DB, func(id string) bool { return l.Schema.Nodes[id] != nil })
	if err != nil {
		return Fail(postgres.CodePlanFailed, err.Error(), "")
	}
	for _, n := range nodes {
		tableID := model.ID(model.KindTable, n.Schema, n.Name, "")
		col := columnOf(cat, tableID, n.Sub)
		if col == nil {
			continue
		}
		c := postgres.ExpandColumn{Schema: n.Schema, Table: n.Name, Name: n.Sub, To: col.Type, Using: n.Expand.Using}
		if c.From, err = postgres.CanonicalType(ctx, db.DB, n.Expand.From); err == nil {
			_, err = postgres.Conversion(ctx, db.DB, c)
		}
		if err != nil {
			errs = append(errs, &model.Error{Code: postgres.CodeExpandRefused, Node: model.ID(model.KindColumn, n.Schema, n.Name, n.Sub),
				Pos: n.Pos, Msg: "@rizome:expand: " + err.Error(), Fix: "fix the annotation or the type"})
		}
	}
	slices.SortFunc(errs, func(a, b *model.Error) int { return strings.Compare(a.Node, b.Node) })
	return errs
}
