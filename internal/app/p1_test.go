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

	"github.com/eularixs/rizome/internal/core/changeset"
	"go.yaml.in/yaml/v3"
)

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	f := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func opened(t *testing.T, dir string) *Project {
	t.Helper()
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.UseScratch(scratch(t, "18"))
	p.UseScratch(scratch(t, "14"))
	return p
}

func emptyProject(t *testing.T) (string, *Project) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, errs := Init(InitOptions{Dir: dir}); len(errs) > 0 {
		t.Fatal(errs)
	}
	return dir, opened(t, dir)
}

func TestGateQueries(t *testing.T) {
	ctx := context.Background()
	url := targetDB(t, "14")
	for _, mode := range []string{"", "&default_query_exec_mode=simple_protocol"} {
		db, err := sql.Open("pgx/v5", url+mode)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS a (x int); CREATE SEQUENCE IF NOT EXISTS s;
CREATE OR REPLACE FUNCTION w() RETURNS boolean LANGUAGE sql AS 'INSERT INTO a VALUES (1) RETURNING true'`); err != nil {
			t.Fatal(err)
		}
		for query, want := range map[string]struct{ ok, err bool }{
			"SELECT true":                  {ok: true},
			"SELECT count(*) = 0 FROM a;":  {ok: true},
			"SELECT true -- trailing note": {ok: true},
			"SELECT false":                 {},
			"SELECT NULL::boolean":         {},
			"SELECT true WHERE false":      {},
			"SELECT 1":                     {},
			"SELECT 't'":                   {},
			"SELECT true, true":            {err: true},
			"VALUES (true), (true)":        {err: true},
			"SELECT nope FROM a":           {err: true},
			"SELECT w()":                   {err: true},
			"SELECT nextval('s') > 0":      {err: true},
			"WITH d AS (DELETE FROM a RETURNING 1) SELECT true":      {err: true},
			"INSERT INTO a VALUES (1) RETURNING true":                {err: true},
			"SELECT true; SELECT true":                               {err: true},
			"true); COMMIT; CREATE TABLE evil (x int); SELECT (true": {err: true},
			"COMMIT":                     {err: true},
			"DO $$ BEGIN COMMIT; END $$": {err: true},
			"SELECT set_config('transaction_read_only', 'off', false) = 'off' AND w()": {err: true},
		} {
			ok, err := gatePasses(ctx, db, query)
			if ok != want.ok || (err != nil) != want.err {
				t.Errorf("%q%s: ok %v, err %v", query, mode, ok, err)
			}
		}
		var n int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM a) + (SELECT count(*) FROM pg_class WHERE relname = 'evil')`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a gate wrote something: %d %v", n, err)
		}
	}
	db, _ := sql.Open("pgx/v5", url)
	defer db.Close()
	old := gateTimeout
	gateTimeout = "200ms"
	defer func() { gateTimeout = old }()
	if ok, err := gatePasses(ctx, db, "SELECT pg_sleep(5) IS NOT NULL"); ok || err == nil || !strings.Contains(err.Error(), "statement timeout") {
		t.Errorf("timeout: %v %v", ok, err)
	}
}

const gatedIndex = `-- @rizome:assert SELECT count(*) = count(DISTINCT email) FROM account
--   | two accounts share an email
CREATE UNIQUE INDEX account_email_idx ON account (email);
`

