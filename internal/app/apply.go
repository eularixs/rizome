package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/config"
	"github.com/eularixs/rizome/internal/core/changeset"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/core/profile"
	"github.com/eularixs/rizome/internal/core/state"
	"github.com/eularixs/rizome/internal/core/version"
)

// Codes for plan and apply.
const (
	CodeDrift        = "DRIFT"
	CodeBaseMismatch = "BASE_MISMATCH"
	CodeRequirement  = "REQUIREMENT_FAILED"
	CodeHazard       = "HAZARD_NOT_APPROVED"
	CodeLocked       = "APPLY_LOCKED"
	CodeTargetDown   = "TARGET_UNAVAILABLE"
	CodeVersionPins  = "VERSION_MISMATCH"
	CodeCloneFailed  = "CLONE_FAILED"
	CodeApplyFailed  = "APPLY_FAILED"
	CodePlanChanged  = "PLAN_CHANGED"
	CodeApproval     = "APPROVAL_REQUIRED"
)

// Desired is the schema a target should reach.
type Desired struct {
	Name     string            `json:"name"`
	Profile  string            `json:"profile,omitempty"`
	Version  string            `json:"version,omitempty"`
	Snapshot string            `json:"snapshot"`
	Hashes   map[string]string `json:"-"` // selected node -> migration hash
	Loaded   *Loaded           `json:"-"`
	keep     func(string) bool
}

// DesiredOptions say what to plan to.
type DesiredOptions struct {
	To      string // version (profile/x.y.z), Git ref, or "" for the working tree
	Profile string // selection; default: the target's profile, else everything
	Bundle  string // bundle directory (offline)
	PubKey  string // bundle signature key
}

// ResolveDesired loads the desired schema and its selection.
func (p *Project) ResolveDesired(ctx context.Context, o DesiredOptions) (*Desired, model.Errors) {
	if o.Bundle != "" {
		return p.bundleDesired(ctx, o)
	}
	wt, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	if v := version.Find(wt.Versions, o.To); v != nil {
		return p.versionDesired(ctx, v)
	}
	l, name := wt, "working tree"
	if o.To != "" {
		src, errs := p.At(o.To)
		if len(errs) > 0 {
			return nil, errs
		}
		if l, errs = p.Load(ctx, src); len(errs) > 0 {
			return nil, errs
		}
		name = src.Name
	}
	d := &Desired{Name: name, Profile: o.Profile, Loaded: l}
	if o.Profile != "" {
		res, errs := profile.Resolve(o.Profile, l.Profiles, l.Tree)
		if len(errs) > 0 {
			return nil, errs
		}
		d.keep = res.Ships
	}
	d.fill()
	return d, nil
}

func (d *Desired) fill() {
	d.Hashes = map[string]string{}
	for id, n := range d.Loaded.Tree.Nodes {
		if d.keep == nil || d.keep(id) {
			d.Hashes[id] = n.Hash
		}
	}
	d.Snapshot = graph.Snapshot(d.Hashes)
}

// versionDesired rebuilds a version from its commit and checks the pins.
func (p *Project) versionDesired(ctx context.Context, v *version.Version) (*Desired, model.Errors) {
	// Rebuild from the version's commit; if this clone does not have it
	// (a copied project, a shallow clone), the working tree is used and the
	// pins below prove it still builds exactly that version.
	src := p.WorkingTree()
	if v.Commit != "" && p.Repo != nil {
		if s, errs := p.At(v.Commit); len(errs) == 0 {
			src = s
		}
	}
	l, errs := p.Load(ctx, src)
	if len(errs) > 0 {
		return nil, errs
	}
	d := &Desired{Name: v.Name, Profile: v.Profile, Version: v.Name, Loaded: l,
		keep: func(id string) bool { _, ok := v.Nodes[id]; return ok }}
	d.fill()
	if errs := pinErrors(v, d.Hashes); len(errs) > 0 {
		return nil, errs
	}
	return d, nil
}

