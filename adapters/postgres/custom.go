package postgres

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/hclfile"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Codes for custom nodes.
const (
	CodeCustom      = "CUSTOM_INVALID"
	CodeCustomCheck = "CUSTOM_CHECK_FAILED"
)

var customName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type customFile struct {
	Custom []struct {
		Name    string   `hcl:"name,label"`
		Feature string   `hcl:"feature,optional"`
		Uses    []string `hcl:"uses,optional"`
		Apply   string   `hcl:"apply"`
		Check   string   `hcl:"check"`
		Remove  string   `hcl:"remove,optional"`
	} `hcl:"custom,block"`
}

// ParseCustom reads the custom nodes of one .custom file.
func ParseCustom(file string, src []byte) ([]*model.Node, model.Errors) {
	var f customFile
	if err := hclfile.Decode(file, src, &f); err != nil {
		return nil, model.Errors{{Code: model.CodeSyntax, Pos: model.Pos{File: file}, Msg: err.Error(),
			Fix: `write custom "<name>" { apply = "..." check = "..." } blocks`}}
	}
	var out []*model.Node
	var errs model.Errors
	for _, c := range f.Custom {
		pos := model.Pos{File: file}
		if i := strings.Index(string(src), `custom "`+c.Name+`"`); i >= 0 {
			pos.Line = strings.Count(string(src[:i]), "\n") + 1
		}
		id := model.ID(model.KindCustom, "", c.Name, "")
		bad := func(msg, fix string) {
			errs = append(errs, &model.Error{Code: CodeCustom, Node: id, Pos: pos, Msg: msg, Fix: fix})
		}
		if !customName.MatchString(c.Name) {
			bad("the name must use letters, digits, _ or -", "rename the block")
			continue
		}
		n := &model.Node{ID: id, Kind: model.KindCustom, Name: c.Name, Pos: pos, Feature: c.Feature, Custom: &model.Custom{}}
		for _, u := range c.Uses {
			if _, ok := model.ParseID(u); !ok {
				bad("uses "+u+" is not a node ID", "write node IDs like table:public.account")
				continue
			}
			n.Uses = append(n.Uses, u)
		}
		statements := func(attr, src string) []string {
			s, err := Statements(src)
			if err != nil {
				bad(attr+": "+err.Error(), "fix "+attr+" in "+pos.String())
			}
			return s
		}
		n.Custom.Apply = statements("apply", c.Apply)
		if c.Remove != "" {
			n.Custom.Remove = statements("remove", c.Remove)
		}
		if check := statements("check", c.Check); len(check) > 1 {
			bad("check must be one query", "keep one SELECT in check")
		} else if len(check) == 1 {
			n.Custom.Check = check[0]
		}
		out = append(out, n)
	}
	return out, errs
}

// FormatCustom renders one custom node as a .custom file.
func FormatCustom(n *model.Node) string {
	var w hclfile.Writer
	w.Open("custom " + hclfile.Quote(n.Name))
	if n.Feature != "" {
		w.Line("feature = " + hclfile.Quote(n.Feature))
	}
	if len(n.Uses) > 0 {
		w.Line("uses = " + hclfile.List(n.Uses))
	}
	text := func(name string, statements []string) {
		if len(statements) == 0 {
			return
		}
		w.Line(name + " = " + hclfile.SQL(strings.Join(statements, ";\n")))
	}
	text("apply", n.Custom.Apply)
	text("check", []string{n.Custom.Check})
	text("remove", n.Custom.Remove)
	w.Close()
	return w.String()
}

func checkCustoms(s *model.Schema) model.Errors {
	var errs model.Errors
	for _, id := range sortedKeys(s.Nodes) {
		n := s.Nodes[id]
		for _, u := range n.Uses {
			switch {
			case n.Custom == nil && strings.HasPrefix(u, "custom:"):
				errs = append(errs, &model.Error{Code: CodeCustom, Node: id, Pos: n.Pos,
					Msg: "only a custom node can use " + u + ", which is applied after the schema objects", Fix: "remove it from @rizome:uses"})
			case n.Custom != nil && s.Nodes[u] != nil && s.Nodes[u].Online:
				errs = append(errs, &model.Error{Code: CodeCustom, Node: id, Pos: n.Pos,
					Msg: "a custom node cannot use " + u + ", which is built outside the transaction", Fix: "remove @rizome:online or the uses entry"})
			}
		}
	}
	return errs
}