func TestGatesApplyAndBundle(t *testing.T) {
	ctx := context.Background()
	dir, p := emptyProject(t)
	put(t, dir, "profiles/main.profile", "profile \"main\" {\n  revision = 1\n  nodes = [\"*\"]\n}\n")
	put(t, dir, "schema/account.sql", "CREATE TABLE account (id int, email text);\n")
	url := targetDB(t, "14")
	db, _ := sql.Open("pgx/v5", url)
	defer db.Close()
	o := PlanOptions{DB: url, AllowHazards: []string{"all"}}
	if r, errs := p.Apply(ctx, o, "test"); len(errs) > 0 || !r.Applied {
		t.Fatalf("base apply: %v %+v", errs, r)
	}
	if _, err := db.Exec(`INSERT INTO account VALUES (1, 'a'), (2, 'a')`); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "schema/idx.sql", gatedIndex)

	before, errs := p.Hashes(ctx, url)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	pr, errs := p.Plan(ctx, o)
	if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Warnings) != 1 || pr.Warnings[0].Code != CodeGate ||
		pr.Warnings[0].Msg != "two accounts share an email" || len(pr.Gates) != 1 || pr.Gates[0].OK {
		t.Fatalf("plan: %v %+v", errs, pr)
	}
	indexes := func(db *sql.DB) int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM pg_indexes WHERE indexname = 'account_email_idx'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	r, errs := p.Apply(ctx, o, "test")
	if len(errs) > 0 || r.Applied || len(r.Errors) != 1 || r.Errors[0].Code != CodeGate || len(r.Warnings) != 0 {
		t.Fatalf("gated apply: %v %+v", errs, r)
	}
	after, _ := p.Hashes(ctx, url)
	if indexes(db) != 0 || !slices.Equal(before, after) {
		t.Fatalf("a failing gate changed the target: %d %v %v", indexes(db), before, after)
	}

	check, errs := p.Check(ctx, CheckOptions{NoPlan: true})
	if len(errs) > 0 || len(check.Gates) != 1 || check.Gates[0].Node != "index:public.account_email_idx" {
		t.Fatalf("check: %v %+v", errs, check.Gates)
	}
	ch, errs := p.Change(ctx, ChangeOptions{Intent: "unique email"})
	if len(errs) > 0 || len(ch.Written) != 1 {
		t.Fatalf("change: %v %+v", errs, ch)
	}
	cs, err := changeset.Load(os.DirFS(dir), "changes")
	if err != nil || len(cs) != 1 || len(cs[0].Gates) != 1 ||
		cs[0].Gates[0] != "SELECT count(*) = count(DISTINCT email) FROM account | two accounts share an email" {
		t.Fatalf("changeset gates: %v %+v", err, cs)
	}

	if _, errs := p.CreateVersion(ctx, "main", "1.0.0"); len(errs) > 0 {
		t.Fatal(errs)
	}
	key, pub, errs := Keygen(filepath.Join(t.TempDir(), "k"))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	bundle, errs := p.Bundle(ctx, BundleOptions{Version: "main/1.0.0", Out: t.TempDir(), Key: key})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	b := opened(t, bundle)
	b.UseCache(t.TempDir())
	bo := PlanOptions{DB: url, AllowHazards: []string{"all"}, DesiredOptions: DesiredOptions{Bundle: bundle, PubKey: pub}}
	r, errs = b.Apply(ctx, bo, "test")
	if len(errs) > 0 || r.Applied || len(r.Errors) != 1 || r.Errors[0].Code != CodeGate || indexes(db) != 0 {
		t.Fatalf("bundle gate: %v %+v", errs, r)
	}

	if _, err := db.Exec(`UPDATE account SET email = 'b' WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	r, errs = b.Apply(ctx, bo, "test")
	if len(errs) > 0 || !r.Applied || len(r.Gates) != 1 || !r.Gates[0].OK || indexes(db) != 1 {
		t.Fatalf("bundle apply: %v %+v", errs, r)
	}
	if pr, errs := p.Plan(ctx, o); len(errs) > 0 || len(pr.Gates) != 0 {
		t.Fatalf("unchanged node still gated: %v %+v", errs, pr.Gates)
	}

	fresh := targetDB(t, "14")
	r, errs = p.Apply(ctx, PlanOptions{DB: fresh, AllowHazards: []string{"all"}}, "test")
	if len(errs) > 0 || !r.Applied || len(r.Gates) != 0 {
		t.Fatalf("gate on a missing table: %v %+v", errs, r)
	}
}

func TestTriggerOrderWarning(t *testing.T) {
	ctx := context.Background()
	dir, _ := emptyProject(t)
	const head = `CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TABLE post (id int);
`
	trigger := func(name, when string) string {
		return "CREATE TRIGGER " + name + " " + when + " ON post FOR EACH ROW EXECUTE FUNCTION touch();\n"
	}
	gitIn(t, dir, "init", "-q", "-b", "main")
	put(t, dir, "schema/t.sql", head+trigger("a_first", "BEFORE UPDATE")+trigger("m_mid", "BEFORE INSERT OR UPDATE")+trigger("other", "AFTER UPDATE"))
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	p := opened(t, dir)

	put(t, dir, "schema/t.sql", head+trigger("z_last", "BEFORE UPDATE")+trigger("m_mid", "BEFORE INSERT OR UPDATE")+trigger("other", "AFTER UPDATE"))
	r, errs := p.Check(ctx, CheckOptions{NoPlan: true})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	want := "trigger a_first is renamed to z_last; BEFORE UPDATE triggers on table:public.post fire in name order: was a_first, m_mid, now m_mid, z_last"
	if len(r.Warnings) != 1 || r.Warnings[0].Code != CodeTriggerOrder || r.Warnings[0].Msg != want {
		t.Fatalf("warnings: %v", r.Warnings)
	}

	put(t, dir, "schema/t.sql", head+trigger("a_first", "BEFORE UPDATE")+trigger("m_mid", "BEFORE INSERT OR UPDATE")+trigger("renamed", "AFTER UPDATE"))
	if r, errs := p.Check(ctx, CheckOptions{NoPlan: true}); len(errs) > 0 || len(r.Warnings) != 0 {
		t.Fatalf("no third trigger, still warned: %v %v", errs, r.Warnings)
	}
}

func TestProfileRollback(t *testing.T) {
	dir, _ := emptyProject(t)
	gitIn(t, dir, "init", "-q")
	commit := func(text string) {
		put(t, dir, "profiles/main.profile", text)
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-q", "-m", "p")
	}
	commit("# keep me\nprofile \"main\" {\n  revision = 1\n  features = [\"core\"]\n}\n")
	commit("# keep me\nprofile \"main\" {\n  revision = 2\n  features = [\"core\", \"billing\"]\n  exclude  = [\"table:public.x\"]\n}\n")
	p := opened(t, dir)
	if _, errs := p.RollbackProfile("main", 7); len(errs) == 0 || errs[0].Code != CodeUnknownRevision {
		t.Fatalf("unknown revision: %v", errs)
	}
	r, errs := p.RollbackProfile("main", 1)
	if len(errs) > 0 || *r != (RollbackResult{Profile: "main", File: "profiles/main.profile", Restored: 1, Revision: 3}) {
		t.Fatalf("rollback: %v %+v", errs, r)
	}
	want := "# keep me\nprofile \"main\" {\n  revision = 3\n  features = [\"core\"]\n}\n"
	if got := get(t, filepath.Join(dir, "profiles", "main.profile")); got != want {
		t.Errorf("file:\n%q", got)
	}
}

func TestProfileRollbackOneLineBlock(t *testing.T) {
	dir, _ := emptyProject(t)
	gitIn(t, dir, "init", "-q")
	put(t, dir, "profiles/main.profile", "profile \"main\" {\n  revision = 1\n  features = [\"core\"]\n}\n")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "p")
	put(t, dir, "profiles/main.profile", "# keep me\nprofile \"main\" { revision = 7 } # one line\n")
	p := opened(t, dir)
	if _, errs := p.RollbackProfile("main", 1); len(errs) > 0 {
		t.Fatal(errs)
	}
	want := "# keep me\nprofile \"main\" {\n  revision = 8\n  features = [\"core\"]\n} # one line\n"
	if got := get(t, filepath.Join(dir, "profiles", "main.profile")); got != want {
		t.Errorf("file:\n%q", got)
	}
}

func TestSkillsUpdateEndMarkerFirst(t *testing.T) {
	dir := t.TempDir()
	if _, errs := Init(InitOptions{Dir: dir}); len(errs) > 0 {
		t.Fatal(errs)
	}
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	const mine = "a\n<!-- rizome:end -->\nb\n<!-- rizome:begin -->\nc\n"
	agents := filepath.Join(p.Dir, "AGENTS.md")
	put(t, dir, "AGENTS.md", mine)
	var first string
	for i := range 2 {
		if r, errs := p.UpdateSkills([]string{"codex"}); len(errs) > 0 || len(r.Written) != 1 {
			t.Fatalf("update: %v %+v", errs, r)
		}
		text := get(t, agents)
		if !strings.HasPrefix(text, mine+"\n"+agentsBegin+"\n") || !strings.HasSuffix(text, agentsEnd+"\n") {
			t.Fatalf("run %d:\n%s", i, text)
		}
		if i == 1 && text != first {
			t.Errorf("second run changed the file:\n%s", text)
		}
		first = text
	}
}

func TestMatrixAndFeature(t *testing.T) {
	ctx := context.Background()
	dir, _ := emptyProject(t)
	url, other := targetDB(t, "14"), targetDB(t, "14")
	put(t, dir, "rizome.hcl", "project \"m\" {}\ntarget \"up\" { url = \""+url+"\" }\ntarget \"down\" { url = \"postgres://postgres@127.0.0.1:1/x\" }\ntarget \"empty\" { url = \""+other+"\" }\ntarget \"unset\" { url = env(\"RIZOME_TEST_UNSET\") }\n")
	put(t, dir, "schema/t.sql", "-- @rizome:feature core\nCREATE TABLE a (x int);\nCREATE TABLE b (y int);\n")
	p := opened(t, dir)
	if r, errs := p.Apply(ctx, PlanOptions{DB: "up"}, "test"); len(errs) > 0 || !r.Applied {
		t.Fatalf("apply: %v %+v", errs, r)
	}
	put(t, dir, "schema/t.sql", "-- @rizome:feature core\nCREATE TABLE a (x bigint);\nCREATE TABLE b (y int);\nCREATE TABLE c (z int);\n")
	r, errs := p.Matrix(ctx, "")
	if len(errs) > 0 || !slices.Equal(r.Targets, []string{"up", "down", "empty", "unset"}) || len(r.Warnings) != 2 {
		t.Fatalf("matrix: %v %+v", errs, r)
	}
	got := map[string]string{}
	for _, n := range r.Nodes {
		got[n.Node] = n.Cells["up"] + " " + n.Cells["down"] + " " + n.Cells["empty"] + " " + n.Cells["unset"]
	}
	for node, want := range map[string]string{
		"column:public.a.x": "differs unreachable missing unreachable",
		"column:public.b.y": "same unreachable missing unreachable",
		"table:public.c":    "missing unreachable missing unreachable",
	} {
		if got[node] != want {
			t.Errorf("%s: %q, want %q", node, got[node], want)
		}
	}
	f, errs := p.Feature(ctx, "core")
	if len(errs) > 0 || len(f.Nodes) != 2 || f.Nodes[0] != (FeatureNode{Node: "column:public.a.x", Kind: "column", File: "schema/t.sql"}) {
		t.Fatalf("feature: %v %+v", errs, f)
	}
	if _, errs := p.Feature(ctx, "nope"); len(errs) == 0 || errs[0].Code != CodeUnknownFeature || errs[0].Fix != "use one of: core" {
		t.Fatalf("unknown feature: %v", errs)
	}
}

func TestSkillsUpdate(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "AGENTS.md", "# mine\n")
	if _, errs := Init(InitOptions{Dir: dir, Agents: []string{"claude", "codex"}}); len(errs) > 0 {
		t.Fatal(errs)
	}
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	claude, agents := filepath.Join(p.Dir, ".claude", "skills", "rizome", "SKILL.md"), filepath.Join(p.Dir, "AGENTS.md")
	for _, f := range []string{claude, agents} {
		text := strings.Replace(get(t, f), localBegin+"\n"+localEnd, localBegin+"\n- ask Dimas first\n\n- and again\n"+localEnd, 1)
		text = strings.Replace(text, "## Workflow", "## Stale", 1) + "after\n"
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		r, errs := p.UpdateSkills(nil)
		if len(errs) > 0 || len(r.Written) != 2 {
			t.Fatalf("update: %v %+v", errs, r)
		}
	}
	for _, f := range []string{claude, agents} {
		text := get(t, f)
		if !strings.Contains(text, localBegin+"\n- ask Dimas first\n\n- and again\n"+localEnd) || strings.Contains(text, "## Stale") ||
			strings.Count(text, localBegin) != 1 || !strings.Contains(text, "@rizome:assert") {
			t.Errorf("%s:\n%s", f, text)
		}
	}
	if text := get(t, agents); !strings.HasPrefix(text, "# mine\n") || !strings.HasSuffix(text, "after\n") {
		t.Errorf("text outside the section was lost:\n%s", text)
	}
	if _, err := os.Stat(filepath.Join(p.Dir, ".cursor")); err == nil {
		t.Error("update created a file that did not exist")
	}
	put(t, dir, "AGENTS.md", "# only mine\n")
	if r, errs := p.UpdateSkills([]string{"codex", "cursor"}); len(errs) > 0 || len(r.Written) != 0 {
		t.Fatalf("foreign AGENTS.md: %v %+v", errs, r)
	}
	if _, errs := p.UpdateSkills([]string{"vim"}); len(errs) == 0 || errs[0].Code != CodeBadInput {
		t.Fatalf("unknown agent: %v", errs)
	}
}

func TestCITemplates(t *testing.T) {
	for _, rel := range []string{"", "db"} {
		files := []File{ReleaseTemplate(rel, "versions")}
		for _, provider := range []string{"github", "gitlab", "bitbucket", "script"} {
			f, errs := CITemplate(provider, rel)
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			files = append(files, f)
		}
		for _, f := range files {
			if strings.HasSuffix(f.Path, ".sh") {
				c := exec.Command("sh", "-n")
				c.Stdin = strings.NewReader(f.Content)
				if out, err := c.CombinedOutput(); err != nil {
					t.Errorf("%s: %v %s", f.Path, err, out)
				}
				continue
			}
			var v map[string]any
			if err := yaml.Unmarshal([]byte(f.Content), &v); err != nil || len(v) == 0 {
				t.Errorf("%s: %v", f.Path, err)
			}
		}
	}
	dir := t.TempDir()
	put(t, dir, "bitbucket-pipelines.yml", "mine\n")
	if r, errs := Init(InitOptions{Dir: dir, CI: "bitbucket"}); len(errs) > 0 || get(t, filepath.Join(dir, "bitbucket-pipelines.yml")) != "mine\n" {
		t.Fatalf("init overwrote: %v %+v", errs, r)
	}
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for provider, release := range map[string]bool{"bitbucket": false, "script": false, "github": true} {
		f, errs := p.InstallCI(provider, release)
		if len(errs) > 0 || get(t, f) == "mine\n" {
			t.Fatalf("ci init %s: %v", provider, errs)
		}
	}
	if _, errs := p.InstallCI("gitlab", true); len(errs) == 0 || errs[0].Code != CodeBadInput {
		t.Fatalf("release on gitlab: %v", errs)
	}
}
