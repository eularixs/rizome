package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/changeset"
	"github.com/eularixs/rizome/internal/core/graph"
)

func TestOverrideStatements(t *testing.T) {
	got, err := postgres.OverrideStatements(`-- backfill first
UPDATE t SET note = 'commit; rollback; concurrently';
DO $$ BEGIN PERFORM 1; END $$;
CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT CASE WHEN true THEN 1 END; END;
SET LOCAL lock_timeout = '1s';
`)
	if err != nil || len(got) != 4 || !strings.HasPrefix(got[0], "UPDATE t") || !strings.HasSuffix(got[2], "END") {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range []string{
		"BEGIN; SELECT 1", "SELECT 1; COMMIT", "/* x */ end", "ROLLBACK", "abort", "SAVEPOINT a", "release savepoint a",
		"start transaction", "prepare transaction 'x'", "SET TRANSACTION READ ONLY", "set session characteristics as transaction read write",
		"CREATE INDEX CONCURRENTLY i ON t (a)", "DROP INDEX concurrently i", "", "-- nothing", "SELECT 'open",
	} {
		if s, err := postgres.OverrideStatements(bad); err == nil {
			t.Errorf("%q accepted: %q", bad, s)
		}
	}
}

const (
	overrideBase = "CREATE TABLE account (id int, age text);\n"
	overrideNext = "CREATE TABLE account (id int, age int);\n"
	rightSQL     = `ALTER TABLE account ALTER COLUMN age TYPE int USING CASE WHEN age = 'ten' THEN 10 ELSE age::int END;`
)

func overrideProject(t *testing.T) (*Project, string) {
	t.Helper()
	_, root := repoProject(t, "", map[string]string{"schema/account.sql": overrideBase})
	gitIn(t, root, "switch", "-c", "feature")
	put(t, root, "schema/account.sql", overrideNext)
	p := opened(t, root)
	ch, errs := p.Change(context.Background(), ChangeOptions{Intent: "age is a number"})
	if len(errs) > 0 || len(ch.Written) != 1 {
		t.Fatal(errs, ch)
	}
	return p, filepath.Join(root, ch.Written[0])
}

func setOverride(t *testing.T, file, sql string) {
	t.Helper()
	c, err := changeset.Parse("changes/"+filepath.Base(file), []byte(get(t, file)))
	if err != nil {
		t.Fatal(err)
	}
	c.Override = &changeset.Override{SQL: sql}
	if err := os.WriteFile(file, []byte(changeset.Format(c, "test")), 0o644); err != nil {
		t.Fatal(err)
	}
}

func baseTarget(t *testing.T, p *Project) string {
	t.Helper()
	url := targetDB(t, "14")
	r, errs := p.Apply(context.Background(), PlanOptions{DB: url, DesiredOptions: DesiredOptions{To: "main"}}, "test")
	if len(errs) > 0 || !r.Applied {
		t.Fatal(errs, r)
	}
	execSQL(t, url, "INSERT INTO account VALUES (1, 'ten'), (2, '7')")
	return url
}

func TestOverride(t *testing.T) {
	ctx := context.Background()
	p, file := overrideProject(t)
	setOverride(t, file, "    UPDATE account SET age = '10' WHERE age = 'ten';\n"+rightSQL+"\nCOMMENT ON TABLE account IS 'a ${x} %{y}'")

	if _, errs := p.Change(ctx, ChangeOptions{Update: true}); len(errs) > 0 {
		t.Fatal(errs)
	}
	c, err := changeset.Parse("changes/"+filepath.Base(file), []byte(get(t, file)))
	if err != nil || c.Override == nil || !strings.Contains(c.Override.SQL, rightSQL) || !strings.Contains(c.Override.SQL, "${x} %{y}") {
		t.Fatalf("change --update lost the override: %v %+v", err, c)
	}
	v, errs := p.Verify(ctx, "")
	if len(errs) > 0 || len(v.Errors) > 0 || !slices.Equal(v.Overrides, []string{"age-is-a-number"}) {
		t.Fatalf("verify: %v %+v", errs, v)
	}

	url := baseTarget(t, p)
	o := PlanOptions{DB: url, AllowHazards: []string{"all"}}
	pr, errs := p.Plan(ctx, o)
	if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Overrides) != 1 || !pr.Overrides[0].Used || !strings.Contains(pr.SQL, "UPDATE account") ||
		!handWritten(pr) {
		t.Fatalf("plan: %v %+v", errs, pr)
	}
	blocked, errs := p.Apply(ctx, PlanOptions{DB: url}, "test")
	if len(errs) > 0 || blocked.Applied || len(blocked.Errors) == 0 || blocked.Errors[0].Code != CodeHazard {
		t.Fatalf("hazards of the generated plan: %v %+v", errs, blocked)
	}
	res, errs := p.Apply(ctx, o, "test")
	if len(errs) > 0 || len(res.Errors) > 0 || !res.Applied {
		t.Fatalf("apply: %v %+v", errs, res)
	}
	if count(t, url, "SELECT sum(age)::int FROM account") != 17 {
		t.Fatal("the override did not run")
	}
	st, errs := p.Status(ctx, url, "age-is-a-number")
	if len(errs) > 0 || len(st.Drift) != 0 || len(st.Pending) != 0 || !st.Changeset.Applied {
		t.Fatalf("status: %v %+v", errs, st)
	}
}

