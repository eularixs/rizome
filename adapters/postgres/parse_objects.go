package postgres

import (
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

func (p *parser) named(c *cursor, k model.Kind, what string) *model.Node {
	c.accept("if", "not", "exists")
	s, n, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), what+" name")
		return nil
	}
	return &model.Node{ID: model.ID(k, s, n, ""), Kind: k, Schema: s, Name: n}
}

func (p *parser) enum(c *cursor) *model.Node {
	n := p.named(c, model.KindEnum, "type")
	if n == nil {
		return nil
	}
	if !c.accept("as", "enum") {
		p.fail(c.peek(), model.CodeUnsupportedStmt, n.ID, "only CREATE TYPE ... AS ENUM is supported in this release",
			"remove it, or keep it outside schema/")
		return nil
	}
	return n
}

func (p *parser) sequence(c *cursor) *model.Node {
	n := p.named(c, model.KindSequence, "sequence")
	if n == nil {
		return nil
	}
	for c.i < len(c.toks) {
		if t := c.next(); t.is("owned") && c.accept("by") && !c.peek().is("none") {
			p.fail(t, model.CodeUnsupportedStmt, n.ID, "CREATE SEQUENCE ... OWNED BY is not supported",
				"declare the column as serial or bigserial instead; it creates and owns its sequence")
			return nil
		}
	}
	return n
}

func (p *parser) matview(c *cursor) *model.Node {
	if !c.accept("view") {
		p.expected(c.peek(), "VIEW")
		return nil
	}
	n := p.named(c, model.KindMatview, "materialized view")
	if n == nil {
		return nil
	}
	last := len(c.toks) - 3
	if last >= 0 && c.toks[last].is("with") && c.toks[last+1].is("no") && c.toks[last+2].is("data") {
		p.fail(c.toks[last], model.CodeUnsupportedStmt, n.ID, "WITH NO DATA leaves the materialized view unreadable",
			"remove WITH NO DATA")
		return nil
	}
	return n
}

func (p *parser) policy(c *cursor) *model.Node {
	name, ok := c.name()
	if !ok || !c.accept("on") {
		p.expected(c.peek(), "policy name and ON")
		return nil
	}
	s, t, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), "table name")
		return nil
	}
	n := &model.Node{ID: model.ID(model.KindPolicy, s, t, name), Kind: model.KindPolicy,
		Schema: s, Name: t, Sub: name, Parent: model.ID(model.KindTable, s, t, "")}
	for c.i < len(c.toks) && !c.peek().is("using") && !c.peek().is("with") {
		if !c.next().is("to") {
			continue
		}
		roles, ok := p.roles(c)
		if !ok {
			return nil
		}
		n.Roles = roles
	}
	return n
}

func (p *parser) roles(c *cursor) ([]string, bool) {
	var out []string
	for {
		t := c.next()
		switch {
		case t.is("public"):
		case t.is("current_user") || t.is("session_user") || t.is("current_role"):
			p.fail(t, model.CodeUnsupportedStmt, "", strings.ToUpper(t.val)+" differs per database", "name the role")
			return nil, false
		case t.kind == tIdent || t.kind == tQuoted:
			out = append(out, t.val)
		default:
			p.expected(t, "role name")
			return nil, false
		}
		if !c.punct(",") {
			return out, true
		}
	}
}

func (p *parser) rls(toks []token) *model.Grant {
	c := &cursor{toks: toks, i: 2}
	s, t, ok := c.qualified()
	if !ok {
		return nil
	}
	var what string
	switch {
	case c.accept("enable"):
		what = rlsEnable
	case c.accept("force"):
		what = rlsForce
	}
	if what == "" || !c.accept("row", "level", "security") || c.i != len(c.toks) {
		return nil
	}
	return &model.Grant{Targets: []string{model.ID(model.KindTable, s, t, "")}, RLS: what}
}

func (p *parser) routine(c *cursor, k model.Kind) *model.Node {
	id, ok := p.funcSig(c)
	if !ok {
		return nil
	}
	s := strings.TrimPrefix(id, "function:")
	schema, rest, _ := strings.Cut(s, ".")
	return &model.Node{ID: string(k) + ":" + s, Kind: k, Schema: schema, Name: rest}
}

func adoptMatviewIndexes(s *model.Schema) {
	for _, n := range s.Nodes {
		if n.Kind != model.KindIndex || s.Nodes[n.Parent] != nil {
			continue
		}
		if mv := "matview:" + strings.TrimPrefix(n.Parent, "table:"); s.Nodes[mv] != nil {
			n.Parent = mv
		}
	}
}
