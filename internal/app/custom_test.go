package app

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/changeset"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
)

func TestNativeForm(t *testing.T) {
	for sql, want := range map[string]string{
		"CREATE UNIQUE INDEX i ON t (a)":                  "CREATE INDEX",
		"create or replace view v as select 1":            "CREATE VIEW",
		"ALTER TABLE t ENABLE ROW LEVEL SECURITY":         "row level security",
		"ALTER TABLE t ADD CONSTRAINT c CHECK (a > 0)":    "ALTER TABLE ... ADD CONSTRAINT",
		"GRANT SELECT ON t TO r":                          "privileges",
		"SELECT create_distributed_table('t', 'a')":       "",
		"CREATE TEMP TABLE x (a int)":                     "",
		"UPDATE t SET a = 'create index'":                 "",
		"ALTER TABLE t ALTER COLUMN a SET STATISTICS 100": "",
	} {
		if got := nativeForm(sql); got != want {
			t.Errorf("%q: %q, want %q", sql, got, want)
		}
	}
}

func TestNativeWarnings(t *testing.T) {
	s := model.NewSchema()
	s.Nodes["custom:a"] = &model.Node{ID: "custom:a", Custom: &model.Custom{Apply: []string{"CREATE INDEX i ON t (a)"}}}
	s.Nodes["custom:b"] = &model.Node{ID: "custom:b", Custom: &model.Custom{Apply: []string{"CREATE INDEX j ON t (a)", "SELECT 1"}}}
	b := &Branch{Cur: &Loaded{Schema: s}, Own: []*changeset.Changeset{
		{File: "changes/x.change", Operation: &changeset.Operation{Name: "one", SQL: "GRANT SELECT ON t TO r"}},
		{File: "changes/y.change", Operation: &changeset.Operation{Name: "two", SQL: "UPDATE t SET a = 1"}},
	}}
	got := nativeWarnings(b, []graph.Change{{ID: "custom:a"}, {ID: "custom:b"}})
	if len(got) != 2 || got[0].Node != "custom:a" || got[1].Msg != "operation one only does what a state file can: privileges" ||
		!slices.Equal(codes(got), []string{CodeNativeForm, CodeNativeForm}) {
		t.Fatal(got)
	}
}

func TestCustomSteps(t *testing.T) {
	old := map[string]postgres.CustomRecord{
		"custom:a": {Apply: []string{"a1"}, Remove: []string{"-a"}},
		"custom:b": {Apply: []string{"b1"}, Remove: []string{"-b"}, Inputs: map[string]string{"custom:a": "x"}},
	}
	got := customSteps(old, nil, nil, customFacts{})
	if len(got.errs) > 0 || !slices.Equal(got.removes, []string{"-b", "-a"}) || len(got.hazards) != 2 {
		t.Fatalf("remove dependents first: %+v", got)
	}
	next := map[string]postgres.CustomRecord{"custom:a": {Apply: []string{"a2"}}}
	delete(old, "custom:b")
	got = customSteps(old, next, []string{"custom:a"}, customFacts{})
	if !slices.Equal(got.removes, []string{"-a"}) || !slices.Equal(got.applies, []string{"a2"}) {
		t.Fatalf("changed: %+v", got)
	}
	old["custom:a"] = postgres.CustomRecord{Apply: []string{"a1"}}
	if got = customSteps(old, next, []string{"custom:a"}, customFacts{}); len(got.errs) != 1 || got.errs[0].Code != CodeNoRemove {
		t.Fatalf("no remove: %+v", got)
	}
	next["custom:a"] = postgres.CustomRecord{Apply: []string{"a1"}, Remove: []string{"-a"}}
	if got = customSteps(old, next, []string{"custom:a"}, customFacts{}); len(got.errs)+len(got.applies)+len(got.removes) != 0 {
		t.Fatalf("adding remove runs nothing: %+v", got)
	}
}

