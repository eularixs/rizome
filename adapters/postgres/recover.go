package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/state"
)

// Interrupted lists what an apply that died left of the indexes its plan was
// building CONCURRENTLY: invalid ones, which it removes from cat, and ones it
// never recorded.
func (t *Target) Interrupted(ctx context.Context, cat *Catalog, stored map[string]state.NodeState) (invalid []string, unrecorded map[string]bool, err error) {
	unrecorded = map[string]bool{}
	var exists bool
	if err := t.DB.QueryRowContext(ctx, `SELECT to_regclass('`+StateSchema+`.audit') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return nil, unrecorded, err
	}
	var plan string
	var raw []byte
	err = t.DB.QueryRowContext(ctx, `SELECT coalesce(plan, ''), coalesce(nodes, '{}') FROM `+StateSchema+`.audit
		WHERE result = 'applied' ORDER BY id DESC LIMIT 1`).Scan(&plan, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, unrecorded, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var hashes map[string]string
	if err := json.Unmarshal(raw, &hashes); err != nil {
		return nil, nil, err
	}
	for _, id := range concurrentIndexes(plan) {
		if ix := cat.Indexes[id]; ix != nil && !ix.Valid {
			invalid = append(invalid, id)
			delete(cat.Indexes, id)
			delete(cat.Graph.Nodes, id)
		} else if stored[id].Hash != hashes[id] {
			unrecorded[id] = true
		}
	}
	slices.Sort(invalid)
	return invalid, unrecorded, nil
}

func concurrentIndexes(plan string) []string {
	toks, lexErr := lex(plan)
	if lexErr != nil {
		return nil
	}
	var out []string
	for _, st := range splitStatements(toks) {
		st = slices.DeleteFunc(st, func(t token) bool { return t.kind == tComment })
		if len(st) == 0 {
			continue
		}
		if m := createIndexRe.FindStringSubmatch(plan[st[0].start:st[len(st)-1].end]); m != nil && m[2] != "" {
			out = append(out, indexID(m[4], m[6]))
		}
	}
	return out
}

// DropInvalid puts, in front of the plan, the removal of invalid indexes.
func (p *Plan) DropInvalid(ids []string) {
	var steps []Step
	for _, id := range ids {
		schema, name, _ := strings.Cut(strings.TrimPrefix(id, "index:"), ".")
		steps = append(steps, Step{Online: true, Before: true, Statements: []string{dropInvalidIndex + qname(schema, name)}})
	}
	if len(steps) == 0 {
		return
	}
	p.Steps = append(steps, p.Steps...)
	p.Recost()
}

const dropInvalidIndex = "DROP INDEX CONCURRENTLY IF EXISTS "
