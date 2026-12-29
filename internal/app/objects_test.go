package app

import (
	"context"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/core/state"
	"github.com/eularixs/rizome/internal/core/version"
)

func objectsSQL(t *testing.T, replace ...string) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/objects/schema/objects.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for i := 0; i < len(replace); i += 2 {
		if !strings.Contains(s, replace[i]) {
			t.Fatalf("fixture has no %q", replace[i])
		}
		s = strings.Replace(s, replace[i], replace[i+1], 1)
	}
	return s
}

func objectsProject(t *testing.T) (*Project, func(string)) {
	t.Helper()
	dir := t.TempDir()
	if _, errs := Init(InitOptions{Dir: dir}); len(errs) > 0 {
		t.Fatal(errs)
	}
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.UseScratch(scratch(t, "18"))
	p.UseScratch(scratch(t, "14"))
	return p, func(text string) {
		t.Helper()
		f := filepath.Join(dir, "schema", "objects.sql")
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func applyAll(t *testing.T, p *Project, url string) *ApplyResult {
	t.Helper()
	ctx := context.Background()
	r, errs := p.Apply(ctx, PlanOptions{DB: url, AllowHazards: []string{"all"}}, "test")
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
		var sql string
		if r != nil {
			sql = r.SQL
			errs = append(errs, r.Errors...)
		}
		t.Fatalf("apply: %v\n%s", errs, sql)
	}
	pr, errs := p.Plan(ctx, PlanOptions{DB: url})
	if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Drift) > 0 || len(pr.Changes) > 0 || !pr.Plan.Empty() {
		t.Fatalf("after apply: %v %v drift %v changes %v\n%s", errs, pr.Errors, pr.Drift, pr.Changes, pr.SQL)
	}
	return r
}

