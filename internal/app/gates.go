package app

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// CodeGate is a failed @rizome:assert data gate.
const CodeGate = "GATE_FAILED"

var gateTimeout = "30s"

// Gate is one @rizome:assert of a changed node.
type Gate struct {
	Node    string `json:"node"`
	SQL     string `json:"sql"`
	Message string `json:"message"`
}

func changedGates(t *graph.Tree, changes []graph.Change) []Gate {
	var out []Gate
	for _, ch := range changes {
		if n := t.Nodes[ch.ID]; n != nil {
			for _, g := range n.Gates {
				out = append(out, Gate{Node: ch.ID, SQL: g.SQL, Message: g.Message})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Gate) int { return strings.Compare(a.Node, b.Node) })
	return out
}

func runGates(ctx context.Context, db *sql.DB, t *graph.Tree, changes []graph.Change, live *postgres.Catalog) ([]RequirementResult, model.Errors) {
	var created []graph.Change
	for _, ch := range changes {
		if ch.Op != "created" && ch.Op != "changed" {
			continue
		}
		if n := t.Nodes[ch.ID]; n != nil {
			if rel := gateRelation(ch.ID, n); rel == "" || live.Graph.Nodes[rel] != nil {
				created = append(created, ch)
			}
		}
	}
	var results []RequirementResult
	var failed model.Errors
	for _, g := range changedGates(t, created) {
		ok, err := gatePasses(ctx, db, g.SQL)
		results = append(results, RequirementResult{Node: g.Node, SQL: g.SQL, Message: g.Message, OK: ok})
		if ok {
			continue
		}
		msg := g.Message
		if err != nil {
			msg += " (" + serverMessage(err).Error() + ")"
		}
		failed = append(failed, &model.Error{Code: CodeGate, Node: g.Node, Pos: t.Nodes[g.Node].Pos,
			Msg: msg, Fix: "fix the data on the target so the query returns true; nothing was changed"})
	}
	return results, failed
}

func gateRelation(id string, n *graph.TreeNode) string {
	switch {
	case n.Kind == model.KindTable:
		return id
	case strings.HasPrefix(n.Parent, "table:"):
		return n.Parent
	case n.Kind == model.KindIndex:
		for _, u := range n.Uses {
			if strings.HasPrefix(u, "table:") || strings.HasPrefix(u, "matview:") {
				return u
			}
		}
	}
	return ""
}

func requirementMet(ctx context.Context, db *sql.DB, query string) (bool, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '"+gateTimeout+"'"); err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, query, pgx.QueryExecModeDescribeExec)
	if err != nil {
		return false, serverMessage(err)
	}
	defer func() { _ = rows.Close() }()
	return rows.Next(), serverMessage(rows.Err())
}

func serverMessage(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return errors.New(pg.Message)
	}
	return err
}

func gatePasses(ctx context.Context, db *sql.DB, query string) (bool, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '"+gateTimeout+"'"); err != nil {
		return false, err
	}
	wrapped := "SELECT (\n" + strings.TrimSuffix(strings.TrimSpace(query), ";") + "\n)"
	var v any
	if err := tx.QueryRowContext(ctx, wrapped, pgx.QueryExecModeDescribeExec).Scan(&v); err != nil {
		return false, err
	}
	ok, _ := v.(bool)
	return ok, nil
}
