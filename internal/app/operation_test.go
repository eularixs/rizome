package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/changeset"
	"github.com/eularixs/rizome/internal/core/model"
)

const (
	convertSQL = "INSERT INTO log VALUES (1);\nUPDATE account SET age = '10' WHERE age = 'ten';\n" + rightSQL
	convertOK  = "SELECT count(*) = 2 FROM account"
	ranOps     = "SELECT count(*)::int FROM rizome_migration.operation"
	ranSQL     = "SELECT count(*)::int FROM log"
)

func setOperation(t *testing.T, file, node, sql, verify string) {
	t.Helper()
	c, err := changeset.Parse("changes/"+filepath.Base(file), []byte(get(t, file)))
	if err != nil {
		t.Fatal(err)
	}
	c.Operation = &changeset.Operation{Name: "convert", Node: node, SQL: sql, Verify: verify}
	if n := c.Node(node); n != nil {
		c.Operation.From, c.Operation.To = n.Base, n.New
	}
	if err := os.WriteFile(file, []byte(changeset.Format(c, "test")), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOperation(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) { operation(t, v) })
	}
}

func operation(t *testing.T, v string) {
	ctx := context.Background()
	_, root := repoProject(t, "", map[string]string{"schema/account.sql": overrideBase, "schema/log.sql": "CREATE TABLE log (a int);\n"})
	gitIn(t, root, "switch", "-c", "feature")
	put(t, root, "schema/account.sql", overrideNext)
	p := opened(t, root)
	ch, errs := p.Change(ctx, ChangeOptions{Intent: "age is a number"})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	file := filepath.Join(root, ch.Written[0])
	node := "column:public.account.age"
	url := targetDB(t, v)
	applyOK(t, p, PlanOptions{DB: url, DesiredOptions: DesiredOptions{To: "main"}})
	execSQL(t, url, "INSERT INTO account VALUES (1, 'ten'), (2, '7')")
	allow := PlanOptions{DB: url, AllowHazards: []string{hazardHandWrittenSQL}}
	untouched := func(what string) {
		t.Helper()
		if count(t, url, ranSQL) != 0 || count(t, url, "SELECT count(*)::int FROM account WHERE age = 'ten'") != 1 ||
			count(t, url, "SELECT CASE WHEN to_regclass('rizome_migration.operation') IS NULL THEN 0 ELSE 1 END") == 1 && count(t, url, ranOps) != 0 {
			t.Fatal(what + " changed the database")
		}
	}

	setOperation(t, file, node, convertSQL, convertOK)
	if _, errs := p.Change(ctx, ChangeOptions{Update: true}); len(errs) > 0 {
		t.Fatal(errs)
	}
	c, err := changeset.Parse("changes/"+filepath.Base(file), []byte(get(t, file)))
	if err != nil || c.Operation == nil || c.Operation.From != c.Node(node).Base || c.Operation.To != c.Node(node).New {
		t.Fatalf("update: %v %+v", err, c)
	}
	ver, errs := p.Verify(ctx, "")
	if len(errs) > 0 || len(ver.Errors) > 0 || !slices.Equal(ver.Operations, []string{"age-is-a-number"}) || len(ver.Check.Warnings) != 0 {
		t.Fatalf("verify: %v %+v", errs, ver)
	}
	blocked := applyBlocked(t, p, PlanOptions{DB: url}, CodeHazard)
	if len(blocked.Operations) != 1 || blocked.Operations[0].Status != OperationRun {
		t.Fatal(blocked.Operations)
	}
	untouched("an unapproved operation")

	setOperation(t, file, node, convertSQL, "SELECT count(*) = 3 FROM account")
	applyBlocked(t, p, allow, postgres.CodeVerify)
	untouched("a failed verify")
	setOperation(t, file, node, convertSQL, "DELETE FROM account RETURNING true")
	applyBlocked(t, p, allow, postgres.CodeVerify)
	untouched("a writing verify")
	setOperation(t, file, node, "INSERT INTO log VALUES (1)", convertOK)
	applyBlocked(t, p, allow, postgres.CodeOperation)
	untouched("a wrong end state")

	setOperation(t, file, node, convertSQL+";\nSELECT pg_sleep(30)", convertOK)
	short, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if res, errs := p.Apply(short, allow, "test"); len(errs) == 0 && res.Applied {
		t.Fatal("interrupted apply reported success")
	}
	execSQL(t, url, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()")
	untouched("an interrupted operation")

	setOperation(t, file, node, convertSQL+";\nSELECT pg_sleep(1)", convertOK)
	var wg sync.WaitGroup
	results := make([]*ApplyResult, 3)
	failures := make([]model.Errors, 3)
	projects := []*Project{p, opened(t, root), opened(t, root)}
	for i, q := range projects {
		wg.Go(func() { results[i], failures[i] = q.Apply(ctx, allow, "test") })
	}
	wg.Wait()
	for i, errs := range failures {
		if len(errs) > 0 && errs[0].Code != CodeLocked || len(errs) == 0 && !results[i].Applied {
			t.Fatal(errs, results[i])
		}
	}
	applyOK(t, p, allow)
	if count(t, url, ranSQL) != 1 || count(t, url, ranOps) != 1 || count(t, url, "SELECT sum(age)::int FROM account") != 17 {
		t.Fatal("the operation did not run exactly once")
	}

	applyOK(t, p, PlanOptions{DB: url, DesiredOptions: DesiredOptions{To: "main"}, AllowHazards: []string{"all"}})
	back := applyOK(t, p, PlanOptions{DB: url, AllowHazards: []string{"all"}})
	if count(t, url, ranSQL) != 1 || len(back.Operations) != 1 || back.Operations[0].Status != OperationDone {
		t.Fatalf("ran twice: %+v", back.Operations)
	}

	fresh := targetDB(t, v)
	r := applyOK(t, p, PlanOptions{DB: fresh})
	if len(r.Operations) != 1 || r.Operations[0].Status != OperationNotNeeded || count(t, fresh, ranSQL) != 0 || count(t, fresh, ranOps) != 0 {
		t.Fatalf("fresh: %+v", r.Operations)
	}

	old := targetDB(t, v)
	applyOK(t, p, PlanOptions{DB: old, DesiredOptions: DesiredOptions{To: "main"}})
	execSQL(t, old, "INSERT INTO account VALUES (1, 'ten'), (2, '7')")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-m", "convert")
	gitIn(t, root, "tag", "converted")
	put(t, root, "schema/log.sql", "CREATE TABLE log (a int, b int);\n")
	if _, errs := p.Change(ctx, ChangeOptions{Intent: "log b", Ref: "converted"}); len(errs) > 0 {
		t.Fatal(errs)
	}
	applyBlocked(t, p, PlanOptions{DB: old, AllowHazards: []string{"all"}}, CodeOperationBlocked)
	applyOK(t, p, PlanOptions{DB: old, DesiredOptions: DesiredOptions{To: "converted"}, AllowHazards: []string{"all"}})
	applyOK(t, p, PlanOptions{DB: old, AllowHazards: []string{"all"}})
	if count(t, old, ranOps) != 1 {
		t.Fatal("not run through the intermediate ref")
	}
}

func TestOperationPartition(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) { operationPartition(t, v) })
	}
}