func mustExec(t *testing.T, db *sql.DB, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func text(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	var s string
	if err := db.QueryRow(query).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s
}

func hazardTypes(r *ApplyResult) []string {
	var out []string
	for _, h := range r.Plan.Hazards {
		out = append(out, h.Type)
	}
	return out
}

func TestObjectsLifecycle(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p, write := objectsProject(t)
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()

			write(objectsSQL(t))
			applyAll(t, p, url)
			mustExec(t, db,
				`INSERT INTO customer (address) VALUES ('a@b.test')`,
				`INSERT INTO invoice (customer_id, total, status) VALUES (1, 2000, 'paid')`,
				`REFRESH MATERIALIZED VIEW customer_total`)

			changed := []string{
				`('draft', 'paid', 'it''s late')`, `('new', 'draft', 'paid', 'void', 'it''s late', 'last')`,
				`status order_status NOT NULL DEFAULT 'draft',`, `status order_status NOT NULL DEFAULT 'void',`,
				`DEFAULT 'none@example.test'`, `DEFAULT 'nobody@example.test'`,
				`CONSTRAINT email_short CHECK (length(VALUE) < 200);`, `CONSTRAINT email_short CHECK (length(VALUE) < 100)
  CONSTRAINT email_dot CHECK (VALUE ~ '\.');`,
				`INCREMENT BY 5`, `INCREMENT BY 10`,
				`CREATE SEQUENCE ticket_no;`, `CREATE SEQUENCE ticket_no AS integer;`,
				`SELECT customer_id, status, sum(total) AS total`, `SELECT customer_id, status, sum(total) * 2 AS total`,
				`AND status = 'paid';`, `AND status = 'void';`,
			}
			write(objectsSQL(t, changed...))
			r := applyAll(t, p, url)
			if !r.Plan.Steps[0].Before || r.Plan.Steps[0].Node != "enum:public.order_status" || len(r.Plan.Steps) != 2 {
				t.Fatalf("enum labels must be a step before the transaction:\n%s", r.SQL)
			}
			if !slices.Contains(hazardTypes(r), "IMPACTS_DATABASE_PERFORMANCE") || slices.Contains(hazardTypes(r), "ENUM_REPLACED") {
				t.Fatalf("hazards %v", hazardTypes(r))
			}
			if got := text(t, db, `SELECT enum_range(NULL::order_status)::text`); got != `{new,draft,paid,void,"it's late",last}` {
				t.Fatalf("labels %s", got)
			}
			if got := text(t, db, `SELECT total::text FROM customer_total`); got != "4000.00" {
				t.Fatalf("matview %s", got)
			}

			drifts := map[string][2]string{
				"enum:public.order_status":                  {`ALTER TYPE order_status ADD VALUE 'hand'`, ""},
				"domain:public.email":                       {`ALTER DOMAIN email SET DEFAULT 'x@y.z'`, `ALTER DOMAIN email SET DEFAULT 'nobody@example.test'`},
				"sequence:public.ticket_no":                 {`ALTER SEQUENCE ticket_no INCREMENT BY 3`, `ALTER SEQUENCE ticket_no INCREMENT BY 1`},
				"matview:public.customer_total":             {`DROP MATERIALIZED VIEW customer_total CASCADE; CREATE MATERIALIZED VIEW customer_total AS SELECT 1::bigint AS customer_id`, ""},
				"procedure:public.archive_invoices(bigint)": {`CREATE OR REPLACE PROCEDURE archive_invoices(before_id bigint) LANGUAGE plpgsql AS 'BEGIN NULL; END'`, ""},
				"index:public.customer_total_key":           {`DROP INDEX customer_total_key`, `CREATE UNIQUE INDEX customer_total_key ON customer_total (customer_id, status)`},
			}
			for _, id := range []string{"domain:public.email", "sequence:public.ticket_no", "index:public.customer_total_key"} {
				mustExec(t, db, drifts[id][0])
				pr, errs := p.Plan(ctx, PlanOptions{DB: url})
				if len(errs) > 0 || len(pr.Drift) != 1 || pr.Drift[0].Node != id {
					t.Fatalf("%s drift: %v %+v", id, errs, pr.Drift)
				}
				mustExec(t, db, drifts[id][1])
			}
			other := targetDB(t, v)
			db2, _ := sql.Open("pgx/v5", other)
			defer db2.Close()
			applyAll(t, p, other)
			for _, id := range []string{"enum:public.order_status", "procedure:public.archive_invoices(bigint)", "matview:public.customer_total"} {
				mustExec(t, db2, drifts[id][0])
				pr, errs := p.Plan(ctx, PlanOptions{DB: other})
				if len(errs) > 0 || !slices.ContainsFunc(pr.Drift, func(d state.DriftItem) bool { return d.Node == id }) {
					t.Fatalf("%s drift: %v %+v", id, errs, pr.Drift)
				}
			}
			pulled, errs := p.Pull(ctx, other, false)
			if len(errs) > 0 || len(pulled.Changed) == 0 {
				t.Fatalf("pull drift: %v %+v", errs, pulled)
			}
			if again, errs := p.Pull(ctx, other, false); len(errs) > 0 || len(again.Changed) != 0 {
				t.Fatalf("second pull changed %v (%v)", again.Changed, errs)
			}

			replaced := changed[2:]
			reordered := objectsSQL(t, append([]string{`('draft', 'paid', 'it''s late')`, `('void', 'draft', 'paid')`}, replaced...)...)
			write(reordered)
			mustExec(t, db, `INSERT INTO invoice (id, customer_id, total, status) VALUES (7, 1, 1, 'it''s late')`)
			fail, errs := p.Apply(ctx, PlanOptions{DB: url, AllowHazards: []string{"all"}}, "test")
			if len(errs) > 0 || fail.Applied || len(fail.Errors) != 1 || fail.Errors[0].Code != CodeApplyFailed || !strings.Contains(fail.Errors[0].Msg, "it's late") {
				t.Fatalf("removed label in use: %v %+v", errs, fail)
			}
			if got := text(t, db, `SELECT enum_range(NULL::order_status)::text`); got != `{new,draft,paid,void,"it's late",last}` {
				t.Fatalf("not rolled back: %s", got)
			}
			mustExec(t, db, `DELETE FROM invoice WHERE id = 7`)
			r = applyAll(t, p, url)
			if !slices.Contains(hazardTypes(r), "ENUM_REPLACED") {
				t.Fatalf("hazards %v\n%s", hazardTypes(r), r.SQL)
			}
			if got := text(t, db, `SELECT enum_range(NULL::order_status)::text || ' ' || (SELECT status FROM invoice)`); got != `{void,draft,paid} paid` {
				t.Fatalf("after replace: %s", got)
			}

			write(`CREATE TABLE customer (
  id bigserial PRIMARY KEY,
  address text,
  history text[] NOT NULL DEFAULT '{}'
);
CREATE TABLE invoice (
  id bigint PRIMARY KEY,
  customer_id bigint NOT NULL REFERENCES customer (id),
  status text NOT NULL DEFAULT 'draft',
  total numeric(12, 2) NOT NULL
);
`)
			r = applyAll(t, p, url)
			if !slices.Contains(hazardTypes(r), "DELETES_DATA") {
				t.Fatalf("sequence drop hazards %v", hazardTypes(r))
			}
			left := text(t, db, `SELECT count(*)::text FROM (
				SELECT typname FROM pg_type WHERE typtype IN ('e', 'd') AND typnamespace = 'public'::regnamespace
				UNION ALL SELECT relname FROM pg_class WHERE relkind IN ('m', 'v') AND relnamespace = 'public'::regnamespace
				UNION ALL SELECT proname FROM pg_proc WHERE pronamespace = 'public'::regnamespace
				UNION ALL SELECT relname FROM pg_class WHERE relkind = 'S' AND relname IN ('invoice_no', 'ticket_no')) x`)
			if left != "0" {
				t.Fatalf("%s objects left", left)
			}
		})
	}
}

