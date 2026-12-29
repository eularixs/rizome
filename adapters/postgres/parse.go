package postgres

import (
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

// DefaultSchema is the schema of unqualified names.
const DefaultSchema = "public"

// ParseDir parses every .sql file under dir (in fsys) into one schema.
// File paths in positions are relative to fsys, slash-separated, prefixed
// with prefix (usually "schema"). All errors are returned, not just the first.
func ParseDir(fsys fs.FS, dir string) (*model.Schema, error) {
	var files []string
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(p, ".sql") || strings.HasSuffix(p, ".custom")) {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	s := model.NewSchema()
	var errs model.Errors
	for _, f := range files {
		src, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(f, ".custom") {
			nodes, ferrs := ParseCustom(f, src)
			errs = append(errs, ferrs...)
			for _, n := range nodes {
				if prev := s.Nodes[n.ID]; prev != nil {
					errs = append(errs, &model.Error{Code: model.CodeDuplicateNode, Node: n.ID, Pos: n.Pos,
						Msg: "node is already defined at " + prev.Pos.String(), Fix: "remove one of the two definitions"})
					continue
				}
				s.Nodes[n.ID] = n
			}
			continue
		}
		stmts, ferrs := ParseFile(f, string(src))
		errs = append(errs, ferrs...)
		for _, st := range stmts {
			if err := s.Add(st); err != nil {
				errs = append(errs, err)
			}
		}
	}
	adoptMatviewIndexes(s)
	errs = append(errs, CheckGrants(s)...)
	errs = append(errs, checkPartitions(s)...)
	errs = append(errs, checkCustoms(s)...)
	errs = append(errs, s.CheckRenames()...)
	if len(errs) > 0 {
		return s, errs
	}
	return s, nil
}

// CheckGrants resolves the objects of GRANT, REVOKE and row level security
// statements and reports those the schema does not declare.
func CheckGrants(s *model.Schema) model.Errors {
	var errs model.Errors
	for _, g := range s.Grants {
		for i, id := range g.Grant.Targets {
			if g.Grant.RLS == "" {
				id = resolveTarget(s, id)
				g.Grant.Targets[i] = id
			}
			if s.Nodes[id] != nil {
				continue
			}
			kind, _, _ := strings.Cut(id, ":")
			e := &model.Error{Code: CodeUnknownTarget, Node: id, Pos: g.Pos,
				Msg: "privileges are set on a " + kind + " the schema does not declare",
				Fix: "check the name in " + g.Pos.String()}
			switch {
			case g.Grant.RLS != "":
				e.Msg = "row level security is set on a table the schema does not declare"
			case kind == "function":
				e.Fix = "check the function name and argument types in " + g.Pos.String()
			}
			errs = append(errs, e)
		}
	}
	return errs
}

func resolveTarget(s *model.Schema, id string) string {
	if s.Nodes[id] != nil {
		return id
	}
	kind, name, _ := strings.Cut(id, ":")
	others := map[string][]string{"function": {"procedure"}, "table": {"view", "matview", "sequence"}, "enum": {"domain"}}[kind]
	for _, k := range others {
		if s.Nodes[k+":"+name] != nil {
			return k + ":" + name
		}
	}
	if kind == "table" || kind == "sequence" {
		for _, n := range s.Nodes {
			if n.Kind == model.KindColumn && n.Schema+"."+postgresName("s", n.Name, []string{n.Sub}) == name {
				return n.ID
			}
		}
	}
	return id
}

// CodeUnknownTarget is a GRANT on a node that does not exist.
const CodeUnknownTarget = "UNKNOWN_NODE"

// ParseFile parses one state file.
func ParseFile(file, src string) ([]*model.Statement, model.Errors) {
	file = path.Clean(file)
	toks, le := lex(src)
	if le != nil {
		return nil, model.Errors{{Code: model.CodeSyntax, Pos: model.Pos{File: file, Line: le.line}, Msg: le.msg,
			Fix: "fix the SQL; Postgres must accept the file as-is"}}
	}
	p := &parser{file: file, src: src}
	var out []*model.Statement
	var pending []model.Comment
	for _, raw := range splitStatements(toks) {
		var body []token
		for _, t := range raw {
			if t.kind == tComment && len(body) == 0 {
				pending = append(pending, p.comment(t))
				continue
			}
			body = append(body, t)
		}
		if len(body) == 0 {
			continue
		}
		anns, errs := model.ParseAnnotations(pending)
		p.errs = append(p.errs, errs...)
		pending = nil
		if st := p.statement(body, anns); st != nil {
			out = append(out, st)
		}
	}
	anns, errs := model.ParseAnnotations(pending)
	p.errs = append(p.errs, errs...)
	for _, a := range anns {
		p.errs = append(p.errs, &model.Error{Code: model.CodeDanglingAnnotation, Pos: a.Pos,
			Msg: "@rizome:" + a.Name + " is not followed by a statement", Fix: "move it above a CREATE statement or remove it"})
	}
	return out, p.errs
}

// splitStatements cuts tokens at top-level semicolons. A BEGIN ATOMIC
// function body holds semicolons until its matching END. Comments after the
// last semicolon form a final group with no statement.
func splitStatements(toks []token) [][]token {
	var out [][]token
	var cur []token
	atomic := 0 // >0 inside BEGIN ATOMIC; counts nested CASE..END
	for i, t := range toks {
		if t.kind == tIdent && t.val == "atomic" && i > 0 && toks[i-1].is("begin") {
			atomic = 1
		} else if atomic > 0 && t.kind == tIdent {
			switch t.val {
			case "case":
				atomic++
			case "end":
				atomic--
			}
		}
		if t.kind == tPunct && t.val == ";" && atomic == 0 {
			out = append(out, cur)
			cur = nil
			continue
		}
		cur = append(cur, t)
	}
	return append(out, cur)
}

type parser struct {
	file string
	src  string
	errs model.Errors
}

func (p *parser) pos(t token) model.Pos { return model.Pos{File: p.file, Line: t.line} }

func (p *parser) comment(t token) model.Comment { return model.Comment{Text: t.val, Pos: p.pos(t)} }

func (p *parser) fail(t token, code, node, msg, fix string) {
	p.errs = append(p.errs, &model.Error{Code: code, Node: node, Pos: p.pos(t), Msg: msg, Fix: fix})
}

var dataStatements = map[string]bool{
	"insert": true, "update": true, "delete": true, "truncate": true, "copy": true,
	"merge": true, "select": true, "with": true, "values": true, "call": true, "do": true,
}

// statement classifies one statement and builds its nodes.
func (p *parser) statement(all []token, anns []model.Annotation) *model.Statement {
	first, last := all[0], all[len(all)-1]
	st := &model.Statement{Pos: p.pos(first), SQL: p.src[first.start:last.end]}

	// Comments inside the statement: only CREATE TABLE elements may carry
	// annotations; elsewhere they are misplaced.
	var toks []token
	for _, t := range all {
		if t.kind != tComment {
			toks = append(toks, t)
		}
	}
	head := toks[0].val
	switch {
	case head == "alter" && len(toks) > 1 && toks[1].val == "table" && p.rls(toks) != nil:
		if len(anns) > 0 {
			p.fail(first, model.CodeMisplacedAnnotation, "", "annotations cannot be set on ALTER TABLE",
				"move them above the CREATE statement of the table")
		}
		st.Grant = p.rls(toks)
		return st
	case head == "alter" || head == "drop":
		p.fail(first, model.CodeForbiddenStatement, "", strings.ToUpper(head)+" is not allowed in state files",
			"describe the end state with CREATE; rizome plans the "+strings.ToUpper(head)+" for you")
		return nil
	case dataStatements[head]:
		p.fail(first, model.CodeForbiddenStatement, "", "data statement "+strings.ToUpper(head)+" is not allowed in state files",
			"move data changes to a data job")
		return nil
	case head == "grant" || head == "revoke":
		if len(anns) > 0 {
			p.fail(first, model.CodeMisplacedAnnotation, "", "annotations cannot be set on "+strings.ToUpper(head),
				"move them above the CREATE statement of the object")
		}
		g := p.grant(&cursor{toks: toks, i: 1}, head == "revoke")
		if g == nil {
			return nil
		}
		st.Grant = g
		return st
	case head != "create":
		p.fail(first, model.CodeUnsupportedStmt, "", strings.ToUpper(head)+" statements are not supported in state files",
			"remove it; state files hold CREATE statements only")
		return nil
	}

	c := &cursor{toks: toks, i: 1}
	c.accept("or", "replace")
	var n *model.Node
	switch {
	case c.peek().is("unique") || c.peek().is("index"):
		n = p.index(c)
	case c.peek().is("table"):
		c.next()
		if !p.table(c, st, all, anns) {
			return nil
		}
		return st
	case c.peek().is("view"):
		c.next()
		n = p.view(c)
	case c.peek().is("function"):
		c.next()
		n = p.routine(c, model.KindFunction)
	case c.peek().is("procedure"):
		c.next()
		n = p.routine(c, model.KindProcedure)
	case c.peek().is("type"):
		c.next()
		n = p.enum(c)
	case c.peek().is("domain"):
		c.next()
		n = p.named(c, model.KindDomain, "domain")
	case c.peek().is("sequence"):
		c.next()
		n = p.sequence(c)
	case c.peek().is("publication"):
		c.next()
		n = p.publication(c)
	case c.peek().is("policy"):
		c.next()
		n = p.policy(c)
	case c.peek().is("materialized"):
		c.next()
		n = p.matview(c)
	case c.peek().is("trigger") || c.peek().is("constraint"):
		n = p.trigger(c)
	case c.peek().is("extension"):
		c.next()
		n = p.extension(c)
	case c.peek().is("schema"):
		c.next()
		n = p.schema(c)
	default:
		what := strings.ToUpper(c.peek().val)
		if c.peek().is("temp") || c.peek().is("temporary") || c.peek().is("unlogged") {
			what += " objects"
		}
		p.fail(c.peek(), model.CodeUnsupportedStmt, "", "CREATE "+what+" is not supported in this release",
			"remove it, or keep it outside schema/")
		return nil
	}
	if n == nil {
		return nil
	}
	n.Pos = st.Pos
	p.errs = append(p.errs, model.Apply(n, anns, model.TargetStatement)...)
	p.rejectInnerAnnotations(all, n.ID)
	st.Nodes = []*model.Node{n}
	return st
}

func (p *parser) rejectInnerAnnotations(all []token, node string) {
	for _, t := range all {
		if t.kind == tComment && isAnnotation(t.val) {
			p.fail(t, model.CodeMisplacedAnnotation, node, "annotation inside a statement is ignored by Postgres and by rizome",
				"move it above the statement")
		}
	}
}

func isAnnotation(comment string) bool {
	t := strings.TrimSpace(comment)
	return strings.HasPrefix(t, "@rizome:") || strings.HasPrefix(t, "@engine:")
}
