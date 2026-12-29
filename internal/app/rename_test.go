package app

import (
	"context"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const postSQL = `CREATE TABLE post (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  title text
);
`

const articleSQL = `-- @rizome:renamed-from table:public.post
CREATE TABLE article (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  -- @rizome:renamed-from column:public.post.title
  headline text
);
`

const profileHCL = `profile "main" {
  revision = 1
  features = ["core"]
}
`

func TestRenameThroughVersionPlanApply(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			git := func(args ...string) {
				t.Helper()
				c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
				c.Dir = dir
				if out, err := c.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git("init", "-q")
			if _, errs := Init(InitOptions{Dir: dir}); len(errs) > 0 {
				t.Fatal(errs)
			}
			p, errs := Open(dir, io.Discard)
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			p.UseScratch(scratch(t, "18"))
			p.UseScratch(scratch(t, "14"))
			write := func(name, text string) {
				t.Helper()
				f := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			tag := func(ver, schema string) {
				t.Helper()
				write("schema/tables/t.sql", "-- @rizome:feature core\n"+schema)
				git("add", "-A")
				git("commit", "-q", "-m", ver)
				if _, errs := p.CreateVersion(ctx, "main", ver); len(errs) > 0 {
					t.Fatal(errs)
				}
			}
			write("profiles/main.profile", profileHCL)
			tag("1.0.0", postSQL)
			tag("1.1.0", articleSQL)

			from, errs := p.Load(ctx, p.WorkingTree())
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			write("schema/tables/t.sql", "-- @rizome:feature core\n"+postSQL)
			base, errs := p.Load(ctx, p.WorkingTree())
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			pl, errs := p.PlanTrees(ctx, base.Schema, from.Schema)
			if len(errs) > 0 || !strings.Contains(pl.SQL(), `ALTER TABLE "public"."post" RENAME TO "article"`) || len(pl.Hazards) != 0 {
				t.Fatalf("changeset plan: %v\n%s", errs, pl.SQL())
			}
			write("schema/tables/t.sql", "-- @rizome:feature core\n"+articleSQL)

			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			apply := func(o PlanOptions) *ApplyResult {
				t.Helper()
				r, errs := p.Apply(ctx, o, "test")
				if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
					t.Fatalf("apply %s: %v %+v", o.To, errs, r)
				}
				return r
			}
			apply(PlanOptions{DB: url, DesiredOptions: DesiredOptions{To: "main/1.0.0"}})
			if _, err := db.Exec(`INSERT INTO post (title) VALUES ('a'), ('b')`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`ALTER SEQUENCE post_id_seq RENAME TO custom_ids; CREATE SEQUENCE post_id_seq`); err != nil {
				t.Fatal(err)
			}
			o := PlanOptions{DB: url, DesiredOptions: DesiredOptions{To: "main/1.1.0"}}
			r := apply(o)
			if strings.Contains(r.SQL, "DROP") || strings.Contains(r.SQL, "SEQUENCE") || len(r.Plan.Hazards) != 0 {
				t.Errorf("apply 1.1.0:\n%s", r.SQL)
			}
			var n int
			var called bool
			if err := db.QueryRow(`SELECT last_value, is_called FROM post_id_seq`).Scan(&n, &called); err != nil || n != 1 || called {
				t.Fatalf("unrelated sequence = %d %v, %v", n, called, err)
			}
			if err := db.QueryRow(`INSERT INTO article (headline) VALUES ('c') RETURNING id`).Scan(&n); err != nil || n != 3 {
				t.Fatalf("next id = %d, %v", n, err)
			}
			if err := db.QueryRow(`SELECT count(headline) FROM article`).Scan(&n); err != nil || n != 3 {
				t.Fatalf("rows = %d, %v", n, err)
			}
			pr, errs := p.Plan(ctx, o)
			if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Drift) > 0 || len(pr.Changes) > 0 || !pr.Plan.Empty() {
				t.Fatalf("re-plan: %v %+v\n%s", errs, pr, pr.SQL)
			}
			var bare []string
			for _, line := range strings.Split(articleSQL, "\n") {
				if !strings.Contains(line, "renamed-from") {
					bare = append(bare, line)
				}
			}
			write("schema/tables/t.sql", "-- @rizome:feature core\n"+strings.Join(bare, "\n"))
			pr, errs = p.Plan(ctx, PlanOptions{DB: url})
			if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Changes) > 0 || !pr.Plan.Empty() {
				t.Fatalf("annotation removed: %v %+v\n%s", errs, pr, pr.SQL)
			}
			write("schema/tables/t.sql", "-- @rizome:feature core\n"+articleSQL)
			hs, errs := p.Hashes(ctx, url)
			for _, h := range hs {
				if strings.Contains(h.Node, "post") {
					t.Errorf("state still records %s", h.Node)
				}
			}
			if len(errs) > 0 || len(hs) != 3 {
				t.Errorf("hashes: %d %v", len(hs), errs)
			}

			key, pub, errs := Keygen(filepath.Join(t.TempDir(), "k"))
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			bundle, errs := p.Bundle(ctx, BundleOptions{Version: "main/1.1.0", Out: t.TempDir(), Key: key})
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			b, errs := Open(bundle, io.Discard)
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			b.UseScratch(scratch(t, "18"))
			b.UseScratch(scratch(t, "14"))
			b.UseCache(t.TempDir())
			unmanaged := targetDB(t, v)
			other, _ := sql.Open("pgx/v5", unmanaged)
			defer other.Close()
			if _, err := other.Exec(postSQL + `INSERT INTO post (title) VALUES ('x')`); err != nil {
				t.Fatal(err)
			}
			br, errs := b.Apply(ctx, PlanOptions{DB: unmanaged, DesiredOptions: DesiredOptions{Bundle: bundle, PubKey: pub}}, "test")
			if len(errs) > 0 || len(br.Errors) > 0 || !br.Applied {
				t.Fatalf("bundle apply: %v %+v", errs, br)
			}
			if err := other.QueryRow(`SELECT count(headline) FROM article`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("adopted rows = %d, %v\n%s", n, err, br.SQL)
			}
		})
	}
}

