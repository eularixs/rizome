package app

import (
	"context"
	"slices"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/core/profile"
	"github.com/eularixs/rizome/internal/core/state"
)

// Matrix cells.
const (
	CellSame        = "same"
	CellDiffers     = "differs"
	CellMissing     = "missing"
	CellUnreachable = "unreachable"
)

var matrixTimeout = 10 * time.Second

// MatrixNode is one row: a node and its cell per target.
type MatrixNode struct {
	Node  string            `json:"node"`
	Cells map[string]string `json:"cells"`
}

// MatrixResult is rizome matrix.
type MatrixResult struct {
	Profile  string       `json:"profile,omitempty"`
	Targets  []string     `json:"targets"`
	Nodes    []MatrixNode `json:"nodes"`
	Warnings model.Errors `json:"-"`
}

// Matrix compares the working tree's node hashes with what each target records.
func (p *Project) Matrix(ctx context.Context, prof string) (*MatrixResult, model.Errors) {
	if len(p.Cfg.Targets) == 0 {
		return nil, Fail(CodeNoTarget, "rizome.hcl has no target", `add a target block to rizome.hcl`)
	}
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	var keep func(string) bool
	if prof != "" {
		res, errs := profile.Resolve(prof, l.Profiles, l.Tree)
		if len(errs) > 0 {
			return nil, errs
		}
		keep = res.Ships
	}
	r := &MatrixResult{Profile: prof, Targets: []string{}, Nodes: []MatrixNode{}}
	for _, id := range slices.Sorted(mapKeys(l.Tree.Nodes)) {
		if keep == nil || keep(id) {
			r.Nodes = append(r.Nodes, MatrixNode{Node: id, Cells: map[string]string{}})
		}
	}
	for _, t := range p.Cfg.Targets {
		r.Targets = append(r.Targets, t.Name)
		stored, ok := recordedNodes(ctx, t.URL)
		if !ok {
			r.Warnings = append(r.Warnings, &model.Error{Code: CodeTargetDown, Msg: "target " + t.Name + " cannot be reached",
				Fix: "check its URL and that the database is up"})
		}
		for _, n := range r.Nodes {
			got, found := stored[n.Node]
			switch {
			case !ok:
				n.Cells[t.Name] = CellUnreachable
			case !found:
				n.Cells[t.Name] = CellMissing
			case got.Hash == l.Tree.Nodes[n.Node].Hash:
				n.Cells[t.Name] = CellSame
			default:
				n.Cells[t.Name] = CellDiffers
			}
		}
	}
	return r, nil
}

func recordedNodes(ctx context.Context, url string) (map[string]state.NodeState, bool) {
	if url == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, matrixTimeout)
	defer cancel()
	t, err := postgres.OpenTarget(ctx, url)
	if err != nil {
		return nil, false
	}
	defer t.Close()
	stored, _, err := t.Read(ctx)
	return stored, err == nil
}
