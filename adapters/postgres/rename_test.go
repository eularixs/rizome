package postgres

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/core/model"
)

func parseRenames(t *testing.T, src string) (*model.Schema, model.Errors) {
	t.Helper()
	stmts, errs := ParseFile("schema/a.sql", src)
	s := model.NewSchema()
	for _, st := range stmts {
		if err := s.Add(st); err != nil {
			t.Fatal(err)
		}
	}
	return s, append(errs, s.CheckRenames()...)
}

func TestParseRenames(t *testing.T) {
	for _, old := range []string{"column:public.post.title", "column:public.article.title"} {
		s, errs := parseRenames(t, `-- @rizome:renamed-from table:public.post
CREATE TABLE article (
  id bigint PRIMARY KEY,
  -- @rizome:renamed-from `+old+`
  headline text REFERENCES other (id)
);`)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		want := map[string]string{"table:public.article": "table:public.post", "column:public.article.headline": "column:public.article.title"}
		if got := s.Renames(); !maps.Equal(got, want) {
			t.Errorf("%s: renames = %v", old, got)
		}
	}

	for name, c := range map[string]struct{ src, code string }{
		"old still defined": {`CREATE TABLE post (a int);
-- @rizome:renamed-from table:public.post
CREATE TABLE article (a int);`, model.CodeBadAnnotation},
		"old column still defined": {`CREATE TABLE t (
  a int,
  -- @rizome:renamed-from column:public.t.a
  b int
);`, model.CodeBadAnnotation},
		"same old table twice": {`-- @rizome:renamed-from table:public.post
CREATE TABLE a (x int);
-- @rizome:renamed-from table:public.post
CREATE TABLE b (x int);`, model.CodeBadAnnotation},
		"same old column twice": {`-- @rizome:renamed-from table:public.post
CREATE TABLE article (
  -- @rizome:renamed-from column:public.post.title
  a int,
  -- @rizome:renamed-from column:public.article.title
  b int
);`, model.CodeBadAnnotation},
		"table names itself": {`-- @rizome:renamed-from table:public.a
CREATE TABLE a (x int);`, model.CodeBadAnnotation},
		"column names itself": {`CREATE TABLE t (
  -- @rizome:renamed-from column:public.t.a
  a int
);`, model.CodeBadAnnotation},
		"column from another table": {`CREATE TABLE t (
  -- @rizome:renamed-from column:public.u.a
  b int
);`, model.CodeBadAnnotation},
		"two on one node": {`-- @rizome:renamed-from table:public.a
-- @rizome:renamed-from table:public.b
CREATE TABLE c (x int);`, model.CodeBadAnnotation},
		"on a view": {`-- @rizome:renamed-from view:public.a
CREATE VIEW b AS SELECT 1;`, model.CodeMisplacedAnnotation},
		"on a table constraint": {`CREATE TABLE t (
  a int,
  -- @rizome:renamed-from constraint:public.t.old
  CONSTRAINT new CHECK (a > 0)
);`, model.CodeMisplacedAnnotation},
	} {
		if _, errs := parseRenames(t, c.src); len(errs) != 1 || errs[0].Code != c.code {
			t.Errorf("%s: got %v, want one %s", name, errs, c.code)
		}
	}
}

const renameBefore = `CREATE TABLE author (id bigint PRIMARY KEY);
CREATE TABLE post (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  author_id bigint REFERENCES author (id),
  title text UNIQUE,
  CONSTRAINT title_len CHECK (length(title) < 100),
  UNIQUE (author_id, title)
);
CREATE INDEX post_by_author ON post (author_id, title);
CREATE VIEW post_view AS SELECT id, title FROM post;`

const renameAfter = `CREATE TABLE author (id bigint PRIMARY KEY);
-- @rizome:renamed-from table:public.post
CREATE TABLE article (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  -- @rizome:renamed-from column:public.post.author_id
  writer_id bigint REFERENCES author (id),
  -- @rizome:renamed-from column:public.post.title
  headline text UNIQUE,
  CONSTRAINT title_len CHECK (length(headline) < 100),
  UNIQUE (writer_id, headline)
);
CREATE INDEX post_by_author ON article (writer_id, headline);
CREATE VIEW post_view AS SELECT id, headline FROM article;`

var renameSQL = []string{
	`ALTER TABLE "public"."post" RENAME TO "article"`,
	`ALTER TABLE "public"."article" RENAME COLUMN "title" TO "headline"`,
	`ALTER TABLE "public"."article" RENAME COLUMN "author_id" TO "writer_id"`,
	`ALTER TABLE "public"."article" RENAME CONSTRAINT "post_author_id_fkey" TO "article_writer_id_fkey"`,
	`ALTER TABLE "public"."article" RENAME CONSTRAINT "post_author_id_title_key" TO "article_writer_id_headline_key"`,
	`ALTER TABLE "public"."article" RENAME CONSTRAINT "post_pkey" TO "article_pkey"`,
	`ALTER TABLE "public"."article" RENAME CONSTRAINT "post_title_key" TO "article_headline_key"`,
}