func pinErrors(v *version.Version, got map[string]string) model.Errors {
	var errs model.Errors
	for _, id := range slices.Sorted(mapKeys(v.Nodes)) {
		if got[id] != v.Nodes[id] {
			errs = append(errs, &model.Error{Code: CodeVersionPins, Node: id, Pos: model.Pos{File: v.File},
				Msg: fmt.Sprintf("version pins %s but its commit builds %s", v.Nodes[id], orDash(got[id])),
				Fix: "the version's commit is missing or was rewritten; restore it (git fetch) or create a new version"})
		}
	}
	return errs
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// TargetURL resolves --db: a target name from rizome.hcl, or a URL.
func (p *Project) TargetURL(db string) (string, *config.Target, model.Errors) {
	if t := p.Cfg.Target(db); t != nil {
		if t.URL == "" {
			return "", t, Fail(CodeNoTarget, "target "+db+" has no URL (is its environment variable set?)", "export the variable named in rizome.hcl")
		}
		if db == devTarget {
			url, errs := p.devURL(t)
			return url, t, errs
		}
		return t.URL, t, nil
	}
	if strings.Contains(db, "://") {
		return db, nil, nil
	}
	return "", nil, Fail(CodeNoTarget, "no target "+db+" in rizome.hcl", "use a target name from rizome.hcl or a postgres:// URL")
}

// PlanOptions configure plan and apply.
type PlanOptions struct {
	DesiredOptions
	DB            string
	AllowHazards  []string // hazard types approved, or "all"
	Reviewed      string   // a plan JSON written by rizome plan --out
	Force         bool     // rizome force: ignore drift and bases, allow every hazard
	Approve       bool     // targets with require_approval
	SkipBackfill  bool
	BatchSize     int
	BatchDelay    time.Duration
	Phase         string
	Abort         bool
	ForceContract bool
	Hook          func(string) `json:"-"`
}

// PlanResult is rizome plan (and the first half of apply).
type PlanResult struct {
	Target              string              `json:"target"`
	Database            string              `json:"database,omitempty"`
	Major               int                 `json:"server_major"`
	Current             state.TargetState   `json:"current"`
	Desired             *Desired            `json:"desired"`
	Drift               []state.DriftItem   `json:"drift"`
	Bases               map[string]string   `json:"bases"` // node -> hash recorded on the target before the change
	Changes             []graph.Change      `json:"changes"`
	Requirements        []RequirementResult `json:"requirements"`
	Gates               []RequirementResult `json:"gates"`
	Plan                *postgres.Plan      `json:"plan"`
	SQL                 string              `json:"sql"`
	DiffersFromReviewed *bool               `json:"differs_from_reviewed,omitempty"`
	Errors              model.Errors        `json:"errors,omitempty"`
	Warnings            model.Errors        `json:"warnings,omitempty"`
	Overrides           []OverrideUse       `json:"overrides,omitempty"`
	Operations          []OperationUse      `json:"operations,omitempty"`
	Expand              []ExpandInfo        `json:"expand,omitempty"`

	jobs    []*expandJob
	open    []postgres.ExpandRow
	options PlanOptions
	suggest model.Errors

	override     *postgres.OverrideRun
	overrideFrom *changeset.Changeset
	customs      map[string]postgres.CustomRecord
	operation    *postgres.OperationRecord
	invalid      []string
	unrecorded   map[string]bool
}

// RequirementResult is one @rizome:requires check (BD-3).
type RequirementResult struct {
	Node    string `json:"node"`
	SQL     string `json:"sql"`
	Message string `json:"message"`
	OK      bool   `json:"ok"`
}

// Plan computes the plan against the live target (AP-1). The target is
// only read; the plan is built and validated on scratch copies.
func (p *Project) Plan(ctx context.Context, o PlanOptions) (*PlanResult, model.Errors) {
	url, tcfg, errs := p.TargetURL(o.DB)
	if len(errs) > 0 {
		return nil, errs
	}
	if o.Profile == "" && tcfg != nil {
		o.Profile = tcfg.Profile
	}
	d, errs := p.ResolveDesired(ctx, o.DesiredOptions)
	if len(errs) > 0 {
		return nil, errs
	}
	t, err := postgres.OpenTarget(ctx, url)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "check the target URL and that the database is up")
	}
	defer t.Close()
	r, errs := p.planOn(ctx, t, o, d)
	if r != nil {
		r.Warnings = append(r.Warnings, r.suggest...)
	}
	return r, errs
}

