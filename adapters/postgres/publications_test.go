package postgres

import (
	"slices"
	"testing"

	"github.com/eularixs/rizome/internal/core/model"
)

const simplePublication = `CREATE TABLE account (id int PRIMARY KEY, email text);
CREATE PUBLICATION simple FOR TABLE account;
`

func TestPublicationParse(t *testing.T) {
	stmts, errs := ParseFile("schema/p.sql", `CREATE PUBLICATION "Feed" FOR TABLE a (id) WHERE (with_it) WITH (publish = 'insert');`)
	if len(errs) > 0 || len(stmts) != 1 || stmts[0].Nodes[0].ID != "publication:Feed" {
		t.Fatalf("%v %+v", errs, stmts)
	}
	if k, ok := model.ParseID("publication:Feed"); !ok || k != model.KindPublication {
		t.Fatalf("ParseID %v %v", k, ok)
	}
	_, errs = ParseFile("schema/p.sql", `CREATE PUBLICATION p FOR ALL TABLES WITH (publish_generated_columns = stored);`)
	if len(errs) != 1 || errs[0].Code != model.CodeUnsupportedStmt {
		t.Fatalf("option: %v", errs)
	}
}

func TestPublicationFilterEdges(t *testing.T) {
	src := model.NewSchema()
	stmts, errs := ParseFile("schema/p.sql", "CREATE TABLE account (id int, email text);\nCREATE PUBLICATION p FOR TABLE account WHERE (id > 0);")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, st := range stmts {
		if err := src.Add(st); err != nil {
			t.Fatal(err)
		}
	}
	uses := analyze(t, scratchFor(t, "18"), src).Catalog.Graph.Uses("publication:p")
	if !slices.Equal(uses, []string{"column:public.account.id", "table:public.account"}) {
		t.Errorf("uses %v", uses)
	}
}

func TestPublicationHashAcrossMajors(t *testing.T) {
	hashes := map[int]string{}
	forEachPG(t, func(t *testing.T, s *Scratch) {
		src := model.NewSchema()
		stmts, errs := ParseFile("schema/p.sql", simplePublication)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		for _, st := range stmts {
			if err := src.Add(st); err != nil {
				t.Fatal(err)
			}
		}
		a := analyze(t, s, src)
		h := a.Hashes["publication:simple"].Full
		for major, other := range hashes {
			if other != h {
				t.Errorf("pg%d %s, pg%d %s", major, other, s.Major, h)
			}
		}
		hashes[s.Major] = h
		if uses := a.Catalog.Graph.Uses("publication:simple"); len(uses) != 1 || uses[0] != "table:public.account" {
			t.Errorf("uses %v", uses)
		}
	})
}