const tagCheck = `SELECT d FROM (SELECT obj_description(to_regclass('public.account')) AS d) x WHERE d IS NOT NULL`

func tagCustom(apply, extra string) string {
	return "custom \"tag\" {\n  uses   = [\"table:public.account\"]\n  apply  = \"" + apply + "\"\n  check  = \"" + tagCheck + "\"\n" + extra + "}\n"
}

const (
	tagOne    = "COMMENT ON TABLE account IS 'one'"
	tagTwo    = "COMMENT ON TABLE account IS 'two'"
	tagRemove = "  remove = \"COMMENT ON TABLE account IS NULL\"\n"
	comment   = "SELECT count(*)::int FROM pg_description WHERE description = "
	recorded  = "SELECT count(*)::int FROM rizome_migration.node_state WHERE node_id = 'custom:tag'"
)

func codes(errs model.Errors) []string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Code)
	}
	return out
}

func applyOK(t *testing.T, p *Project, o PlanOptions) *ApplyResult {
	t.Helper()
	r, errs := p.Apply(context.Background(), o, "test")
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
		t.Fatalf("apply: %v %+v", errs, r)
	}
	return r
}

func applyBlocked(t *testing.T, p *Project, o PlanOptions, code string) *ApplyResult {
	t.Helper()
	r, errs := p.Apply(context.Background(), o, "test")
	if len(errs) > 0 || r.Applied || !slices.Contains(codes(r.Errors), code) {
		t.Fatalf("want %s: %v %+v", code, errs, r)
	}
	return r
}

func TestCustomNode(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) { customNode(t, v) })
	}
}

