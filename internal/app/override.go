package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/changeset"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
)

const hazardHandWrittenSQL = "HAND_WRITTEN_SQL"

// OverrideUse says whether a changeset's override block replaces the generated plan.
type OverrideUse struct {
	Changeset string `json:"changeset"`
	Used      bool   `json:"used"`
	Reason    string `json:"reason,omitempty"`
}

// chooseOverride picks the changeset whose override covers exactly what is
// pending, and explains every other override that touches a pending node.
func chooseOverride(all []*changeset.Changeset, changes []graph.Change, force bool) (*changeset.Changeset, []OverrideUse) {
	var chosen *changeset.Changeset
	var uses []OverrideUse
	for _, c := range all {
		if c.Override == nil || !slices.ContainsFunc(changes, func(ch graph.Change) bool {
			n := c.Node(ch.ID)
			return n != nil && n.New == ch.New
		}) {
			continue
		}
		u := OverrideUse{Changeset: c.Slug, Reason: overrideMismatch(c, changes)}
		switch {
		case force:
			u.Reason = "force always uses the generated plan"
		case u.Reason == "" && chosen != nil:
			u.Reason = "the override of " + chosen.Slug + " is used"
		case u.Reason == "":
			chosen, u.Used = c, true
		}
		uses = append(uses, u)
	}
	return chosen, uses
}

func overrideMismatch(c *changeset.Changeset, changes []graph.Change) string {
	pending := map[string]graph.Change{}
	for _, ch := range changes {
		pending[ch.ID] = ch
	}
	for _, n := range c.Nodes {
		ch, ok := pending[n.ID]
		switch {
		case !ok:
			return n.ID + " of the changeset is not pending on the target"
		case ch.Base != n.Base:
			return "the target is not at the base: " + n.ID + " is at " + ch.Base + ", the changeset starts from " + n.Base
		case ch.New != n.New:
			return n.ID + " would become " + ch.New + ", the changeset ends at " + n.New
		case ch.Op == "adopted":
			return "the target is not at the base: " + n.ID + " already exists there"
		}
	}
	for _, ch := range changes {
		if c.Node(ch.ID) == nil {
			return "other changes are pending: " + ch.ID
		}
	}
	return ""
}

func overrideErrors(c *changeset.Changeset, errs model.Errors) model.Errors {
	for _, e := range errs {
		e.Pos = model.Pos{File: c.File}
		e.Fix = "fix the override block in " + c.File + " until rizome verify passes; nothing was changed"
	}
	return errs
}

func overrideError(c *changeset.Changeset, msg string) model.Errors {
	return overrideErrors(c, model.Errors{{Code: postgres.CodeOverride, Msg: msg}})
}

func (p *Project) useOverride(ctx context.Context, r *PlanResult, c *changeset.Changeset, want *postgres.TempDB, o postgres.OverrideRun) model.Errors {
	statements, err := postgres.OverrideStatements(c.Override.SQL)
	if err != nil {
		r.Errors = append(r.Errors, overrideError(c, "override "+err.Error())...)
		return nil
	}
	o.Statements = statements
	if o.Want, err = postgres.ReadTarget(ctx, want.DB, o.Declared, o.Managed); err != nil {
		return scratchErr(err)
	}
	hazard := postgres.Hazard{Type: hazardHandWrittenSQL,
		Message: "rizome compares only the schema, so data the override of " + c.Slug + " changes or deletes is not checked"}
	r.Plan = &postgres.Plan{Steps: []postgres.Step{{Statements: statements, Hazards: []string{hazard.Type}}},
		Hazards: append(slices.Clip(r.Plan.Hazards), hazard), Cost: r.Plan.Cost}
	r.SQL, r.override, r.overrideFrom = r.Plan.SQL(), &o, c
	return nil
}

func (p *Project) verifyOverrides(ctx context.Context, b *Branch) ([]string, model.Errors, model.Errors) {
	var verified []string
	var found model.Errors
	for _, c := range b.Own {
		if c.Override == nil {
			continue
		}
		var uncovered string
		for _, ch := range b.Changes {
			if c.Node(ch.ID) == nil {
				uncovered = ch.ID
				break
			}
		}
		if uncovered != "" {
			found = append(found, overrideError(c, "an override must record every node the branch changes; "+uncovered+" is not in it")...)
			continue
		}
		errs, failed := p.verifyOverride(ctx, b, c)
		if len(failed) > 0 {
			return nil, nil, failed
		}
		if len(errs) == 0 {
			verified = append(verified, c.Slug)
		}
		found = append(found, errs...)
	}
	return verified, found, nil
}

func (p *Project) verifyOverride(ctx context.Context, b *Branch, c *changeset.Changeset) (model.Errors, model.Errors) {
	statements, err := postgres.OverrideStatements(c.Override.SQL)
	if err != nil {
		return overrideError(c, "override "+err.Error()), nil
	}
	major := p.Cfg.Major()
	want, errs := p.Build(ctx, major, b.Cur.Schema, nil)
	if len(errs) > 0 {
		return nil, errs
	}
	defer want.Drop()
	base, errs := p.Build(ctx, major, b.Base.Schema, nil)
	if len(errs) > 0 {
		return nil, errs
	}
	defer base.Drop()
	o := postgres.OverrideRun{Statements: statements, Declared: Declared(b.Base.Schema, b.Cur.Schema),
		Recorded: func(id string) bool { return b.Base.Tree.Nodes[id] != nil }}
	if o.Want, err = postgres.ReadCatalog(ctx, want.DB, o.Declared); err != nil {
		return nil, scratchErr(err)
	}
	tx, err := base.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, scratchErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	found, err := postgres.RunOverride(ctx, tx, o)
	if err != nil {
		return overrideError(c, fmt.Sprintf("override fails on a scratch copy of the base: %v", err)), nil
	}
	return overrideErrors(c, found), nil
}