func TestObjectsPullRoundTrip(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			mustExec(t, db, objectsSQL(t),
				`CREATE TYPE pair AS (a int, b int)`,
				`CREATE TYPE span AS RANGE (subtype = int4)`,
				`CREATE TABLE parts (a int) PARTITION BY RANGE (a)`,
				`CREATE TABLE parts_1 PARTITION OF parts FOR VALUES FROM (0) TO (1)`,
				`CREATE POLICY mine ON customer USING (true)`,
				`CREATE RULE keep AS ON DELETE TO customer DO INSTEAD NOTHING`,
				`CREATE AGGREGATE total_of (int) (sfunc = int4pl, stype = int)`)
			p, _ := objectsProject(t)
			r, errs := p.Pull(ctx, url, false)
			if len(errs) > 0 || r.Baseline == "" {
				t.Fatalf("pull: %v %+v", errs, r)
			}
			var warned []string
			for _, w := range r.Warnings {
				if w.Code == "UNSUPPORTED_OBJECT" {
					warned = append(warned, w.Msg)
				}
			}
			all := strings.Join(warned, "\n")
			for _, want := range []string{"composite type public.pair", "range type public.span",
				"partition public.parts_1", "rule keep", "aggregate total_of"} {
				if !strings.Contains(all, want) {
					t.Errorf("no warning for %s in\n%s", want, all)
				}
			}
			for _, f := range []string{"types/order_status.sql", "domains/email.sql", "sequences/invoice_no.sql",
				"matviews/customer_total.sql", "procedures/archive_invoices.sql"} {
				if _, err := os.Stat(filepath.Join(p.Dir, "schema", f)); err != nil {
					t.Error(err)
				}
			}
			if again, errs := p.Pull(ctx, url, false); len(errs) > 0 || len(again.Changed) != 0 {
				t.Fatalf("second pull changed %v (%v)", again.Changed, errs)
			}
			src, write := objectsProject(t)
			write(objectsSQL(t) + "CREATE POLICY mine ON customer USING (true);\nCREATE TABLE parts (a int) PARTITION BY RANGE (a);\n")
			want, errs := src.Load(ctx, src.WorkingTree())
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			got, errs := p.Load(ctx, p.WorkingTree())
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			if diff := graph.Diff(want.Tree, got.Tree); len(diff) > 0 {
				t.Errorf("pulled files differ from the source: %+v", diff)
			}
			a, errs := p.Apply(ctx, PlanOptions{DB: url}, "test")
			if len(errs) > 0 || len(a.Errors) > 0 || !a.Plan.Empty() {
				t.Fatalf("adopt: %v %v\n%s", errs, a.Errors, a.SQL)
			}
		})
	}
}