func planRenames(t *testing.T, s *Scratch, from *TempDB, after *model.Schema) *Plan {
	t.Helper()
	declared := func(id string) bool { return after.Nodes[id] != nil }
	p, errs := MakePlan(context.Background(), from, built(t, s, after), declared, nil, after.Renames())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	return p
}

func TestPlanRenameKeepsRows(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		ctx := context.Background()
		before := schemaOf(t, map[string]string{"a.sql": renameBefore})
		after, errs := parseRenames(t, renameAfter)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		const rows = `INSERT INTO author VALUES (1); INSERT INTO post (author_id, title) VALUES (1, 'a'), (1, 'b')`
		live, copyDB := built(t, s, before), built(t, s, before)
		if _, err := live.DB.ExecContext(ctx, rows); err != nil {
			t.Fatal(err)
		}
		p := planRenames(t, s, copyDB, after)
		t.Log("\n" + p.SQL())
		if !slices.Equal(p.Steps[0].Statements[:len(renameSQL)], renameSQL) {
			t.Errorf("renames:\n%s", p.SQL())
		}
		if strings.Contains(p.SQL(), "SEQUENCE") {
			t.Errorf("identity sequence renamed:\n%s", p.SQL())
		}
		for _, h := range p.Hazards {
			if h.Type == "DELETES_DATA" {
				t.Errorf("data loss: %s", h.Message)
			}
		}
		for _, bad := range []string{"DROP TABLE", "DROP COLUMN", "PRIMARY KEY", "DROP CONSTRAINT", "CREATE INDEX"} {
			if strings.Contains(p.SQL(), bad) {
				t.Errorf("plan has %s:\n%s", bad, p.SQL())
			}
		}
		for _, q := range p.Steps[0].Statements {
			if _, err := live.DB.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		var n int
		if err := live.DB.QueryRowContext(ctx, `SELECT count(*) FROM post_view v JOIN article a USING (id, headline)`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("rows = %d, %v", n, err)
		}
		if _, err := live.DB.ExecContext(ctx, `INSERT INTO article (writer_id, headline) VALUES (1, 'c')`); err != nil {
			t.Fatal(err)
		}
		if again := planRenames(t, s, live, after); !again.Empty() {
			t.Errorf("second plan:\n%s", again.SQL())
		}
		empty := planRenames(t, s, built(t, s, model.NewSchema()), after)
		if strings.Contains(empty.SQL(), "RENAME") {
			t.Errorf("empty database:\n%s", empty.SQL())
		}
	})
}

func TestPlanRenameLongNames(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		old, name := strings.Repeat("o", 40), strings.Repeat("n", 45)
		col := "identifier_of_the_thing_here"
		before := "CREATE TABLE " + old + " (\n  " + col + " bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,\n  body text UNIQUE\n);"
		after, errs := parseRenames(t, "-- @rizome:renamed-from table:public."+old+"\n"+strings.Replace(before, old, name, 1))
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		p := planRenames(t, s, built(t, s, schemaOf(t, map[string]string{"a.sql": before})), after)
		for _, st := range p.Steps[0].Statements {
			if !strings.Contains(st, " RENAME ") {
				t.Errorf("want renames only:\n%s", p.SQL())
			}
		}
		if len(p.Steps[0].Statements) != 3 {
			t.Errorf("want table and two constraints:\n%s", p.SQL())
		}
	})
}

func TestPlanRenameSerial(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		ctx := context.Background()
		before := schemaOf(t, map[string]string{"a.sql": "CREATE TABLE post (id int PRIMARY KEY, seq bigserial);"})
		after, errs := parseRenames(t, `-- @rizome:renamed-from table:public.post
CREATE TABLE article (
  id int PRIMARY KEY,
  -- @rizome:renamed-from column:public.post.seq
  number bigserial
);`)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		live := built(t, s, before)
		if _, err := live.DB.ExecContext(ctx, `INSERT INTO post (id) VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		p := planRenames(t, s, built(t, s, before), after)
		want := []string{
			`ALTER TABLE "public"."post" RENAME TO "article"`,
			`ALTER TABLE "public"."article" RENAME COLUMN "seq" TO "number"`,
			`ALTER TABLE "public"."article" RENAME CONSTRAINT "post_pkey" TO "article_pkey"`,
			`ALTER SEQUENCE "public"."post_seq_seq" RENAME TO "article_number_seq"`,
		}
		if !slices.Equal(p.Steps[0].Statements, want) {
			t.Fatalf("plan:\n%s", p.SQL())
		}
		for _, q := range want {
			if _, err := live.DB.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		var n int
		if err := live.DB.QueryRowContext(ctx, `INSERT INTO article (id) VALUES (2) RETURNING number`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("number = %d, %v", n, err)
		}
		if again := planRenames(t, s, live, after); !again.Empty() {
			t.Errorf("second plan:\n%s", again.SQL())
		}
	})
}