// CustomGraphNode is the hashed form of a custom node: its SQL as written.
func CustomGraphNode(n *model.Node) *graph.Node {
	return &graph.Node{ID: n.ID, Kind: model.KindCustom,
		Def:   mustJSON(map[string]any{"apply": n.Custom.Apply, "check": n.Custom.Check, "remove": n.Custom.Remove}),
		Iface: mustJSON(map[string]any{"apply": n.Custom.Apply})}
}

// CustomRecord is what a target keeps of a custom node: enough to check and
// remove it after its file changed or is gone.
type CustomRecord struct {
	Apply  []string          `json:"apply"`
	Check  string            `json:"check"`
	Remove []string          `json:"remove,omitempty"`
	Inputs map[string]string `json:"inputs,omitempty"` // used node -> interface hash
}

var absent = map[string]bool{"42P01": true, "42703": true, "42883": true, "42704": true, "3F000": true}

// ReadOnly runs query inside tx in a read-only subtransaction with a
// statement timeout, and rolls the subtransaction back. The extended
// protocol keeps the query to one statement.
func ReadOnly(ctx context.Context, tx *sql.Tx, timeout, query string) ([]string, error) {
	for _, q := range []string{"SAVEPOINT rizome_read", "SET LOCAL transaction_read_only = on", "SET LOCAL statement_timeout = '" + timeout + "'",
		"SET LOCAL search_path TO DEFAULT", "SET LOCAL timezone = 'UTC'"} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return nil, err
		}
	}
	out, err := textRows(ctx, tx, query)
	if _, rerr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT rizome_read; RELEASE SAVEPOINT rizome_read"); err == nil {
		err = rerr
	}
	return out, err
}

func textRows(ctx context.Context, tx *sql.Tx, query string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, pgx.QueryExecModeDescribeExec)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s.String)
	}
	return out, rows.Err()
}

// CustomState runs a check query: the live hash of what it returns, or "-"
// when it returns no row or names something that does not exist.
func CustomState(ctx context.Context, tx *sql.Tx, timeout, id, check string) (string, error) {
	rows, err := ReadOnly(ctx, tx, timeout, "SELECT to_jsonb(q)::text FROM (\n"+check+"\n) AS q ORDER BY 1")
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &pe) && absent[pe.Code]:
		return "-", nil
	case err != nil:
		return "", err
	case len(rows) == 0:
		return "-", nil
	}
	return graph.LiveHash(customLive(id, rows)), nil
}

func customLive(id string, rows []string) *graph.Node {
	return &graph.Node{ID: id, Kind: model.KindCustom, Def: []byte(strings.Join(rows, "\n"))}
}

// CustomState runs a check query on the target, read-only.
func (t *Target) CustomState(ctx context.Context, timeout, id, check string) (string, error) {
	tx, err := t.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	return CustomState(ctx, tx, timeout, id, check)
}

func addCustoms(ctx context.Context, tx *sql.Tx, cat *Catalog, rec Record) error {
	for _, id := range sortedKeys(rec.Custom) {
		rows, err := ReadOnly(ctx, tx, rec.Timeout, "SELECT to_jsonb(q)::text FROM (\n"+rec.Custom[id].Check+"\n) AS q ORDER BY 1")
		msg := "the check query returns no row after the apply"
		if err != nil {
			msg = "the check query fails after the apply: " + err.Error()
		}
		if err != nil || len(rows) == 0 {
			return model.Errors{{Code: CodeCustomCheck, Node: id, Msg: msg,
				Fix: "fix apply or check so the check returns a row once the object exists; the transaction rolled back"}}
		}
		cat.Graph.Add(customLive(id, rows))
	}
	return nil
}