func operationPartition(t *testing.T, v string) {
	ctx := context.Background()
	_, root := repoProject(t, "", map[string]string{"schema/events.sql": "CREATE TABLE events (id int, day date NOT NULL);\n"})
	gitIn(t, root, "switch", "-c", "feature")
	put(t, root, "schema/events.sql", "CREATE TABLE events (id int, day date NOT NULL) PARTITION BY RANGE (day);\n"+
		"CREATE TABLE events_all PARTITION OF events DEFAULT;\n")
	p := opened(t, root)
	_, errs := p.Change(ctx, ChangeOptions{Intent: "partition events"})
	if len(errs) == 0 || errs[0].Code != postgres.CodePartitionChange || !strings.Contains(errs[0].Fix, "operation block") {
		t.Fatal(errs)
	}
	file := filepath.Join(root, "changes", "partition-events.change")
	setOperation(t, file, "table:public.events", `ALTER TABLE events RENAME TO events_old;
CREATE TABLE events (id int, day date NOT NULL) PARTITION BY RANGE (day);
CREATE TABLE events_all PARTITION OF events DEFAULT;
INSERT INTO events SELECT * FROM events_old;
DROP TABLE events_old`, "SELECT count(*) = count(id) FROM events")
	if _, errs := p.Change(ctx, ChangeOptions{Update: true}); len(errs) > 0 {
		t.Fatal(errs)
	}
	ver, errs := p.Verify(ctx, "")
	if len(errs) > 0 || len(ver.Errors) > 0 || len(ver.Operations) != 1 {
		t.Fatalf("verify: %v %+v", errs, ver)
	}
	url := targetDB(t, v)
	applyOK(t, p, PlanOptions{DB: url, DesiredOptions: DesiredOptions{To: "main"}})
	execSQL(t, url, "INSERT INTO events VALUES (1, '2026-01-01')")
	applyOK(t, p, PlanOptions{DB: url, AllowHazards: []string{hazardHandWrittenSQL}})
	after := applyOK(t, p, PlanOptions{DB: url})
	if count(t, url, "SELECT count(*)::int FROM events_all") != 1 || len(after.Changes) != 0 || len(after.Drift) != 0 {
		t.Fatalf("partitioned: %+v", after)
	}
}
