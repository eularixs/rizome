package postgres

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/core/model"
)

func TestPolicyHashesAndRender(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		src, err := ParseDir(os.DirFS("../../testdata/policies"), "schema")
		if err != nil {
			t.Fatal(err)
		}
		a := analyze(t, s, src)
		golden(t, fmt.Sprintf("policies-graph-pg%d.txt", s.Major), describeAnalysis(a))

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
			t.Errorf("render round trip changed definitions:\n got %v\nwant %v\n%s", got, want, script)
		}

		empty := tempDB(t, s)
		p, errs := MakePlan(ctx, empty, built(t, s, src), func(id string) bool { return src.Nodes[id] != nil }, nil, nil)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		if len(p.Steps) != 1 || p.Steps[0].Online {
			t.Fatalf("tables, row level security and policies must share one transaction:\n%s", p.SQL())
		}
		for _, want := range []string{"ENABLE ROW LEVEL SECURITY", "FORCE ROW LEVEL SECURITY", `CREATE POLICY "Admins read all" ON note`} {
			if !strings.Contains(p.SQL(), want) {
				t.Errorf("no %q in\n%s", want, p.SQL())
			}
		}
	})
}

func TestSequenceNotGranted(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		a := analyze(t, s, schemaOf(t, map[string]string{"g.sql": "CREATE TABLE t (id serial, a int);\nGRANT INSERT ON t TO rz_user;"}))
		if len(a.Warnings) != 1 || a.Warnings[0].Code != codeSequenceNotGranted || a.Warnings[0].Node != "column:public.t.id" {
			t.Errorf("warnings %v", a.Warnings)
		}
	})
}

func TestPolicyParse(t *testing.T) {
	for src, code := range map[string]string{
		"CREATE POLICY p ON t TO current_user USING (true);":             model.CodeUnsupportedStmt,
		"-- @rizome:feature x\nALTER TABLE t ENABLE ROW LEVEL SECURITY;": model.CodeMisplacedAnnotation,
		"ALTER TABLE t ENABLE ROW LEVEL SECURITY, ADD c int;":            model.CodeForbiddenStatement,
	} {
		_, errs := ParseFile("schema/p.sql", src)
		if len(errs) == 0 || errs[0].Code != code {
			t.Errorf("%q: got %v, want %s", src, errs, code)
		}
	}
	s := schemaOf(t, map[string]string{"p.sql": "ALTER TABLE nope ENABLE ROW LEVEL SECURITY;"})
	if errs := CheckGrants(s); len(errs) != 1 || errs[0].Node != "table:public.nope" {
		t.Errorf("undeclared table: %v", errs)
	}
}