func customNode(t *testing.T, v string) {
	ctx := context.Background()
	_, root := repoProject(t, "", map[string]string{"schema/account.sql": "CREATE TABLE account (id int);\n",
		"schema/tag.custom": tagCustom(tagOne, "")})
	p := opened(t, root)
	url := targetDB(t, v)
	o := PlanOptions{DB: url, AllowHazards: []string{hazardHandWrittenSQL}}

	blocked := applyBlocked(t, p, PlanOptions{DB: url}, CodeHazard)
	if !handWritten(&blocked.PlanResult) || !strings.Contains(blocked.SQL, tagOne) ||
		count(t, url, "SELECT count(*)::int FROM pg_class WHERE relname = 'account'") != 0 {
		t.Fatalf("unapproved SQL: %+v", blocked)
	}
	applyOK(t, p, o)
	if count(t, url, comment+"'one'") != 1 || count(t, url, recorded) != 1 {
		t.Fatal("not applied and recorded")
	}
	again := applyOK(t, p, PlanOptions{DB: url})
	if len(again.Changes) != 0 || !again.Plan.Empty() || len(again.Drift) != 0 {
		t.Fatalf("rerun: %+v", again)
	}

	execSQL(t, url, "COMMENT ON TABLE account IS 'by hand'")
	drifted := applyBlocked(t, p, o, CodeDrift)
	if drifted.Drift[0].Node != "custom:tag" {
		t.Fatal(drifted.Drift)
	}
	st, errs := p.Status(ctx, url, "")
	if len(errs) > 0 || len(st.Drift) != 1 {
		t.Fatal(errs, st)
	}
	execSQL(t, url, "COMMENT ON TABLE account IS NULL")
	forced, errs := p.Plan(ctx, PlanOptions{DB: url, Force: true})
	if len(errs) > 0 || forced.Drift[0].Live != "-" || !strings.Contains(forced.SQL, tagOne) || !slices.Equal(codes(forced.Errors), []string{CodeHazard}) {
		t.Fatalf("force needs approval for custom SQL: %v %+v", errs, forced)
	}
	execSQL(t, url, "COMMENT ON TABLE account IS 'one'")

	put(t, root, "schema/tag.custom", tagCustom(tagTwo, ""))
	applyBlocked(t, p, o, CodeNoRemove)
	put(t, root, "schema/tag.custom", tagCustom(tagOne, tagRemove))
	if r := applyOK(t, p, PlanOptions{DB: url}); !r.Plan.Empty() || len(r.Changes) != 1 {
		t.Fatalf("adding remove only records: %+v", r.Plan)
	}
	put(t, root, "schema/tag.custom", tagCustom(tagTwo, tagRemove))
	r := applyOK(t, p, o)
	if count(t, url, comment+"'two'") != 1 || strings.Index(r.SQL, "IS NULL") > strings.Index(r.SQL, "'two'") {
		t.Fatalf("remove then apply: %s", r.SQL)
	}

	put(t, root, "schema/other.sql", "CREATE TABLE other (id int);\n")
	put(t, root, "schema/bad.custom", "custom \"bad\" {\n apply = \"SELECT 1\"\n check = \"SELECT 1 WHERE false\"\n}\n")
	applyBlocked(t, p, o, postgres.CodeCustomCheck)
	put(t, root, "schema/bad.custom", "custom \"bad\" {\n apply = \"SELECT pg_sleep(30)\"\n check = \"SELECT 1 WHERE false\"\n}\n")
	short, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if res, errs := p.Apply(short, o, "test"); len(errs) == 0 && res.Applied {
		t.Fatal("interrupted apply reported success")
	}
	if count(t, url, "SELECT count(*)::int FROM pg_class WHERE relname = 'other'") != 0 ||
		count(t, url, "SELECT count(*)::int FROM rizome_migration.node_state WHERE node_id IN ('custom:bad', 'table:public.other')") != 0 {
		t.Fatal("a failed or interrupted apply left something behind")
	}
	put(t, root, "schema/bad.custom", "custom \"bad\" {\n apply = \"CREATE TABLE nowhere.t (a int)\"\n check = \"SELECT 1 WHERE false\"\n}\n")
	applyBlocked(t, p, o, CodeApplyFailed)
	put(t, root, "schema/bad.custom", "")
	put(t, root, "schema/other.sql", "")

	put(t, root, "profiles/plain.profile", "profile \"plain\" {\n  revision = 1\n  nodes    = [\"table:public.account\", \"column:public.account.id\"]\n}\n")
	without, errs := p.Plan(ctx, PlanOptions{DB: url, DesiredOptions: DesiredOptions{Profile: "plain"}})
	if len(errs) > 0 || !strings.Contains(without.SQL, "IS NULL") || !slices.Contains(codes(without.Errors), CodeHazard) {
		t.Fatalf("a profile without the node removes it: %v %+v", errs, without)
	}

	bundled(t, p, root, v)

	put(t, root, "schema/tag.custom", "")
	applyOK(t, p, o)
	if count(t, url, comment+"'two'") != 0 || count(t, url, recorded) != 0 {
		t.Fatal("not removed")
	}
}

func bundled(t *testing.T, p *Project, root, v string) {
	t.Helper()
	ctx := context.Background()
	put(t, root, "profiles/all.profile", "profile \"all\" {\n  revision = 1\n  nodes    = [\"table:public.account\", \"column:public.account.id\", \"custom:tag\"]\n}\n")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-m", "two")
	ver, errs := p.CreateVersion(ctx, "all", "1.0.0")
	if len(errs) > 0 || ver.Nodes["custom:tag"] == "" {
		t.Fatal(errs, ver)
	}
	key, pub, errs := Keygen(t.TempDir() + "/sign")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	dir, errs := p.Bundle(ctx, BundleOptions{Version: ver.Name, Key: key, Out: t.TempDir()})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	bp := opened(t, dir)
	bp.UseCache(t.TempDir())
	other := targetDB(t, v)
	applyOK(t, bp, PlanOptions{DB: other, AllowHazards: []string{hazardHandWrittenSQL}, DesiredOptions: DesiredOptions{Bundle: dir, PubKey: pub}})
	if count(t, other, comment+"'two'") != 1 {
		t.Fatal("the bundle did not carry the custom node")
	}
}
