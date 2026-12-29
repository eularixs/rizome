package model

import (
	"slices"
	"strings"
)

func (s *Schema) Renames() map[string]string {
	out := map[string]string{}
	for id, n := range s.Nodes {
		if n.RenamedFrom == "" {
			continue
		}
		old := n.RenamedFrom
		if n.Kind == KindColumn {
			old = ID(KindColumn, n.Schema, n.Name, old[strings.LastIndex(old, ".")+1:])
		}
		out[id] = old
	}
	return out
}

func (s *Schema) CheckRenames() Errors {
	var errs Errors
	renames := s.Renames()
	ids := make([]string, 0, len(renames))
	for id := range renames {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	taken := map[string]string{}
	for _, id := range ids {
		n, old := s.Nodes[id], renames[id]
		bad := func(msg, fix string) {
			errs = append(errs, &Error{Code: CodeBadAnnotation, Node: id, Pos: n.Pos, Msg: msg, Fix: fix})
		}
		if n.Kind == KindColumn {
			table, _, _ := strings.Cut(strings.TrimPrefix(n.RenamedFrom, "column:"+n.Schema+"."), ".")
			was := ""
			if t := s.Nodes[n.Parent]; t != nil {
				was = t.RenamedFrom
			}
			if table != n.Name && was != ID(KindTable, n.Schema, table, "") {
				bad(quote(n.RenamedFrom)+" is in another table", "a column stays in its table, or in the table its table was renamed from")
				continue
			}
		}
		switch other := taken[old]; {
		case old == id:
			bad("@rizome:renamed-from names the node itself", "write the old node ID, or remove the annotation")
		case s.Nodes[old] != nil:
			bad(quote(old)+" is still defined in the schema", "remove the old definition, or the annotation")
		case other != "":
			bad(quote(old)+" is already renamed to "+other, "keep one @rizome:renamed-from per old node")
		}
		taken[old] = id
	}
	return errs
}
