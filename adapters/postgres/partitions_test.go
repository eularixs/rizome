package postgres

import (
	"errors"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
)

func TestPartitionParse(t *testing.T) {
	parse := func(sql string) (*model.Schema, model.Errors) {
		s, err := ParseDir(fstest.MapFS{"schema/a.sql": {Data: []byte(sql)}}, "schema")
		var errs model.Errors
		errors.As(err, &errs)
		return s, errs
	}
	s, errs := parse("CREATE TABLE p (a int) PARTITION BY LIST (a);\nCREATE TABLE c PARTITION OF p FOR VALUES IN (1);\nCREATE TABLE d PARTITION OF p DEFAULT;")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if !s.Nodes["table:public.p"].Partitioned || s.Nodes["table:public.c"].PartitionOf != "table:public.p" ||
		s.Nodes["table:public.d"].PartitionOf != "table:public.p" {
		t.Fatalf("partition marks: %+v", s.Nodes)
	}
	head := "CREATE TABLE p (a int) PARTITION BY LIST (a);\nCREATE TABLE c PARTITION OF p DEFAULT;\n"
	for _, bad := range []string{
		"CREATE INDEX c_a ON c (a);",
		"GRANT SELECT ON c TO x;",
		"ALTER TABLE c ENABLE ROW LEVEL SECURITY;",
		"-- @rizome:online\nCREATE INDEX p_a ON p (a);",
	} {
		if _, errs := parse(head + bad); len(errs) != 1 || errs[0].Code != model.CodeUnsupportedStmt {
			t.Errorf("%q: %v", bad, errs)
		}
	}
}

func TestPartitionChanges(t *testing.T) {
	catalog := func(by string, tables ...*Table) *Catalog {
		c := &Catalog{Graph: graph.New(), Tables: map[string]*Table{}, Indexes: map[string]*Index{}}
		c.Tables["table:public.p"] = &Table{ID: "table:public.p", PartitionBy: by}
		for _, t := range tables {
			c.Tables[t.ID] = t
		}
		return c
	}
	part := &Table{ID: "table:public.c", Parent: "table:public.p", Bound: "DEFAULT"}
	nodes := func(errs model.Errors) []string {
		var out []string
		for _, e := range errs {
			out = append(out, e.Node)
		}
		return out
	}
	if errs := partitionChanges(catalog("LIST (a)"), catalog("LIST (a)", part)); len(errs) != 0 {
		t.Errorf("adding a partition: %v", errs)
	}
	if got := nodes(partitionChanges(catalog("LIST (a)", part), catalog("LIST (a)"))); !slices.Equal(got, []string{"table:public.c"}) {
		t.Errorf("removing a partition: %v", got)
	}
	if got := nodes(partitionChanges(catalog(""), catalog("LIST (a)"))); !slices.Equal(got, []string{"table:public.p"}) {
		t.Errorf("partitioning a plain table: %v", got)
	}
	indexed := catalog("LIST (a)")
	indexed.Indexes["index:public.i"] = &Index{ID: "index:public.i", Table: "table:public.p"}
	indexed.Graph.Add(&graph.Node{ID: "index:public.i", Kind: model.KindIndex, Def: []byte("{}")})
	if got := nodes(partitionChanges(catalog("LIST (a)"), indexed)); !slices.Equal(got, []string{"index:public.i"}) {
		t.Errorf("new index on a partitioned table: %v", got)
	}
}
