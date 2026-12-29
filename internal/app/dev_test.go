package app

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/config"
)

func TestDevNames(t *testing.T) {
	long := strings.Repeat("x", 100)
	seen := map[string]bool{}
	for _, b := range []string{"a/b", "a_b", `a"b`, "a'b", "A-b", long + "1", long + "2", "ü"} {
		n := devName(long, b)
		if len(n) > 63 || seen[n] || nonDBName.ReplaceAllString(strings.ReplaceAll(n, "_", ""), "") != strings.ReplaceAll(n, "_", "") {
			t.Errorf("%q: %q (%d)", b, n, len(n))
		}
		seen[n] = true
	}
}

func TestDevServerMustBeLocal(t *testing.T) {
	for u, code := range map[string]string{
		"postgres://u:p@localhost:5432/app":                         "",
		"postgres://u:p@127.0.0.1:5432/app?sslmode=disable":         "",
		"postgres://u:p@[::1]:5432/app":                             "",
		"postgres://u:p@db.example.com:5432/app":                    CodeNotAllowed,
		"postgres://u:p@10.0.0.4/app":                               CodeNotAllowed,
		"postgres://u:p@localhost/app?host=db.example.com":          CodeNotAllowed,
		"postgres://u:p@localhost,db.example.com/app":               CodeNotAllowed,
		"host=localhost dbname=app":                                 CodeBadInput,
		"postgres://u:p@localhost:5432/app?host=10.0.0.4&port=5432": CodeNotAllowed,
	} {
		_, errs := localDevServer(&config.Target{Name: "local", URL: u})
		got := ""
		if len(errs) > 0 {
			got = errs[0].Code
		}
		if got != code {
			t.Errorf("%s: %v", u, errs)
		}
	}
	s, errs := localDevServer(&config.Target{URL: "postgres://u:p@localhost/app?dbname=other&sslmode=disable"})
	if len(errs) > 0 || s.base != "other" {
		t.Fatal(s, errs)
	}
	if u, errs := s.database("mine"); len(errs) > 0 || u != "postgres://u:p@localhost/mine?sslmode=disable" {
		t.Fatal(u, errs)
	}
}