func TestObjectsRenderAndRefusals(t *testing.T) {
	ctx := context.Background()
	p, write := objectsProject(t)
	write(objectsSQL(t))
	for format, want := range map[string]string{
		"sql": "CREATE MATERIALIZED VIEW customer_total", "hcl": `sequence "public.invoice_no"`,
		"mermaid-erd": "INVOICE {", "mermaid-graph": "enum order_status",
	} {
		out, errs := p.Render(ctx, format, "")
		if len(errs) > 0 || !strings.Contains(out, want) {
			t.Errorf("render %s: %v\n%s", format, errs, out)
		}
	}
	if c, errs := p.Show(ctx, "matview:public.customer_total"); len(errs) > 0 || !strings.Contains(c.SQL, "MATERIALIZED") {
		t.Errorf("show: %v %+v", errs, c)
	}
	old, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, c := range []struct{ code, from, to string }{
		{"DOMAIN_TYPE_CHANGED", `CREATE DOMAIN positive_amount AS numeric(12, 2)`, `CREATE DOMAIN positive_amount AS numeric(14, 2)`},
		{"ENUM_IN_DOMAIN", `CREATE DOMAIN email AS text`, `CREATE DOMAIN paid_status AS order_status;
CREATE DOMAIN email AS text`},
	} {
		write(objectsSQL(t, c.from, c.to))
		cur, errs := p.Load(ctx, p.WorkingTree())
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		from := old.Schema
		if c.code == "ENUM_IN_DOMAIN" {
			from = cur.Schema
			write(objectsSQL(t, c.from, c.to, `'draft', 'paid', 'it''s late'`, `'paid', 'draft'`))
			if cur, errs = p.Load(ctx, p.WorkingTree()); len(errs) > 0 {
				t.Fatal(errs)
			}
		}
		if _, errs := p.PlanTrees(ctx, from, cur.Schema); len(errs) != 1 || errs[0].Code != c.code {
			t.Errorf("want %s, got %v", c.code, errs)
		}
	}
}

func TestBaseAcceptsNodeAlreadyAtDesired(t *testing.T) {
	d := &Desired{Hashes: map[string]string{"enum:public.s": "new"}, Loaded: &Loaded{Versions: []*version.Version{
		{Name: "main/1.0.0", Nodes: map[string]string{"enum:public.s": "old"}}}}}
	ts := state.TargetState{Version: "main/1.0.0"}
	p := &Project{}
	for hash, want := range map[string]int{"old": 0, "new": 0, "other": 1} {
		stored := map[string]state.NodeState{"enum:public.s": {Hash: hash}}
		if errs := p.baseErrors(d, stored, ts, PlanOptions{}); len(errs) != want {
			t.Errorf("%s: %v", hash, errs)
		}
	}
}

