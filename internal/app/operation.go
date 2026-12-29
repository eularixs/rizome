package app

import (
	"strings"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/changeset"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/core/state"
)

// CodeOperationBlocked is an operation that must run first but cannot in this apply.
const CodeOperationBlocked = "OPERATION_BLOCKED"

// Operation statuses of a plan.
const (
	OperationRun       = "run"
	OperationDone      = "already_run"
	OperationNotNeeded = "not_needed"
	OperationBlocked   = "blocked"
)

// OperationUse says what a plan does with a changeset's operation.
type OperationUse struct {
	Changeset string `json:"changeset"`
	Name      string `json:"name"`
	Node      string `json:"node"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

// operationError checks the generated anchor and the hand-written SQL.
func operationError(c *changeset.Changeset) model.Errors {
	o := c.Operation
	bad := func(msg, fix string) model.Errors {
		return model.Errors{{Code: postgres.CodeOperation, Node: o.Node, Pos: model.Pos{File: c.File}, Msg: "operation " + o.Name + ": " + msg, Fix: fix}}
	}
	n := c.Node(o.Node)
	switch {
	case n == nil:
		return bad("its node is not changed by the changeset", "name one of the changeset's nodes in node, then rizome change --update")
	case o.From != n.Base || o.To != n.New:
		return bad("from and to do not match the node block", "rizome change --update")
	case n.Base == "-":
		return bad("its node does not exist before the change, so there is nothing to convert", "name a node that already exists, or use an override block")
	}
	if _, err := postgres.Statements(o.SQL); err != nil {
		return bad("sql "+err.Error(), "fix sql in "+c.File)
	}
	if v, err := postgres.Statements(o.Verify); err != nil || len(v) != 1 {
		return bad("verify must be one query", "write one SELECT that returns true")
	}
	return nil
}

type operationFacts struct {
	changes []graph.Change
	stored  map[string]state.NodeState
	done    map[string]time.Time
	live    *postgres.Catalog
	exists  map[string]bool
	force   bool
	db      string
}

// chooseOperation picks the operation this apply runs, and blocks the apply
// when one is needed but cannot run.
func chooseOperation(d *Desired, f operationFacts) (*changeset.Changeset, []OperationUse, model.Errors) {
	all := d.Loaded.Changesets
	var chosen *changeset.Changeset
	var uses []OperationUse
	var errs model.Errors
	for _, c := range all {
		o := c.Operation
		if o == nil || c.Node(o.Node) == nil {
			continue
		}
		have, want := "-", d.Hashes[o.Node]
		if s, ok := f.stored[o.Node]; ok {
			have = s.Hash
		}
		if want == "" {
			want = "-"
		}
		if have == want || (want != o.To && !changeset.Reaches(all, o.Node, o.To, want)) {
			continue
		}
		u := OperationUse{Changeset: c.Slug, Name: o.Name, Node: o.Node}
		live := f.live.Graph.Nodes[o.Node]
		at, ran := f.done[c.Slug+"/"+o.Name]
		switch {
		case ran:
			u.Status, u.Reason = OperationDone, "it ran on this database at "+at.UTC().Format(time.RFC3339)+"; it never runs twice"
		case have == "-":
			switch n := d.Loaded.Tree.Nodes[o.Node]; {
			case live == nil && !f.exists[o.Node]:
				u.Status, u.Reason = OperationNotNeeded, "the node does not exist on this database"
			case live != nil && n != nil && string(live.Def) == string(n.Def):
				u.Status, u.Reason = OperationNotNeeded, "the node already matches the desired definition"
			default:
				u.Status, u.Reason = OperationBlocked, "the node exists there but is not recorded"
			}
		case have != o.From && (have == o.To || changeset.Reaches(all, o.Node, o.To, have)):
			continue
		case f.force:
			u.Status, u.Reason = OperationNotNeeded, "force always uses the generated plan"
		case have != o.From:
			u.Status, u.Reason = OperationBlocked, "the node is at "+have+", the operation starts from "+o.From
		case want != o.To:
			u.Status, u.Reason = OperationBlocked, "the node would pass "+o.To+" and become "+want
		case chosen != nil:
			u.Status, u.Reason = OperationBlocked, "the operation of "+chosen.Slug+" runs in this apply"
		default:
			if why := uncovered(c, f.changes); why != "" {
				u.Status, u.Reason = OperationBlocked, why
				break
			}
			if e := operationError(c); e != nil {
				errs = append(errs, e...)
				continue
			}
			u.Status, chosen = OperationRun, c
		}
		uses = append(uses, u)
		if u.Status == OperationBlocked {
			errs = append(errs, &model.Error{Code: CodeOperationBlocked, Node: o.Node, Pos: model.Pos{File: c.File},
				Msg: "operation " + o.Name + " of " + c.Slug + " has not run on this database and cannot run in this apply: " + u.Reason,
				Fix: "first apply a ref or version that ends at " + c.Slug + ": rizome apply --db " + f.db + " --to <ref>"})
		}
	}
	return chosen, uses, errs
}

func uncovered(c *changeset.Changeset, changes []graph.Change) string {
	for _, ch := range changes {
		if n := c.Node(ch.ID); n == nil || n.Base != ch.Base || n.New != ch.New || ch.Op == "adopted" {
			return "other changes are pending: " + ch.ID
		}
	}
	return ""
}

func operationPlan(c *changeset.Changeset, statements []string) *postgres.Plan {
	p := &postgres.Plan{Steps: []postgres.Step{{Statements: statements, Hazards: []string{hazardHandWrittenSQL}}},
		Cost: "one-time operation · 1 transaction"}
	addHazards(p, []postgres.Hazard{operationHazard(c)})
	return p
}

func operationHazard(c *changeset.Changeset) postgres.Hazard {
	return handHazard("rizome compares only the schema and the verify query, so data the operation " + c.Operation.Name + " of " + c.Slug +
		" changes or deletes is not checked")
}

func operationErrors(c *changeset.Changeset, errs model.Errors) model.Errors {
	for _, e := range errs {
		switch e.Code {
		case postgres.CodeOverride:
			e.Code, e.Msg = postgres.CodeOperation, strings.ReplaceAll(e.Msg, "override", "operation")
		case postgres.CodeVerify:
		default:
			continue
		}
		e.Pos = model.Pos{File: c.File}
		e.Fix = "fix the operation block in " + c.File + " until rizome verify passes; nothing was changed"
	}
	return errs
}
