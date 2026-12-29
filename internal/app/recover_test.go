package app

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

func killDuringBuild(t *testing.T, p *Project, url string) {
	t.Helper()
	db, err := sql.Open("pgx/v5", url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("SELECT 1"); err != nil {
		t.Fatal(err)
	}
	done := make(chan *ApplyResult, 1)
	go func() {
		r, _ := p.Apply(context.Background(), PlanOptions{DB: url, AllowHazards: []string{"all"}}, "test")
		done <- r
	}()
	deadline := time.Now().Add(time.Minute)
	for {
		var killed int
		err := db.QueryRow(`SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
			WHERE datname = current_database() AND query LIKE 'CREATE INDEX CONCURRENTLY%' AND wait_event_type = 'Lock'`).Scan(&killed)
		if err != nil {
			t.Fatal(err)
		}
		if killed == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the index build never waited")
		}
		select {
		case r := <-done:
			t.Fatalf("apply ended before the kill: %+v", r)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if r := <-done; r != nil && r.Applied {
		t.Fatal("killed apply reported success")
	}
}

func TestKilledOnlineIndexRecovers(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) { killedOnlineIndex(t, v) })
	}
}

func killedOnlineIndex(t *testing.T, v string) {
	const (
		table   = "CREATE TABLE account (id int, email text);\n"
		onEmail = "-- @rizome:online\nCREATE INDEX account_email_idx ON account (email);\n"
		onBoth  = "-- @rizome:online\nCREATE INDEX account_email_idx ON account (email, id);\n"
		valid   = "SELECT count(*)::int FROM pg_index WHERE indexrelid = to_regclass('account_email_idx') AND indisvalid"
		invalid = "SELECT count(*)::int FROM pg_index WHERE indexrelid = to_regclass('account_email_idx') AND NOT indisvalid"
		rec     = "SELECT count(*)::int FROM rizome_migration.node_state WHERE node_id = 'index:public.account_email_idx'"
	)
	_, root := repoProject(t, "", map[string]string{"schema/account.sql": table})
	p := opened(t, root)
	url := targetDB(t, v)
	o := PlanOptions{DB: url, AllowHazards: []string{"all"}}
	applyOK(t, p, o)

	recovers := func(step string, columns int) {
		t.Helper()
		r := applyOK(t, p, o)
		if count(t, url, valid) != 1 || count(t, url, invalid) != 0 || count(t, url, rec) != 1 {
			t.Fatalf("%s: not rebuilt: %s", step, r.SQL)
		}
		if n := count(t, url, "SELECT indnkeyatts::int FROM pg_index WHERE indexrelid = 'account_email_idx'::regclass"); n != columns {
			t.Fatalf("%s: index has %d columns", step, n)
		}
		if again := applyOK(t, p, o); len(again.Changes) != 0 || !again.Plan.Empty() || len(again.Drift) != 0 {
			t.Fatalf("%s: rerun: %+v", step, again)
		}
	}

	put(t, root, "schema/index.sql", onEmail)
	killDuringBuild(t, p, url)
	if count(t, url, invalid) != 1 {
		t.Fatal("no invalid index left behind")
	}
	if r, errs := p.Plan(context.Background(), o); len(errs) > 0 || len(r.Errors) > 0 || count(t, url, invalid) != 1 {
		t.Fatalf("plan must report a rebuild and touch nothing: %v %+v", errs, r)
	}
	recovers("new index", 1)

	put(t, root, "schema/index.sql", onBoth)
	killDuringBuild(t, p, url)
	recovers("rebuilt index", 2)

	put(t, root, "schema/index.sql", onEmail)
	killDuringBuild(t, p, url)
	execSQL(t, url, "DROP INDEX account_email_idx")
	recovers("build never started", 1)

	put(t, root, "schema/index.sql", onBoth)
	killDuringBuild(t, p, url)
	execSQL(t, url, "DROP INDEX account_email_idx; CREATE INDEX account_email_idx ON account (email, id)")
	recovers("build finished, never recorded", 2)

	put(t, root, "schema/index.sql", onEmail)
	killDuringBuild(t, p, url)
	put(t, root, "schema/index.sql", "")
	applyOK(t, p, o)
	if count(t, url, "SELECT count(*)::int FROM pg_class WHERE relname = 'account_email_idx'") != 0 {
		t.Fatal("the invalid index of a removed file stays")
	}

	execSQL(t, url, "CREATE INDEX byhand ON account (id)")
	applyBlocked(t, p, o, CodeDrift)
}

func TestInvalidIndexNotBuiltByRizomeStays(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			const invalid = "SELECT count(*)::int FROM pg_index WHERE indexrelid = to_regclass('byhand') AND NOT indisvalid"
			_, root := repoProject(t, "", map[string]string{
				"schema/account.sql": "CREATE TABLE account (id int, email text);\n",
				"schema/note.sql": "CREATE FUNCTION note() RETURNS text LANGUAGE sql AS $$\nSELECT 'x;\n" +
					"CREATE INDEX CONCURRENTLY byhand ON account (id);\n'\n$$;\n",
			})
			p := opened(t, root)
			url := targetDB(t, v)
			o := PlanOptions{DB: url, AllowHazards: []string{"all"}}
			if r := applyOK(t, p, o); !strings.Contains(r.SQL, "\nCREATE INDEX CONCURRENTLY byhand") {
				t.Fatalf("the body is not in the plan: %s", r.SQL)
			}
			execSQL(t, url, "INSERT INTO account (id) VALUES (1), (1)")
			db, err := sql.Open("pgx/v5", url)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if _, err := db.Exec("CREATE UNIQUE INDEX CONCURRENTLY byhand ON account (id)"); err == nil {
				t.Fatal("the index build must fail")
			}
			applyBlocked(t, p, o, CodeDrift)
			if count(t, url, invalid) != 1 {
				t.Fatal("rizome dropped an index it was not building")
			}
		})
	}
}