const billingSQL = `CREATE SCHEMA billing;
CREATE TYPE billing.state AS ENUM ('open', 'closed');
CREATE DOMAIN billing.code AS varchar(8) COLLATE "C";
CREATE SEQUENCE billing.no;
CREATE TABLE billing.doc (id int PRIMARY KEY DEFAULT nextval('billing.no'), state billing.state NOT NULL DEFAULT 'open', code billing.code,
  CONSTRAINT doc_open CHECK (state <> 'closed' OR code IS NOT NULL));
CREATE INDEX doc_open_code ON billing.doc (code) WHERE state = 'open';
CREATE MATERIALIZED VIEW billing.per_state AS SELECT state, count(*) AS n FROM billing.doc GROUP BY state;
-- @rizome:online
CREATE INDEX per_state_key ON billing.per_state (state);
CREATE PROCEDURE billing.close_all(s billing.state) LANGUAGE sql BEGIN ATOMIC UPDATE billing.doc SET state = s WHERE code IS NOT NULL; END;
DO_NOT
`

func TestObjectsInSchemaOnExistingTarget(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p, write := objectsProject(t)
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			mustExec(t, db, `DO $r$ BEGIN CREATE ROLE app_reader NOLOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $r$`)

			write("CREATE TABLE seed (a int);\n")
			applyAll(t, p, url)
			schema := strings.Replace(billingSQL, "DO_NOT\n", "REVOKE ALL ON PROCEDURE billing.close_all(billing.state) FROM PUBLIC;\nCREATE TABLE seed (a int);\n", 1)
			write(schema)
			applyAll(t, p, url)
			canRun := `SELECT has_function_privilege('app_reader', 'billing.close_all(billing.state)', 'EXECUTE')::text`
			if got := text(t, db, canRun); got != "false" {
				t.Fatalf("revoke not applied: %s", got)
			}
			mustExec(t, db, `INSERT INTO billing.doc (code) VALUES ('a')`, `INSERT INTO seed VALUES (1)`)

			schema = strings.Replace(schema, "FROM PUBLIC;\n", "FROM PUBLIC;\nGRANT EXECUTE ON ROUTINE billing.close_all(billing.state) TO app_reader;\n", 1)
			schema = strings.Replace(schema, "('open', 'closed')", "('closed', 'open', 'void')", 1)
			write(schema)
			r := applyAll(t, p, url)
			if !slices.Contains(hazardTypes(r), "ENUM_REPLACED") || !slices.Contains(hazardTypes(r), "INDEX_GAP") {
				t.Fatalf("hazards %v\n%s", hazardTypes(r), r.SQL)
			}
			if got := text(t, db, canRun) + text(t, db, `SELECT state::text FROM billing.doc`); got != "trueopen" {
				t.Fatalf("after replace: %s", got)
			}

			failing := strings.Replace(schema, "'void')", "'void', 'held')", 1)
			failing = strings.Replace(failing, "CREATE TABLE seed (a int);", "CREATE TABLE seed (a int, b int NOT NULL);", 1)
			write(failing)
			res, errs := p.Apply(ctx, PlanOptions{DB: url, AllowHazards: []string{"all"}}, "test")
			if len(errs) > 0 || res.Applied || len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Msg, "enum labels added before it stay") {
				t.Fatalf("failing apply: %v %+v", errs, res)
			}
			pr, errs := p.Plan(ctx, PlanOptions{DB: url})
			if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Drift) > 0 {
				t.Fatalf("after failed apply: %v %v %v", errs, pr.Errors, pr.Drift)
			}
			if slices.ContainsFunc(pr.Changes, func(c graph.Change) bool { return c.ID == "enum:billing.state" }) {
				t.Fatalf("enum step was not recorded: %+v", pr.Changes)
			}
			write(strings.Replace(schema, "'void')", "'void', 'held')", 1))
			applyAll(t, p, url)

			pulledProject, _ := objectsProject(t)
			if r, errs := pulledProject.Pull(ctx, url, false); len(errs) > 0 || r.Baseline == "" {
				t.Fatalf("pull: %v %+v", errs, r)
			}
			if r, errs := pulledProject.Pull(ctx, url, false); len(errs) > 0 || len(r.Changed) != 0 {
				t.Fatalf("second pull changed %v (%v)", r.Changed, errs)
			}
		})
	}
}

