package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
	"github.com/jackc/pgx/v5"
)

// CodeOverride is an override block that cannot run or ends in another state.
const CodeOverride = "OVERRIDE_INVALID"

// OverrideStatements splits hand-written SQL into single statements and
// refuses what cannot be part of one transaction.
func OverrideStatements(src string) ([]string, error) {
	toks, le := lex(src)
	if le != nil {
		return nil, le
	}
	var out []string
	for _, raw := range splitStatements(toks) {
		var words []token
		for _, t := range raw {
			if t.kind != tComment {
				words = append(words, t)
			}
		}
		if len(words) == 0 {
			continue
		}
		head, next := words[0], token{}
		if len(words) > 1 {
			next = words[1]
		}
		switch {
		case head.is("begin") || head.is("start") || head.is("commit") || head.is("end") || head.is("rollback") || head.is("abort") ||
			head.is("savepoint") || head.is("release") || (head.is("prepare") && next.is("transaction")) ||
			(head.is("set") && (next.is("transaction") || next.is("session") && len(words) > 2 && words[2].is("characteristics"))):
			return nil, fmt.Errorf("line %d: transaction control (%s) is not allowed; the override runs in one transaction", head.line, strings.ToUpper(head.val))
		case slices.ContainsFunc(words, func(t token) bool { return t.is("concurrently") }):
			return nil, fmt.Errorf("line %d: CONCURRENTLY is not allowed; the override runs in one transaction", head.line)
		}
		out = append(out, src[words[0].start:words[len(words)-1].end])
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("it has no statements")
	}
	return out, nil
}

// OverrideRun is what RunOverride needs to know about the database.
type OverrideRun struct {
	Statements []string
	Declared   Declared
	Managed    Managed
	Recorded   func(id string) bool // nodes rizome manages before the run
	Want       *Catalog             // the desired schema, read with Managed
}

// RunOverride runs the statements in tx, one by one, and reports how the
// result differs from the desired schema. The caller commits or rolls back.
func RunOverride(ctx context.Context, tx *sql.Tx, o OverrideRun) (model.Errors, error) {
	before, err := ReadCatalogTx(ctx, tx, o.Declared, o.Managed)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path TO DEFAULT"); err != nil {
		return nil, err
	}
	for _, q := range o.Statements {
		rows, err := tx.QueryContext(ctx, q, pgx.QueryExecModeExec)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			_ = rows.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", firstLine(q), err)
		}
	}
	after, err := ReadCatalogTx(ctx, tx, o.Declared, o.Managed)
	if err != nil {
		return nil, err
	}
	return endState(before, after, o.Want, o.Recorded), nil
}

func endState(before, after, want *Catalog, recorded func(string) bool) model.Errors {
	ids := map[string]bool{}
	for _, c := range []*Catalog{before, after, want} {
		for id := range c.Graph.Nodes {
			ids[id] = true
		}
	}
	def := func(c *Catalog, id string) string {
		if n := c.Graph.Nodes[id]; n != nil {
			return string(n.Def)
		}
		return ""
	}
	var errs model.Errors
	for _, id := range sortedSet(ids) {
		var msg string
		switch {
		case want.Graph.Nodes[id] != nil:
			if after.Graph.Nodes[id] == nil || def(after, id) != def(want, id) {
				msg = "after the override, the node does not match the desired schema"
			}
		case recorded(id):
			if after.Graph.Nodes[id] != nil {
				msg = "after the override, the node still exists"
			}
		case def(after, id) != def(before, id):
			msg = "the override creates, changes or removes an object that is not in the desired schema"
		}
		if msg != "" {
			errs = append(errs, &model.Error{Code: CodeOverride, Node: id, Msg: msg})
		}
	}
	return errs
}

// ExecuteOverride runs an override on the locked session in one
// transaction, and records the state only when the end state matches.
func (s *Session) ExecuteOverride(ctx context.Context, o OverrideRun, rec Record) error {
	if _, err := s.Conn.ExecContext(ctx, stateDDL); err != nil {
		return fmt.Errorf("create %s: %w", StateSchema, err)
	}
	const kept = "nothing was changed: the transaction rolled back"
	tx, err := s.Conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	errs, err := RunOverride(ctx, tx, o)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, kept)
	}
	if len(errs) > 0 {
		return errs
	}
	cat, err := ReadCatalogTx(ctx, tx, o.Declared, rec.Managed)
	if err != nil {
		return err
	}
	if err := writeState(ctx, tx, cat, rec, nil); err != nil {
		return err
	}
	return tx.Commit()
}