func (p *Project) planOn(ctx context.Context, t *postgres.Target, o PlanOptions, d *Desired) (*PlanResult, model.Errors) {
	r := &PlanResult{Target: o.DB, Desired: d, options: o}
	if o.DB == devTarget {
		r.Database = p.devDatabase
	}
	major, err := postgres.ServerMajor(ctx, t.DB)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	r.Major = major
	stored, ts, err := t.Read(ctx)
	if err != nil {
		return nil, Fail(CodeTargetDown, "read "+postgres.StateSchema+": "+err.Error(), "")
	}
	r.Current = ts
	if r.open, err = t.Expands(ctx); err != nil {
		return nil, Fail(CodeTargetDown, "read "+postgres.StateSchema+": "+err.Error(), "")
	}
	if o.Force && len(r.open) > 0 {
		s := r.open[0].Spec
		r.Errors = append(r.Errors, expandError(postgres.CodeExpandInProgress, s.Column, "force cannot run while an expand/contract change is open",
			"rizome apply --phase contract, or rizome apply --abort"))
	}
	declared := func(id string) bool { _, ok := stored[id]; return ok || d.Loaded.Schema.Nodes[id] != nil }
	renames := d.Loaded.Schema.Renames()
	facts := postgres.TargetFacts{Declared: postgres.ManagedBy(d.Loaded.Schema)}
	recorded := recordedManaged(stored)
	managed := renamedManaged(facts.Declared, renames)
	maps.Copy(managed, recorded)
	live, err := postgres.ReadTarget(ctx, t.DB, declared, managed)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	seen := live
	if !maps.Equal(managed, recorded) {
		if seen, err = postgres.ReadTarget(ctx, t.DB, declared, recorded); err != nil {
			return nil, Fail(CodeTargetDown, err.Error(), "")
		}
	}
	var ignore []string
	if p.Cfg.Drift != nil {
		ignore = p.Cfg.Drift.Ignore
	}
	if r.invalid, r.unrecorded, err = t.Interrupted(ctx, live, stored); err == nil && seen != live {
		_, _, err = t.Interrupted(ctx, seen, stored)
	}
	if err != nil {
		return nil, Fail(CodeTargetDown, "read "+postgres.StateSchema+": "+err.Error(), "")
	}
	r.customs = customRecords(d.Loaded, func(id string) bool { return d.Hashes[id] != "" })
	applied, customLive, custom, errs := readCustoms(ctx, t, stored, r.customs)
	if len(errs) > 0 {
		return nil, errs
	}
	hashes := postgres.LiveHashes(seen)
	maps.Copy(hashes, customLive)
	r.Drift = state.Drift(stored, hashes, postgres.Parents(seen), ignore)
	r.Drift = append(r.Drift, foreignPolicies(live, stored, d, r.Drift, ignore)...)
	r.Drift = slices.DeleteFunc(r.Drift, func(i state.DriftItem) bool {
		return r.unrecorded[i.Node] || slices.Contains(r.invalid, i.Node)
	})
	if facts.Defaults, err = postgres.DefaultGrantees(ctx, t.DB); err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	facts.Unmanaged = maps.Clone(live.Unmanaged)
	facts.Publications = live.Publications
	for id, old := range renames {
		if u := live.Unmanaged[old]; u != nil {
			facts.Unmanaged[id] = u
		}
	}
	if !o.Force {
		for _, dr := range r.Drift {
			msg := fmt.Sprintf("live definition %s differs from what rizome applied (%s)", dr.Live, dr.Stored)
			if dr.Stored == "-" {
				msg = "added by hand to a table rizome manages"
			}
			fix := "rizome pull --db " + o.DB + " to turn the drift into a change, or rizome force on dev"
			if strings.HasPrefix(dr.Node, "custom:") {
				msg = "its check query returns something else than what rizome recorded (" + dr.Live + " instead of " + dr.Stored + ")"
				fix = "restore the object on " + o.DB + " (pull cannot read a custom node), or rizome force on dev"
			}
			r.Errors = append(r.Errors, &model.Error{Code: CodeDrift, Node: dr.Node, Msg: msg, Fix: fix})
		}
	}

	// Changes and bases: what the target recorded vs what is desired.
	r.Bases = map[string]string{}
	for _, id := range d.Loaded.Tree.Order {
		h, ok := d.Hashes[id]
		if !ok {
			continue
		}
		base := "-"
		if st, ok := stored[id]; ok {
			base = st.Hash
		}
		if base == h {
			continue
		}
		ch := graph.Change{ID: id, Base: base, New: h, Op: "changed", Change: "hash " + base + " → " + h}
		if base == "-" {
			ch.Op, ch.Change = "created", "created"
			if live.Graph.Nodes[id] != nil || custom.exists[id] {
				ch.Op, ch.Change = "adopted", "exists, recorded from now on"
			}
		}
		r.Changes = append(r.Changes, ch)
		r.Bases[id] = base
	}
	for _, id := range slices.Sorted(mapKeys(stored)) {
		if _, ok := d.Hashes[id]; !ok {
			r.Changes = append(r.Changes, graph.Change{ID: id, Base: stored[id].Hash, New: "-", Op: "removed", Change: "removed"})
			r.Bases[id] = stored[id].Hash
		}
	}
	r.Errors = append(r.Errors, p.baseErrors(d, stored, ts, o)...)

	// Requirements are checked before any step runs (BD-3).
	for _, id := range slices.Sorted(mapKeys(d.Hashes)) {
		for _, req := range d.Loaded.Tree.Nodes[id].Requires {
			ok, err := requirementMet(ctx, t.DB, req.SQL)
			rr := RequirementResult{Node: id, SQL: req.SQL, Message: req.Message, OK: ok && err == nil}
			r.Requirements = append(r.Requirements, rr)
			if !rr.OK {
				msg := req.Message
				if err != nil {
					msg += " (" + err.Error() + ")"
				}
				r.Errors = append(r.Errors, &model.Error{Code: CodeRequirement, Node: id, Pos: d.Loaded.Tree.Nodes[id].Pos,
					Msg: msg, Fix: "ask the server's administrator; nothing was changed"})
			}
		}
	}
	r.Gates, r.Warnings = runGates(ctx, t.DB, d.Loaded.Tree, r.Changes, live)

	// Roles are cluster-level and never created by rizome (FN-6 grants).
	// Only GRANTs on functions this target ships need their grantees there.
	roles := map[string]model.Pos{}
	for _, g := range d.Loaded.Schema.Grants {
		shipped := false
		for _, id := range g.Grant.Targets {
			shipped = shipped || d.Hashes[id] != ""
		}
		if g.Grant.Revoke || !shipped {
			continue
		}
		for _, role := range g.Grant.Roles {
			if _, seen := roles[role]; !seen {
				roles[role] = g.Pos
			}
		}
	}
	for _, id := range slices.Sorted(mapKeys(d.Hashes)) {
		n := d.Loaded.Schema.Nodes[id]
		if n == nil {
			continue
		}
		for _, role := range n.Roles {
			if _, seen := roles[role]; !seen {
				roles[role] = n.Pos
			}
		}
	}
	for _, role := range slices.Sorted(mapKeys(roles)) {
		ok, err := t.Requirement(ctx, "SELECT 1 FROM pg_roles WHERE rolname = '"+strings.ReplaceAll(role, "'", "''")+"'")
		if err != nil || !ok {
			r.Errors = append(r.Errors, &model.Error{Code: CodeRequirement, Pos: roles[role],
				Msg: "role " + role + " does not exist on the target (it is granted privileges or named by a policy)",
				Fix: "create the role on the server (CREATE ROLE " + role + "); rizome does not manage roles"})
		}
	}

	for _, dr := range r.Drift {
		custom.repair[dr.Node] = o.Force
	}
	run := customSteps(applied, r.customs, d.Loaded.Tree.Order, custom)
	r.Errors = append(r.Errors, run.errs...)

	done, err := t.Operations(ctx)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	operation, uses, blocked := chooseOperation(d, operationFacts{changes: r.Changes, stored: stored, done: done, live: live,
		exists: custom.exists, force: o.Force, db: o.DB})
	r.Operations = uses
	if len(blocked) > 0 {
		r.Errors = append(r.Errors, blocked...)
		r.Plan = &postgres.Plan{}
		return r, nil
	}
	over := postgres.OverrideRun{Declared: declared, Managed: managed,
		Recorded: func(id string) bool { _, ok := stored[id]; return ok }}
	if operation != nil {
		errs = p.planOperation(ctx, r, operation, run, major, over)
	} else {
		errs = p.planGenerated(ctx, r, o, t, major, stored, live, renames, facts, declared, run, over)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	for _, e := range hazardErrors(r.Plan, o.AllowHazards) {
		if !o.Force || strings.HasPrefix(e.Msg, hazardHandWrittenSQL+":") {
			r.Errors = append(r.Errors, e)
		}
	}
	if o.Reviewed != "" {
		b, err := os.ReadFile(o.Reviewed)
		if err != nil {
			return nil, Fail(CodeBadInput, err.Error(), "")
		}
		var rev PlanResult
		if err := json.Unmarshal(b, &rev); err != nil {
			return nil, Fail(CodeBadInput, "reviewed plan: "+err.Error(), "pass a file written by rizome plan --out")
		}
		differs := rev.SQL != r.SQL
		r.DiffersFromReviewed = &differs
		if differs {
			r.Errors = append(r.Errors, &model.Error{Code: CodePlanChanged,
				Msg: "the live database changed since the plan was reviewed; the plan differs", Fix: "review the new plan: rizome plan --db " + o.DB})
		}
		for id, b := range rev.Bases {
			if s, ok := stored[id]; (ok && s.Hash != b) || (!ok && b != "-") {
				r.Errors = append(r.Errors, &model.Error{Code: CodeBaseMismatch, Node: id,
					Msg: fmt.Sprintf("reviewed against base %s, target is at %s", b, orDash(stored[id].Hash)), Fix: "plan again"})
			}
		}
	}
	return r, nil
}

func (p *Project) planOperation(ctx context.Context, r *PlanResult, c *changeset.Changeset, run customRun, major int,
	over postgres.OverrideRun) model.Errors {
	d, op := r.Desired, c.Operation
	want, errs := p.Build(ctx, major, d.Loaded.Schema, d.keep)
	if len(errs) > 0 {
		return errs
	}
	defer want.Drop()
	statements, err := postgres.Statements(op.SQL)
	if err != nil {
		return Fail(postgres.CodeOperation, "operation "+op.Name+": sql "+err.Error(), "fix sql in "+c.File)
	}
	statements = slices.Concat(run.removes, statements, run.applies)
	plan := operationPlan(c, statements)
	addHazards(plan, run.hazards)
	r.operation = &postgres.OperationRecord{Changeset: c.Slug, Name: op.Name, Node: op.Node, From: op.From, To: op.To, Verify: op.Verify}
	r.overrideFrom = c
	return p.useHandSQL(ctx, r, plan, statements, want, over)
}

func (p *Project) planGenerated(ctx context.Context, r *PlanResult, o PlanOptions, t *postgres.Target, major int, stored map[string]state.NodeState,
	live *postgres.Catalog, renames map[string]string, facts postgres.TargetFacts, declared postgres.Declared, run customRun,
	over postgres.OverrideRun) model.Errors {
	d := r.Desired
	// Plan on scratch: a copy of the target's managed objects -> desired.
	// A kept object keeps the schema it lives in.
	// Objects added by hand to managed tables are cloned too, so the plan
	// (and force) removes them like any other drift.
	added := map[string]bool{}
	for _, dr := range r.Drift {
		added[dr.Node] = dr.Stored == "-"
	}
	before := previousIDs(d, renames, live)
	keepID := func(id string) bool {
		_, ok := stored[id]
		return ok || d.Hashes[id] != "" || added[id] || before[id] || r.unrecorded[id]
	}
	keepLive := func(id string) bool {
		if keepID(id) {
			return true
		}
		if !strings.HasPrefix(id, "schema:") {
			return false
		}
		for _, u := range live.Graph.UsedBy(id) {
			if keepID(u) {
				return true
			}
		}
		return false
	}
	clone, errs := p.clone(ctx, major, live, keepLive)
	if len(errs) > 0 {
		return errs
	}
	defer clone.Drop()
	want2, errs := p.Build(ctx, major, d.Loaded.Schema, d.keep)
	if len(errs) > 0 {
		return errs
	}
	defer want2.Drop()
	refused, errs := p.planExpand(ctx, r, o, t, major, live, clone, want2, declared, renames)
	if len(errs) > 0 || refused {
		return errs
	}
	plan, errs := postgres.MakePlan(ctx, clone, want2, declared, Online(d.Loaded.Schema), renames, facts)
	if len(errs) > 0 {
		return errs
	}
	chosen, uses := chooseOverride(d.Loaded.Changesets, r.Changes, o.Force)
	r.Overrides = uses
	if len(r.jobs) > 0 && (chosen != nil || len(run.removes)+len(run.applies) > 0) {
		r.refuseExpand(expandError(postgres.CodeExpandRefused, r.jobs[0].spec.Column,
			"an override or a custom node changes in the same apply", "apply the other changes first"))
		return nil
	}
	if chosen != nil {
		r.Plan = plan
		return p.useOverride(ctx, r, chosen, run, want2, over)
	}
	r.Plan = withCustoms(plan, run)
	r.Plan.DropInvalid(r.invalid)
	r.SQL = r.Plan.SQL()
	r.addExpand()
	r.suggest = p.suggestExpand(ctx, r, t, live, want2, declared)
	return nil
}

func renamedManaged(m postgres.Managed, renames map[string]string) postgres.Managed {
	out := maps.Clone(m)
	for k := range m {
		aspect, id, _ := strings.Cut(k, " ")
		if old := renames[id]; old != "" {
			out[aspect+" "+old] = true
		}
	}
	return out
}

func foreignPolicies(live *postgres.Catalog, stored map[string]state.NodeState, d *Desired, drift []state.DriftItem, ignore []string) []state.DriftItem {
	var out []state.DriftItem
	hashes := postgres.LiveHashes(live)
	for _, id := range slices.Sorted(mapKeys(live.Policies)) {
		_, recorded := stored[id]
		if recorded || d.Hashes[id] != "" || state.Ignored(id, ignore) ||
			slices.ContainsFunc(drift, func(i state.DriftItem) bool { return i.Node == id }) {
			continue
		}
		out = append(out, state.DriftItem{Node: id, Stored: "-", Live: hashes[id]})
	}
	return out
}

func previousIDs(d *Desired, renames map[string]string, live *postgres.Catalog) map[string]bool {
	out := map[string]bool{}
	for id := range d.Hashes {
		n := d.Loaded.Schema.Nodes[id]
		if n == nil || live.Graph.Nodes[id] != nil || (n.Kind != model.KindTable && n.Parent == "") {
			continue
		}
		table, sub := n.Name, n.Sub
		tableID := model.ID(model.KindTable, n.Schema, n.Name, "")
		if old := renames[tableID]; old != "" && live.Graph.Nodes[tableID] == nil {
			table = old[strings.LastIndex(old, ".")+1:]
		}
		if old := renames[id]; old != "" && n.Kind == model.KindColumn {
			sub = old[strings.LastIndex(old, ".")+1:]
		}
		prev := model.ID(n.Kind, n.Schema, table, sub)
		if prev == id {
			continue
		}
		out[prev] = true
		if live.Graph.Nodes[prev] != nil {
			source := model.ID(model.KindTable, n.Schema, table, "")
			for _, k := range live.DeclaredConstraints(source, n.Name, renames, func(id string) bool { return d.Hashes[id] != "" }) {
				out[k] = true
			}
		}
	}
	return out
}

// baseErrors is CF-5: when the target records a version, every node must
// still be at that version's hash before it moves.
func (p *Project) baseErrors(d *Desired, stored map[string]state.NodeState, ts state.TargetState, o PlanOptions) model.Errors {
	if o.Force || ts.Version == "" {
		return nil
	}
	v := version.Find(d.Loaded.Versions, ts.Version)
	if v == nil {
		return nil
	}
	var errs model.Errors
	for id, h := range v.Nodes {
		if s, ok := stored[id]; ok && s.Hash != h && s.Hash != d.Hashes[id] {
			errs = append(errs, &model.Error{Code: CodeBaseMismatch, Node: id,
				Msg: fmt.Sprintf("target records version %s, which pins %s, but the node is at %s", ts.Version, h, s.Hash),
				Fix: "find who changed the target (rizome status --db), then plan again"})
		}
	}
	return errs
}

func hazardErrors(plan *postgres.Plan, allowed []string) model.Errors {
	var errs model.Errors
	for _, h := range plan.Hazards {
		if slices.Contains(allowed, "all") || slices.Contains(allowed, h.Type) {
			continue
		}
		e := &model.Error{Code: CodeHazard, Msg: h.Type + ": " + h.Message, Fix: "approve it: --allow-hazards " + h.Type}
		if h.Type == "DELETES_DATA" {
			e.Msg = "DATA LOSS: " + e.Msg
		}
		errs = append(errs, e)
	}
	return errs
}

// clone copies the target's managed objects onto a scratch database.
func (p *Project) clone(ctx context.Context, major int, live *postgres.Catalog, keep func(string) bool) (*postgres.TempDB, model.Errors) {
	order, err := live.Graph.Order()
	if err != nil {
		return nil, Fail(CodeCloneFailed, err.Error(), "")
	}
	sch := model.NewSchema()
	for _, st := range live.Render(order, keep, nil) {
		stmts, errs := postgres.ParseFile("target/"+st.File, st.SQL)
		if len(errs) > 0 {
			return nil, Fail(CodeCloneFailed, "cannot copy "+st.Main+": "+errs.Error(), "report this: rizome could not render a live object")
		}
		for _, s := range stmts {
			if err := sch.Add(s); err != nil {
				return nil, Fail(CodeCloneFailed, err.Error(), "")
			}
		}
	}
	db, errs := p.Build(ctx, major, sch, nil)
	if len(errs) > 0 {
		return nil, prefix(errs, "copying the target onto scratch: ")
	}
	return db, nil
}

// ApplyResult is rizome apply.
type ApplyResult struct {
	PlanResult
	Applied bool `json:"applied"`
}

// Apply runs the guarded sequence: lock, drift, base, requirements, gates,
// execute, record (PRD 9.1). Nothing runs until every check passes.
func (p *Project) Apply(ctx context.Context, o PlanOptions, command string) (*ApplyResult, model.Errors) {
	url, tcfg, errs := p.TargetURL(o.DB)
	if len(errs) > 0 {
		return nil, errs
	}
	if o.Force && (tcfg == nil || !tcfg.AllowForce) {
		return nil, Fail(CodeNotAllowed, "force is allowed only on targets with allow_force = true in rizome.hcl", "use rizome apply, or a dev target")
	}
	if tcfg != nil && tcfg.RequireApproval && !o.Approve {
		return nil, Fail(CodeApproval, "target "+o.DB+" requires approval", "review rizome plan --db "+o.DB+", then rerun with --approve")
	}
	contract := o.Phase == "contract"
	switch {
	case o.Phase != "" && o.Phase != "expand" && !contract:
		return nil, Fail(CodeBadInput, "unknown phase "+o.Phase, "use --phase expand or --phase contract")
	case o.Abort && o.Phase != "":
		return nil, Fail(CodeBadInput, "--abort and --phase cannot be used together", "drop one of them")
	case o.ForceContract && !contract:
		return nil, Fail(CodeBadInput, "--force is only for --phase contract", "drop --force")
	case o.Abort || contract:
		return p.closeExpand(ctx, url, o, command)
	}
	if o.Profile == "" && tcfg != nil {
		o.Profile = tcfg.Profile
	}
	d, errs := p.ResolveDesired(ctx, o.DesiredOptions)
	if len(errs) > 0 {
		return nil, errs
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
	pr, errs := p.planOn(ctx, t, o, d)
	if len(errs) > 0 {
		return nil, errs
	}
	res := &ApplyResult{PlanResult: *pr}
	res.Errors, res.Warnings = append(res.Errors, res.Warnings...), nil
	if len(res.Errors) > 0 {
		return res, nil
	}
	if err := p.execute(ctx, t, sess, d, pr, command); err != nil {
		var mismatch model.Errors
		if errors.As(err, &mismatch) {
			res.Errors = append(res.Errors, mismatch...)
			return res, nil
		}
		res.Errors = append(res.Errors, &model.Error{Code: CodeApplyFailed, Msg: err.Error(), Fix: "fix the cause, then rizome apply again"})
		return res, nil
	}
	res.Applied = true
	return res, nil
}

func lockTarget(ctx context.Context, t *postgres.Target) (*postgres.Session, model.Errors) {
	sess, err := t.Lock(ctx)
	if err != nil {
		if postgres.IsLocked(err) {
			return nil, Fail(CodeLocked, err.Error(), "wait for the other apply to finish")
		}
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	return sess, nil
}

func (p *Project) execute(ctx context.Context, t *postgres.Target, sess *postgres.Session, d *Desired, pr *PlanResult, command string) error {
	rec := postgres.Record{Hashes: d.Hashes, Version: d.Version, Snapshot: d.Snapshot, Actor: p.author(), Command: command,
		From: pr.Current.Snapshot, PlanSQL: pr.SQL, Changeset: map[string]string{}, Managed: postgres.ManagedBy(d.Loaded.Schema)}
	rec.Custom, rec.Timeout, rec.Operation = pr.customs, gateTimeout, pr.operation
	stored, _, _ := t.Read(ctx)
	for id := range stored {
		if d.Hashes[id] == "" {
			rec.Removed = append(rec.Removed, id)
		}
	}
	slices.Sort(rec.Removed)
	for id, h := range d.Hashes {
		if c := changeset.Producer(d.Loaded.Changesets, id, h); c != nil {
			rec.Changeset[id] = c.Slug
		}
	}
	declared := func(id string) bool { _, ok := stored[id]; return ok || d.Loaded.Schema.Nodes[id] != nil }
	if pr.override != nil {
		err := sess.ExecuteOverride(ctx, *pr.override, rec)
		var mismatch model.Errors
		if errors.As(err, &mismatch) {
			if pr.operation != nil {
				return operationErrors(pr.overrideFrom, mismatch)
			}
			return ownErrors(pr.overrideFrom, mismatch)
		}
		return err
	}
	if len(pr.jobs) > 0 {
		return pr.runExpand(ctx, sess, rec, declared)
	}
	return sess.Execute(ctx, pr.Plan, rec, postgres.ExecuteOptions{Declared: declared})
}