func TestObjectsVersionAndBundle(t *testing.T) {
	ctx := context.Background()
	p, write := objectsProject(t)
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		c.Dir = p.Dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-q", "-m", "empty")
	dir0, err := filepath.EvalSymlinks(p.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var errs model.Errors
	p, errs = Open(dir0, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.UseScratch(scratch(t, "18"))
	p.UseScratch(scratch(t, "14"))
	write(objectsSQL(t))
	if _, errs := p.Change(ctx, ChangeOptions{Intent: "objects", Ref: "HEAD"}); len(errs) > 0 {
		t.Fatal(errs)
	}
	chk, errs := p.Check(ctx, CheckOptions{Ref: "HEAD"})
	if len(errs) > 0 || len(chk.Errors) > 0 {
		t.Fatalf("check: %v %v", errs, chk.Errors)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "objects")
	if _, errs := p.CreateVersion(ctx, "base", "1.0.0"); len(errs) > 0 {
		t.Fatal(errs)
	}
	key, pub, errs := Keygen(filepath.Join(t.TempDir(), "k"))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	dir, errs := p.Bundle(ctx, BundleOptions{Version: "base/1.0.0", Out: t.TempDir(), Key: key})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	b, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	b.UseScratch(scratch(t, "18"))
	b.UseScratch(scratch(t, "14"))
	b.UseCache(t.TempDir())
	url := targetDB(t, "14")
	r, errs := b.Apply(ctx, PlanOptions{DB: url, DesiredOptions: DesiredOptions{Bundle: dir, PubKey: pub}, AllowHazards: []string{"all"}}, "test")
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
		t.Fatalf("bundle apply: %v %+v", errs, r)
	}

	write(objectsSQL(t, "DELETE FROM invoice WHERE id < before_id", "DELETE FROM invoice WHERE nope < before_id"))
	git("add", "-A")
	git("commit", "-q", "-m", "broken")
	if _, errs := p.CreateVersion(ctx, "base", "1.0.1"); len(errs) == 0 || errs[0].Code != CodeVerifyFail ||
		errs[0].Node != "procedure:public.archive_invoices(bigint)" {
		t.Fatalf("plpgsql_check on a procedure: %v", errs)
	}
}

func TestObjectsPlanEdges(t *testing.T) {
	ctx := context.Background()
	p, write := objectsProject(t)
	load := func(text string) *Loaded {
		t.Helper()
		write(text)
		l, errs := p.Load(ctx, p.WorkingTree())
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		return l
	}
	for name, c := range map[string][2]string{
		"foreign key between enum columns": {
			`CREATE TYPE s AS ENUM ('a', 'b'); CREATE TABLE r (s s PRIMARY KEY); CREATE TABLE t (s s REFERENCES r (s));`,
			`CREATE TYPE s AS ENUM ('b', 'a'); CREATE TABLE r (s s PRIMARY KEY); CREATE TABLE t (s s REFERENCES r (s));`},
		"enum dropped, column becomes text": {
			`CREATE TYPE s AS ENUM ('a'); CREATE TABLE t (s s DEFAULT 'a');`,
			`CREATE TABLE t (s text DEFAULT 'a');`},
		"labels removed, column becomes text": {
			`CREATE TYPE s AS ENUM ('a', 'b'); CREATE TABLE t (s s);`,
			`CREATE TYPE s AS ENUM ('a'); CREATE TABLE t (s text);`},
		"enum and domain dropped with their table": {
			`CREATE TYPE s AS ENUM ('a'); CREATE DOMAIN d AS s; CREATE TABLE t (s d);`,
			`CREATE TABLE u (a int);`},
		"label added to an empty enum": {
			`CREATE TYPE s AS ENUM ();`,
			`CREATE TYPE s AS ENUM ('a', 'b');`},
	} {
		from := load(c[0])
		to := load(c[1])
		if _, errs := p.PlanTrees(ctx, from.Schema, to.Schema); len(errs) > 0 {
			t.Errorf("%s: %v", name, errs)
		}
	}
}