func count(t *testing.T, u, query string) int {
	t.Helper()
	db, err := sql.Open("pgx/v5", u)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func execSQL(t *testing.T, u, query string) {
	t.Helper()
	db, err := sql.Open("pgx/v5", u)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func dbURL(t *testing.T, u, name string) string {
	t.Helper()
	p, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	p.Path = "/" + name
	return p.String()
}

func wantCode(t *testing.T, code string, errs any) {
	t.Helper()
	list, ok := errs.(interface{ Error() string })
	if !ok || !strings.Contains(list.Error(), code) {
		t.Fatalf("want %s, got %v", code, errs)
	}
}

func TestDevUpDown(t *testing.T) {
	ctx := context.Background()
	shared := targetDB(t, "14")
	t.Setenv("LOCAL_DATABASE_URL", shared)
	tmp, root := repoProject(t, "", map[string]string{"schema/account.sql": "CREATE TABLE account (id int);\n"})
	long := `feat/it's-"quoted"-` + strings.Repeat("long-", 16)
	wt := func(dir, branch string) *Project {
		gitIn(t, root, "worktree", "add", "-b", branch, filepath.Join(tmp, dir))
		return opened(t, filepath.Join(tmp, dir))
	}
	a, b := wt("a", long+"one"), wt("b", long+"two")
	put(t, a.Dir, "schema/account.sql", "CREATE TABLE account (id int, email text);\n")

	columns := "SELECT count(*) FROM information_schema.columns WHERE table_name = 'account'"
	exists := func(name string) bool {
		return count(t, shared, "SELECT count(*) FROM pg_database WHERE datname = '"+name+"'") == 1
	}
	up := func(p *Project) *DevResult {
		t.Helper()
		r, errs := p.DevUp(ctx)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		return r
	}
	ra, rb := up(a), up(b)
	if !ra.Created || !rb.Created || ra.Database == rb.Database || len(ra.Database) > 63 || ra.Branch != long+"one" {
		t.Fatalf("%+v %+v", ra, rb)
	}
	t.Cleanup(func() {
		for _, n := range []string{ra.Database, rb.Database} {
			execSQL(t, shared, `DROP DATABASE IF EXISTS "`+n+`" WITH (FORCE)`)
		}
	})
	dbA, dbB := dbURL(t, shared, ra.Database), dbURL(t, shared, rb.Database)
	if count(t, dbA, columns) != 1 {
		t.Fatal("dev up must apply the merge base, not the working tree")
	}
	if up(a).Created {
		t.Fatal("second dev up created again")
	}

	res, errs := a.Apply(ctx, PlanOptions{DB: "local"}, "test")
	if len(errs) > 0 || len(res.Errors) > 0 || !res.Applied || res.Database != ra.Database {
		t.Fatalf("apply --db local: %v %+v", errs, res)
	}
	if count(t, dbA, columns) != 2 || count(t, dbB, columns) != 1 || count(t, shared, columns) != 0 {
		t.Fatal("apply --db local reached another database")
	}
	st, errs := a.Status(ctx, "local", "")
	if len(errs) > 0 || len(st.Drift) != 0 || len(st.Pending) != 0 {
		t.Fatalf("status: %v %+v", errs, st)
	}
	pulled, errs := a.Pull(ctx, "local", true)
	if len(errs) > 0 || len(pulled.Warnings) != 0 || len(pulled.Changed) != 0 {
		t.Fatalf("pull sees the marker: %v %+v", errs, pulled)
	}

	record := filepath.Join(a.Dir, ".rizome", "dev.json")
	good := get(t, record)
	sharedName := strings.TrimPrefix(mustURL(t, shared).Path, "/")
	put(t, a.Dir, ".rizome/dev.json", `{"database":"`+sharedName+`","branch":"main"}`)
	_, errs = a.DevDown(ctx)
	wantCode(t, CodeNotDevDatabase, errs)
	_, errs = a.Plan(ctx, PlanOptions{DB: "local"})
	wantCode(t, CodeNotDevDatabase, errs)
	put(t, a.Dir, ".rizome/dev.json", good)

	for _, update := range []string{"database = 'other'", "worktree = '/elsewhere'", "branch = 'main'"} {
		execSQL(t, dbA, "CREATE TABLE keep AS SELECT * FROM rizome_migration.dev_database")
		execSQL(t, dbA, "UPDATE rizome_migration.dev_database SET "+update)
		_, errs = a.DevDown(ctx)
		wantCode(t, CodeNotDevDatabase, errs)
		execSQL(t, dbA, "DELETE FROM rizome_migration.dev_database; INSERT INTO rizome_migration.dev_database SELECT * FROM keep; DROP TABLE keep")
	}

	c := wt("c", "plain")
	name := devName(sharedName, "plain")
	execSQL(t, shared, `CREATE DATABASE "`+name+`"`)
	t.Cleanup(func() { execSQL(t, shared, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`) })
	_, errs = c.DevDown(ctx)
	wantCode(t, CodeNotDevDatabase, errs)
	_, errs = c.DevUp(ctx)
	wantCode(t, CodeNotDevDatabase, errs)
	if !exists(name) || !exists(sharedName) || !exists(ra.Database) {
		t.Fatal("a database dev up did not make was dropped")
	}

	remote := *a.Cfg.Target("local")
	a.Cfg.Target("local").URL = "postgres://u:p@192.0.2.1/" + sharedName
	_, errs = a.DevDown(ctx)
	wantCode(t, CodeNotAllowed, errs)
	_, errs = a.Plan(ctx, PlanOptions{DB: "local"})
	wantCode(t, CodeNotAllowed, errs)
	*a.Cfg.Target("local") = remote

	gitIn(t, a.Dir, "switch", "-c", "moved")
	_, errs = a.DevUp(ctx)
	wantCode(t, CodeExists, errs)

	down, errs := a.DevDown(ctx)
	if len(errs) > 0 || !down.Dropped || down.Database != ra.Database {
		t.Fatalf("down: %v %+v", errs, down)
	}
	if exists(ra.Database) || !exists(rb.Database) {
		t.Fatal("wrong database dropped")
	}
	if _, err := os.Stat(record); err == nil {
		t.Fatal("record kept")
	}
	_, errs = c.DevDown(ctx)
	wantCode(t, CodeNotDevDatabase, errs)
}

func TestDevUpFailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	shared := targetDB(t, "14")
	t.Setenv("LOCAL_DATABASE_URL", shared)
	_, root := repoProject(t, "", map[string]string{"schema/account.sql": "-- @rizome:requires SELECT 1 WHERE false | never there\nCREATE TABLE account (id int);\n"})
	p := opened(t, root)
	_, errs := p.DevUp(ctx)
	wantCode(t, CodeRequirement, errs)
	name := devName(strings.TrimPrefix(mustURL(t, shared).Path, "/"), "main")
	if count(t, shared, "SELECT count(*) FROM pg_database WHERE datname = '"+name+"'") != 0 {
		t.Fatal("database left behind")
	}
	if _, err := os.Stat(filepath.Join(root, ".rizome", "dev.json")); err == nil {
		t.Fatal("record written")
	}
}

func TestRequirementIsOneReadOnlyStatement(t *testing.T) {
	u := targetDB(t, "14")
	for _, mode := range []string{"", "&default_query_exec_mode=simple_protocol"} {
		db, err := sql.Open("pgx/v5", u+mode)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ok, err := requirementMet(context.Background(), db, "SELECT 1;")
		if !ok || err != nil {
			t.Fatal(mode, ok, err)
		}
		if ok, err := requirementMet(context.Background(), db, "SELECT 1; COMMIT; CREATE TABLE evil (x int)"); ok || err == nil {
			t.Fatal(mode, "several statements ran")
		}
	}
	if count(t, u, "SELECT count(*) FROM pg_class WHERE relname = 'evil'") != 0 {
		t.Fatal("a requirement wrote to the target")
	}
}

func TestRequirementTimesOut(t *testing.T) {
	ctx := context.Background()
	if gateTimeout != "30s" {
		t.Fatal(gateTimeout)
	}
	db, err := sql.Open("pgx/v5", targetDB(t, "14"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if ok, err := requirementMet(ctx, db, "SELECT 1 WHERE current_setting('statement_timeout') = '30s'"); !ok || err != nil {
		t.Fatal("no timeout on a requirement", ok, err)
	}
	old := gateTimeout
	gateTimeout = "200ms"
	defer func() { gateTimeout = old }()
	ok, err := requirementMet(ctx, db, "SELECT pg_sleep(5)")
	if ok || err == nil || err.Error() != "canceling statement due to statement timeout" {
		t.Fatal(ok, err)
	}
}

func mustURL(t *testing.T, u string) *url.URL {
	t.Helper()
	p, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
