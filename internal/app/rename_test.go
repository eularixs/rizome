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