func unrecorded(t *testing.T, v, schema, setup string) (*ApplyResult, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"rizome.hcl": "project \"t\" {\n  postgres = \"" + v + "\"\n}\n", "schema/t.sql": schema} {
		f := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.UseScratch(scratch(t, "18"))
	p.UseScratch(scratch(t, "14"))
	url := targetDB(t, v)
	db, _ := sql.Open("pgx/v5", url)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	r, errs := p.Apply(context.Background(), PlanOptions{DB: url}, "test")
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
		t.Fatalf("apply: %v\n%v\n%s", errs, r.Errors, r.SQL)
	}
	return r, db
}

func wantCounts(t *testing.T, db *sql.DB, plan string, want map[string]int) {
	t.Helper()
	for query, n := range want {
		var got int
		if err := db.QueryRow(query).Scan(&got); err != nil || got != n {
			t.Errorf("%s = %d, %v, want %d\n%s", query, got, err, n, plan)
		}
	}
}

func TestRenameOnUnrecordedTarget(t *testing.T) {
	const before = `CREATE TABLE post (a int, b int, title text, PRIMARY KEY (a, b), UNIQUE (a, title));
CREATE TABLE tag (a int, label text, UNIQUE (a, label));
CREATE TABLE author (id int PRIMARY KEY);
CREATE TABLE note (author_id int, FOREIGN KEY (author_id) REFERENCES author (id));
`
	const after = `-- @rizome:renamed-from table:public.post
CREATE TABLE article (a int, b int,
  -- @rizome:renamed-from column:public.post.title
  headline text, PRIMARY KEY (a, b), UNIQUE (a, headline));
CREATE TABLE tag (a int,
  -- @rizome:renamed-from column:public.tag.label
  name text, UNIQUE (a, name));
CREATE TABLE author (id int PRIMARY KEY);
-- @rizome:renamed-from table:public.note
CREATE TABLE remark (author_id int, FOREIGN KEY (author_id) REFERENCES author (id));
`
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			r, db := unrecorded(t, v, after, before+`ALTER TABLE post ADD COLUMN by_hand int;
INSERT INTO post VALUES (1, 1, 'x', 7); INSERT INTO tag VALUES (1, 'y'); INSERT INTO author VALUES (1); INSERT INTO note VALUES (1)`)
			wantCounts(t, db, r.SQL, map[string]int{
				`SELECT count(*) FROM article WHERE headline = 'x' AND by_hand = 7`: 1,
				`SELECT count(*) FROM tag WHERE name = 'y'`:                         1,
				`SELECT count(*) FROM remark`:                                       1,
				`SELECT count(*) FROM pg_constraint WHERE conrelid IN ('article'::regclass, 'tag'::regclass, 'remark'::regclass) AND contype IN ('p', 'u', 'f')`: 4,
			})
		})
	}
}

