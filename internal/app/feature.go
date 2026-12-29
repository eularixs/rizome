package app

import (
	"context"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

// CodeUnknownFeature is a feature label no node has.
const CodeUnknownFeature = "UNKNOWN_FEATURE"

// FeatureNode is one node carrying a feature label.
type FeatureNode struct {
	Node string     `json:"node"`
	Kind model.Kind `json:"kind"`
	File string     `json:"file"`
}

// FeatureResult is rizome feature.
type FeatureResult struct {
	Feature string        `json:"feature"`
	Nodes   []FeatureNode `json:"nodes"`
}

// Feature lists the nodes whose effective feature label is label.
func (p *Project) Feature(ctx context.Context, label string) (*FeatureResult, model.Errors) {
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		return nil, errs
	}
	r := &FeatureResult{Feature: label}
	known := map[string]bool{}
	for id, n := range l.Tree.Nodes {
		if n.Feature == "" {
			continue
		}
		known[n.Feature] = true
		if n.Feature == label {
			r.Nodes = append(r.Nodes, FeatureNode{Node: id, Kind: n.Kind, File: n.Pos.File})
		}
	}
	if len(r.Nodes) == 0 {
		fix := "add -- @rizome:feature " + label + " above a CREATE statement"
		if len(known) > 0 {
			fix = "use one of: " + strings.Join(slices.Sorted(mapKeys(known)), ", ")
		}
		return nil, Fail(CodeUnknownFeature, "no node has feature "+label, fix)
	}
	slices.SortFunc(r.Nodes, func(a, b FeatureNode) int { return strings.Compare(a.Node, b.Node) })
	return r, nil
}
