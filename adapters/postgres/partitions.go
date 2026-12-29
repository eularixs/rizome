package postgres

import (
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/core/model"
)

// CodePartitionChange is a change to partitioning that Rizome does not plan.
const CodePartitionChange = "PARTITION_CHANGE_UNSUPPORTED"

func (p *parser) partition(c *cursor, st *model.Statement, schema, name string, anns []model.Annotation) bool {
	start := c.peek()
	if !c.accept("partition", "of") {
		p.expected(start, "PARTITION OF")
		return false
	}
	ps, pn, ok := c.qualified()
	if !ok {
		p.expected(c.peek(), "partitioned table name")
		return false
	}
	if !c.accept("default") && !c.accept("for", "values") {
		p.fail(c.peek(), model.CodeUnsupportedStmt, "", "only PARTITION OF parent FOR VALUES ... or DEFAULT is supported",
			"declare columns and constraints on the partitioned table")
		return false
	}
	for c.i < len(c.toks) {
		if t := c.next(); t.is("partition") {
			p.fail(t, model.CodeUnsupportedStmt, "", "a partition that is itself partitioned is not supported", "remove PARTITION BY")
			return false
		}
	}
	n := &model.Node{ID: model.ID(model.KindTable, schema, name, ""), Kind: model.KindTable, Schema: schema, Name: name,
		Pos: st.Pos, PartitionOf: model.ID(model.KindTable, ps, pn, "")}
	p.errs = append(p.errs, model.Apply(n, anns, model.TargetStatement)...)
	st.Nodes = append(st.Nodes, n)
	return true
}

func checkPartitions(s *model.Schema) model.Errors {
	var errs model.Errors
	refuse := func(node string, pos model.Pos, msg, fix string) {
		errs = append(errs, &model.Error{Code: model.CodeUnsupportedStmt, Node: node, Pos: pos, Msg: msg, Fix: fix})
	}
	partition := func(id string) bool { return s.Nodes[id] != nil && s.Nodes[id].PartitionOf != "" }
	for _, id := range sortedKeys(s.Nodes) {
		n := s.Nodes[id]
		switch {
		case partition(n.Parent) && n.Kind != model.KindColumn:
			refuse(id, n.Pos, "a "+string(n.Kind)+" on a partition is not supported", "declare it on the partitioned table")
		case n.Online && s.Nodes[n.Parent] != nil && s.Nodes[n.Parent].Partitioned:
			refuse(id, n.Pos, "an index on a partitioned table cannot be built online", "remove @rizome:online")
		}
	}
	for _, g := range s.Grants {
		for _, id := range g.Grant.Targets {
			if partition(id) {
				refuse(id, g.Pos, "privileges and row level security on a partition are not supported", "set them on the partitioned table")
			}
		}
	}
	return errs
}

func partitionChanges(from, to *Catalog) model.Errors {
	var errs model.Errors
	refuse := func(id, msg, fix string) {
		errs = append(errs, &model.Error{Code: CodePartitionChange, Node: id, Msg: msg, Fix: fix})
	}
	existing := map[string]bool{}
	for _, id := range sortedKeys(from.Tables) {
		f, t := from.Tables[id], to.Tables[id]
		if t == nil {
			if f.Parent != "" && to.Tables[f.Parent] != nil {
				refuse(id, "removing a partition while its table stays is not planned", "detach or drop it by hand, then rizome pull")
			}
			continue
		}
		if f.PartitionBy != t.PartitionBy || f.Parent != t.Parent || f.Bound != t.Bound {
			refuse(id, "changing the partitioning of an existing table is not planned", "create a new table and move the rows")
		}
		existing[id] = f.PartitionBy != ""
	}
	added := func(id, table string) {
		old, n := from.Graph.Nodes[id], to.Graph.Nodes[id]
		if existing[table] && (old == nil || string(old.Def) != string(n.Def)) {
			refuse(id, "adding or changing an index or constraint of an existing partitioned table is not planned",
				"partitions made at run time would be left without it; make the change by hand, then rizome pull")
		}
	}
	for _, id := range sortedKeys(to.Indexes) {
		added(id, to.Indexes[id].Table)
	}
	for _, id := range sortedKeys(to.Tables) {
		for _, k := range to.Tables[id].Constraints {
			added(k.ID, id)
		}
	}
	slices.SortStableFunc(errs, func(a, b *model.Error) int { return strings.Compare(a.Node, b.Node) })
	return errs
}