func TestRenameLeavesHandMadeConstraints(t *testing.T) {
	const before = `CREATE TABLE author (id int PRIMARY KEY);
CREATE TABLE post (a int, b int, title text, PRIMARY KEY (a, b), UNIQUE (a, title), CONSTRAINT keep_me CHECK (a + b > 0));
CREATE TABLE tag (a int, b int, label text, UNIQUE (a, label));
ALTER TABLE post ADD CONSTRAINT post_check_hand CHECK (a <= b), ADD UNIQUE (b, title), ADD FOREIGN KEY (b) REFERENCES author (id);
ALTER TABLE tag ADD CONSTRAINT tag_check_hand CHECK (a <= b), ADD UNIQUE (b, label), ADD FOREIGN KEY (b) REFERENCES author (id);
INSERT INTO author VALUES (1); INSERT INTO post VALUES (1, 1, 'x'); INSERT INTO tag VALUES (1, 1, 'y');`
	const after = `CREATE TABLE author (id int PRIMARY KEY);
-- @rizome:renamed-from table:public.post
CREATE TABLE article (a int, b int,
  -- @rizome:renamed-from column:public.post.title
  headline text, PRIMARY KEY (a, b), UNIQUE (a, headline), CONSTRAINT keep_me CHECK (a + b > 0));
CREATE TABLE tag (a int, b int,
  -- @rizome:renamed-from column:public.tag.label
  name text, UNIQUE (a, name));
`
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			r, db := unrecorded(t, v, after, before)
			for _, bad := range []string{"_hand", "post_b_title_key", "post_b_fkey", "tag_b_label_key", "tag_b_fkey", "keep_me", "ADD CONSTRAINT", "DROP"} {
				if strings.Contains(r.SQL, bad) {
					t.Errorf("plan mentions %s:\n%s", bad, r.SQL)
				}
			}
			names := func(table string) string {
				return `SELECT count(*) FROM pg_constraint WHERE contype IN ('p', 'u', 'c', 'f') AND conrelid = '` + table + `'::regclass AND conname IN `
			}
			wantCounts(t, db, r.SQL, map[string]int{
				names("article") + `('post_check_hand', 'post_b_title_key', 'post_b_fkey', 'keep_me', 'article_pkey', 'article_a_headline_key')`: 6,
				names("tag") + `('tag_check_hand', 'tag_b_label_key', 'tag_b_fkey', 'tag_a_name_key')`:                                           4,
				`SELECT count(*) FROM pg_constraint WHERE contype IN ('p', 'u', 'c', 'f') AND conrelid = 'article'::regclass`:                    6,
				`SELECT count(*) FROM pg_constraint WHERE contype IN ('p', 'u', 'c', 'f') AND conrelid = 'tag'::regclass`:                        4,
			})
		})
	}
}

func TestRenameKeepsTriggerOnUnrecordedTarget(t *testing.T) {
	const function = `CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
`
	const before = function + `CREATE TABLE post (id int);
CREATE TRIGGER touched BEFORE UPDATE ON post FOR EACH ROW EXECUTE FUNCTION touch();`
	const after = function + `-- @rizome:renamed-from table:public.post
CREATE TABLE article (id int);
CREATE TRIGGER touched BEFORE UPDATE ON article FOR EACH ROW EXECUTE FUNCTION touch();`
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			r, db := unrecorded(t, v, after, before)
			if strings.Contains(r.SQL, "TRIGGER") {
				t.Errorf("plan touches the trigger:\n%s", r.SQL)
			}
			wantCounts(t, db, r.SQL, map[string]int{
				`SELECT count(*) FROM pg_trigger WHERE tgname = 'touched' AND tgrelid = 'article'::regclass`: 1,
			})
		})
	}
}