func TestOverrideRefused(t *testing.T) {
	ctx := context.Background()
	p, file := overrideProject(t)
	url := baseTarget(t, p)
	o := PlanOptions{DB: url, AllowHazards: []string{"all"}}
	before, errs := p.Hashes(ctx, url)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	unchanged := func(what string) {
		t.Helper()
		after, _ := p.Hashes(ctx, url)
		if !slices.Equal(before, after) ||
			count(t, url, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'account' AND data_type = 'text'") != 1 ||
			count(t, url, "SELECT count(*) FROM account WHERE age = 'ten'") != 1 ||
			count(t, url, "SELECT count(*) FROM pg_tables WHERE tablename = 'extra'") != 0 {
			t.Fatal(what, "changed the target", before, after)
		}
	}
	for name, tc := range map[string]struct{ sql, verify, apply string }{
		"different type": {"ALTER TABLE account ALTER COLUMN age TYPE bigint USING 0", postgres.CodeOverride, postgres.CodeOverride},
		"extra object":   {rightSQL + "\nCREATE TABLE extra (id int);", postgres.CodeOverride, postgres.CodeOverride},
		"half way":       {"UPDATE account SET age = '1';\nSELECT 1/0;\n" + rightSQL, postgres.CodeOverride, CodeApplyFailed},
		"commit":         {rightSQL + "\nCOMMIT;", postgres.CodeOverride, postgres.CodeOverride},
		"two in one":     {"DO $$ BEGIN COMMIT; END $$;", postgres.CodeOverride, CodeApplyFailed},
	} {
		setOverride(t, file, tc.sql)
		v, errs := p.Verify(ctx, "")
		if len(errs) > 0 || len(v.Errors) == 0 || v.Errors[0].Code != tc.verify || len(v.Overrides) != 0 {
			t.Fatalf("%s: verify: %v %+v", name, errs, v)
		}
		r, errs := p.Apply(ctx, o, "test")
		if len(errs) > 0 || r.Applied || len(r.Errors) == 0 || r.Errors[0].Code != tc.apply {
			t.Fatalf("%s: apply: %v %+v", name, errs, r.Errors)
		}
		unchanged(name)
	}

	setOverride(t, file, rightSQL)
	execSQL(t, url, "UPDATE rizome_migration.node_state SET hash = 'other' WHERE node_id = 'column:public.account.age'")
	pr, errs := p.Plan(ctx, o)
	if len(errs) > 0 || len(pr.Overrides) != 1 || pr.Overrides[0].Used || !strings.Contains(pr.Overrides[0].Reason, "not at the base") ||
		strings.Contains(pr.SQL, "CASE WHEN") || handWritten(pr) {
		t.Fatalf("not at base: %v %+v", errs, pr.Overrides)
	}
	execSQL(t, url, "UPDATE account SET age = '10' WHERE age = 'ten'")
	res, errs := p.Apply(ctx, o, "test")
	if len(errs) > 0 || !res.Applied || len(res.Overrides) != 1 || res.Overrides[0].Used || strings.Contains(res.SQL, "CASE WHEN") {
		t.Fatalf("fall back apply: %v %+v", errs, res)
	}
}

const deletingSQL = "DELETE FROM account;\n" + rightSQL

func handWritten(r *PlanResult) bool {
	return r.Plan != nil && slices.ContainsFunc(r.Plan.Hazards, func(h postgres.Hazard) bool { return h.Type == hazardHandWrittenSQL })
}

func otherHazards(r *PlanResult) []string {
	var types []string
	for _, h := range r.Plan.Hazards {
		if h.Type != hazardHandWrittenSQL {
			types = append(types, h.Type)
		}
	}
	return types
}

func TestOverrideDeletesData(t *testing.T) {
	ctx := context.Background()
	p, file := overrideProject(t)
	url := baseTarget(t, p)
	setOverride(t, file, deletingSQL)

	v, errs := p.Verify(ctx, "")
	if len(errs) > 0 || len(v.Errors) > 0 || !slices.Equal(v.Overrides, []string{"age-is-a-number"}) {
		t.Fatalf("verify needs no approval: %v %+v", errs, v)
	}
	pr, errs := p.Plan(ctx, PlanOptions{DB: url})
	if len(errs) > 0 || !handWritten(pr) {
		t.Fatalf("plan: %v %+v", errs, pr)
	}
	o := PlanOptions{DB: url, AllowHazards: otherHazards(pr)}
	res, errs := p.Apply(ctx, o, "test")
	if len(errs) > 0 || res.Applied || len(res.Errors) != 1 || res.Errors[0].Code != CodeHazard ||
		!strings.HasPrefix(res.Errors[0].Msg, hazardHandWrittenSQL+": ") {
		t.Fatalf("without approval: %v %+v", errs, res)
	}
	if count(t, url, "SELECT count(*) FROM account") != 2 {
		t.Fatal("rows were deleted without approval")
	}
	o.AllowHazards = append(o.AllowHazards, hazardHandWrittenSQL)
	res, errs = p.Apply(ctx, o, "test")
	if len(errs) > 0 || len(res.Errors) > 0 || !res.Applied || count(t, url, "SELECT count(*) FROM account") != 0 {
		t.Fatalf("with approval: %v %+v", errs, res)
	}
}

func TestOverrideProductInstall(t *testing.T) {
	ctx := context.Background()
	_, root := repoProject(t, "", map[string]string{
		"schema/account.sql":    overrideBase,
		"profiles/main.profile": "profile \"main\" {\n  revision = 1\n  nodes = [\"*\"]\n}\n",
	})
	p := opened(t, root)
	f := productFixture{dir: t.TempDir(), billing: targetDB(t, "14")}
	key, pub, errs := Keygen(filepath.Join(f.dir, "k"))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	release := func(name, ver string) ProductOptions {
		t.Helper()
		if _, errs := p.CreateVersion(ctx, "main", ver); len(errs) > 0 {
			t.Fatal(errs)
		}
		if _, errs := p.Bundle(ctx, BundleOptions{Version: "main/" + ver, Out: filepath.Join(f.dir, "bundles", name), Key: key}); len(errs) > 0 {
			t.Fatal(errs)
		}
		put(t, f.dir, "products/shop/"+name+".hcl", "product \"shop\" {\n  release = \""+name+"\"\n\n  database \"billing\" {\n    bundle  = \"../../bundles/"+
			name+"/main-"+ver+".bundle\"\n    version = \"main/"+ver+"\"\n  }\n}\n")
		s := scratch(t, "14")
		cache := t.TempDir()
		return ProductOptions{Release: "shop/" + name, Dir: f.dir, PubKey: pub, DBs: []string{"billing=" + f.billing},
			Prepare: func(q *Project) {
				q.UseScratch(s)
				q.UseCache(cache)
			}}
	}
	first := release("one", "1.0.0")

	gitIn(t, root, "switch", "-c", "feature")
	put(t, root, "schema/account.sql", overrideNext)
	ch, errs := p.Change(ctx, ChangeOptions{Intent: "age is a number"})
	if len(errs) > 0 || len(ch.Written) != 1 {
		t.Fatal(errs, ch)
	}
	setOverride(t, filepath.Join(root, ch.Written[0]), deletingSQL)
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-m", "age")
	second := release("two", "1.1.0")

	r, errs := ProductInstall(ctx, first)
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Installed {
		t.Fatalf("first: %v %+v", errs, r)
	}
	execSQL(t, f.billing, "INSERT INTO account VALUES (1, 'ten'), (2, '7')")

	r, errs = ProductInstall(ctx, second)
	if len(errs) > 0 || r.Installed || len(r.Errors) == 0 || r.Databases[0].Check == nil || !handWritten(r.Databases[0].Check) {
		t.Fatalf("without approval: %v %+v", errs, r)
	}
	second.AllowHazards = otherHazards(r.Databases[0].Check)
	r, errs = ProductInstall(ctx, second)
	if len(errs) > 0 || r.Installed || len(r.Errors) != 1 || !strings.Contains(r.Errors[0].Msg, hazardHandWrittenSQL) {
		t.Fatalf("only the hand-written hazard left: %v %+v", errs, r)
	}
	if count(t, f.billing, "SELECT count(*) FROM account") != 2 {
		t.Fatal("rows were deleted without approval")
	}
	second.AllowHazards = []string{"all"}
	r, errs = ProductInstall(ctx, second)
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Installed || count(t, f.billing, "SELECT count(*) FROM account") != 0 {
		t.Fatalf("with approval: %v %+v", errs, r)
	}
}

func TestChooseOverride(t *testing.T) {
	c := &changeset.Changeset{Slug: "a", Override: &changeset.Override{SQL: "x"},
		Nodes: []changeset.NodeChange{{ID: "table:public.t", Base: "1", New: "2"}}}
	mine := graph.Change{ID: "table:public.t", Base: "1", New: "2", Op: "changed"}
	other := graph.Change{ID: "table:public.u", Base: "-", New: "3", Op: "created"}
	for name, tc := range map[string]struct {
		changes []graph.Change
		force   bool
		reason  string
	}{
		"used":    {changes: []graph.Change{mine}},
		"force":   {changes: []graph.Change{mine}, force: true, reason: "force always"},
		"pending": {changes: []graph.Change{mine, other}, reason: "other changes are pending"},
		"base":    {changes: []graph.Change{{ID: mine.ID, Base: "0", New: "2", Op: "changed"}}, reason: "not at the base"},
		"adopted": {changes: []graph.Change{{ID: mine.ID, Base: "1", New: "2", Op: "adopted"}}, reason: "already exists"},
	} {
		chosen, uses := chooseOverride([]*changeset.Changeset{c}, tc.changes, tc.force)
		if len(uses) != 1 || (chosen != nil) != (tc.reason == "") || uses[0].Used != (tc.reason == "") || !strings.Contains(uses[0].Reason, tc.reason) {
			t.Errorf("%s: %+v", name, uses)
		}
	}
}
