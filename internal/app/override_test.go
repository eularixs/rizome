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
	if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Overrides) != 1 || !pr.Overrides[0].Used || !strings.Contains(pr.SQL, "UPDATE account") {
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
		strings.Contains(pr.SQL, "CASE WHEN") {
		t.Fatalf("not at base: %v %+v", errs, pr.Overrides)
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
