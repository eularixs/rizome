package postgres

import (
	"context"
	"fmt"
	"maps"
	"os"
	"testing"
)

func TestObjectsHashes(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		src, err := ParseDir(os.DirFS("../../testdata/objects"), "schema")
		if err != nil {
			t.Fatal(err)
		}
		a := analyze(t, s, src)
		golden(t, fmt.Sprintf("objects-graph-pg%d.txt", s.Major), describeAnalysis(a))

		ctx := context.Background()
		db := tempDB(t, s)
		script := Script(a.Catalog.RenderScript(a.Order, nil, nil))
		if _, err := db.DB.ExecContext(ctx, "SET check_function_bodies = off;\n"+script); err != nil {
			t.Fatalf("%v\n%s", err, script)
		}
		cat, err := ReadCatalog(ctx, db.DB, func(id string) bool { return src.Nodes[id] != nil })
		if err != nil {
			t.Fatal(err)
		}
		if got, want := LiveHashes(cat), LiveHashes(a.Catalog); !maps.Equal(got, want) {
			t.Errorf("rendered script reads back differently:\n%v\n%v\n%s", got, want, script)
		}
	})
}

func TestPruneObjects(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		ctx := context.Background()
		src, err := ParseDir(os.DirFS("../../testdata/objects"), "schema")
		if err != nil {
			t.Fatal(err)
		}
		src2, errs := ParseFile("schema/more.sql", "CREATE FUNCTION positive(v numeric) RETURNS boolean LANGUAGE sql BEGIN ATOMIC SELECT v > 0 FROM ticket; END;\n"+
			"CREATE TABLE ticket (id int);\nCREATE DOMAIN checked AS numeric CONSTRAINT checked_positive CHECK (positive(VALUE));\nCREATE TABLE uses_checked (v checked);")
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		for _, st := range src2 {
			if err := src.Add(st); err != nil {
				t.Fatal(err)
			}
		}
		db := tempDB(t, s)
		if errs := Build(ctx, db.DB, src); len(errs) > 0 {
			t.Fatal(errs)
		}
		declared := func(id string) bool { return src.Nodes[id] != nil }
		if err := Prune(ctx, db.DB, declared, func(string) bool { return false }); err != nil {
			t.Fatal(err)
		}
		cat, err := ReadCatalog(ctx, db.DB, declared)
		if err != nil {
			t.Fatal(err)
		}
		if left := cat.Graph.IDs(); len(left) > 0 {
			t.Errorf("left after prune: %v", left)
		}
	})
}
