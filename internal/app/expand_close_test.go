package app

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"

	"github.com/jackc/pgx/v5"
)

func copyRow(url, table, line string) error {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.PgConn().CopyFrom(ctx, strings.NewReader(line+"\n"), "COPY "+table+" FROM STDIN")
	return err
}

func TestExpandPositionalInsert(t *testing.T) {
	const refused = "name the columns in INSERT and COPY"
	for _, v := range []string{"14", "18"} {
		for _, c := range []struct{ name, before, after, seed, positional, full, named string }{
			{"nullable column", refusalBase,
				"CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint\n);\n",
				"INSERT INTO account VALUES (1, 1)", "(2, 2)", "3\t3\t3", "INSERT INTO account (id, n) VALUES (4, 4)"},
			{"serial key", "CREATE TABLE account (id serial PRIMARY KEY, v text);\n",
				"CREATE TABLE account (\n  -- @rizome:expand from integer\n  id bigserial PRIMARY KEY,\n  v text\n);\n",
				"INSERT INTO account (v) VALUES ('a')", "(500, 'x')", "501\tx\t501", "INSERT INTO account (v) VALUES ('b')"},
		} {
			t.Run("pg"+v+"/"+c.name, func(t *testing.T) {
				root, p, url := expandProject(t, v, c.before, c.seed)
				put(t, root, "schema/account.sql", c.after)
				applyOK(t, p, expandOptions(url))
				db := open(t, url)
				rows := "SELECT count(*)::int FROM account"
				before := count(t, url, rows)
				if _, err := db.Exec("INSERT INTO account VALUES " + c.positional); err == nil || !strings.Contains(err.Error(), refused) {
					t.Errorf("positional insert: %v", err)
				}
				if err := copyRow(url, "account", c.full); err == nil || !strings.Contains(err.Error(), refused) {
					t.Errorf("full copy: %v", err)
				}
				if err := copyRow(url, "account", "7\t7"); err == nil {
					t.Error("short copy was accepted")
				}
				old := oldColumn(t, db)
				if _, err := db.Exec("UPDATE account SET " + old + " = 99"); err == nil || !strings.Contains(err.Error(), refused) {
					t.Errorf("writing the old column: %v", err)
				}
				if count(t, url, rows) != before {
					t.Fatal("something was stored")
				}
				execSQL(t, url, c.named)
				execSQL(t, url, "UPDATE account SET "+old+" = NULL; DELETE FROM account WHERE false")
				contract := PlanOptions{DB: url, Phase: "contract", AllowHazards: []string{"all"}, ForceContract: true}
				applyOK(t, p, contract)
			})
		}
	}
}

func oldColumn(t *testing.T, db *sql.DB) string {
	t.Helper()
	var name string
	if err := db.QueryRow(`SELECT attname FROM pg_attribute WHERE attrelid = 'account'::regclass AND attname LIKE '\_\_rz\_old\_%'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestExpandOutputSettings(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		for _, c := range []struct{ name, kind, value, setting string }{
			{"float8", "double precision", "0.1::float8 + 0.2::float8", "extra_float_digits = 0"},
			{"float4", "real", "1.0000001::real", "extra_float_digits = -3"},
			{"bytea", "bytea", `'\x0001ff'::bytea`, "bytea_output = 'escape'"},
			{"interval", "interval", "'1 year 2 days 03:04:05'::interval", "IntervalStyle = 'iso_8601'"},
		} {
			if v == "18" && c.name == "interval" {
				continue
			}
			t.Run("pg"+v+"/"+c.name, func(t *testing.T) {
				before := "CREATE TABLE account (id int PRIMARY KEY, n " + c.kind + ");\n"
				root, p, url := expandProject(t, v, before, "INSERT INTO account SELECT g, "+c.value+" FROM generate_series(1, 50) g")
				put(t, root, "schema/account.sql", "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from "+c.kind+
					" using n::text\n  n text\n);\n")
				db := open(t, url)
				db.SetMaxOpenConns(1)
				if _, err := db.Exec("SET " + c.setting); err != nil {
					t.Fatal(err)
				}
				o := expandOptions(url)
				wrote := false
				o.Hook = func(point string) {
					if point == "ready" {
						wrote = true
						if _, err := db.Exec("INSERT INTO account VALUES (51, " + c.value + "); UPDATE account SET n = n WHERE id = 1"); err != nil {
							t.Error(err)
						}
					}
				}
				applyOK(t, p, o)
				if !wrote {
					t.Fatal("no write during the change")
				}
				if n := count(t, url, "SELECT count(DISTINCT n)::int FROM account"); n != 1 {
					t.Errorf("%s: %d different texts for one value: %s", c.name, n, urlText(t, url, "SELECT string_agg(DISTINCT n, ' | ') FROM account"))
				}
			})
		}
	}
}

const resumeBefore = "CREATE TABLE account (\n  id int PRIMARY KEY,\n  n int NOT NULL,\n  CONSTRAINT n_positive CHECK (n > 0)\n);\n" +
	"CREATE INDEX account_n_idx ON account (n);\nCREATE TABLE other (id int PRIMARY KEY);\n"

const resumeSeed = "INSERT INTO account SELECT g, g FROM generate_series(1, 250) g"

func resumeAfter() string {
	return strings.Replace(resumeBefore, "  n int NOT NULL", "  -- @rizome:expand from integer\n  n bigint NOT NULL", 1)
}

func contractOptions(url string) PlanOptions { return PlanOptions{DB: url, Phase: "contract"} }

func abortOptions(url string) PlanOptions { return PlanOptions{DB: url, Abort: true} }

func stopAt(t *testing.T, p *Project, o PlanOptions, point string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := false
	o.Hook = func(at string) {
		if at == point {
			stopped = true
			cancel()
		}
	}
	r, errs := p.Apply(ctx, o, "test")
	if !stopped || (len(errs) == 0 && len(r.Errors) == 0) {
		t.Fatalf("not stopped at %s: %v %+v", point, errs, r)
	}
}

func applyAfterCrash(t *testing.T, p *Project, o PlanOptions) *ApplyResult {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		r, errs := p.Apply(context.Background(), o, "test")
		if slices.Contains(codes(errs), CodeLocked) && time.Now().Before(deadline) {
			continue
		}
		if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
			t.Fatalf("apply after crash: %v %+v", errs, r)
		}
		return r
	}
}

func openChanges(t *testing.T, url string) int {
	t.Helper()
	return count(t, url, "SELECT count(*)::int FROM rizome_migration.expand")
}

func writeAndCheck(t *testing.T, url string) {
	t.Helper()
	execSQL(t, url, "UPDATE account SET n = n + 1000 WHERE id <= 10; INSERT INTO account (id, n) VALUES (900, 900); DELETE FROM account WHERE id = 20")
}

const resumeValues = "SELECT count(*)::int FROM account WHERE n IS DISTINCT FROM CASE WHEN id <= 10 THEN id + 1000 ELSE id END"

func TestExpandCrashChild(t *testing.T) {
	root := os.Getenv("RZ_CRASH_ROOT")
	if root == "" {
		t.Skip("run by TestExpandCrash")
	}
	p, errs := Open(root, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, url := range strings.Fields(os.Getenv("RZ_CRASH_SCRATCH")) {
		s, err := postgres.OpenScratch(context.Background(), url)
		if err != nil {
			t.Fatal(err)
		}
		p.UseScratch(s)
	}
	url := os.Getenv("RZ_CRASH_URL")
	o := expandOptions(url)
	switch os.Getenv("RZ_CRASH_MODE") {
	case "contract":
		o = contractOptions(url)
	case "abort":
		o = abortOptions(url)
	}
	at, _ := strconv.Atoi(os.Getenv("RZ_CRASH_AT"))
	calls := 0
	o.Hook = func(point string) {
		if calls++; calls == at {
			fmt.Println("KILL", point)
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			time.Sleep(time.Minute)
		}
	}
	applyOK(t, p, o)
	fmt.Println("DONE")
}

func crash(t *testing.T, v, root, url, mode string, k int) (string, bool) {
	t.Helper()
	scratches := []string{scratch(t, "18").URL}
	if v != "18" {
		scratches = append(scratches, scratch(t, v).URL)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestExpandCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(), "RZ_CRASH_ROOT="+root, "RZ_CRASH_URL="+url, "RZ_CRASH_MODE="+mode,
		"RZ_CRASH_AT="+strconv.Itoa(k), "RZ_CRASH_SCRATCH="+strings.Join(scratches, " "))
	out, err := cmd.CombinedOutput()
	if _, point, ok := strings.Cut(string(out), "KILL "); ok && err != nil {
		point, _, _ = strings.Cut(point, "\n")
		return point, true
	}
	if err != nil || !strings.Contains(string(out), "DONE") {
		t.Fatalf("child %s %d: %v\n%s", mode, k, err, out)
	}
	return "", false
}

func TestExpandCrash(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		for _, mode := range []string{"expand", "contract", "abort"} {
			t.Run("pg"+v+"/"+mode, func(t *testing.T) {
				var points []string
				for k := 1; ; k++ {
					root, p, url := expandProject(t, v, resumeBefore, resumeSeed)
					start := urlText(t, url, catalogDump)
					put(t, root, "schema/account.sql", resumeAfter())
					switch mode {
					case "contract":
						applyOK(t, p, expandOptions(url))
					case "abort":
						stopAt(t, p, expandOptions(url), "ready")
					}
					point, killed := crash(t, v, root, url, mode, k)
					if !killed {
						break
					}
					points = append(points, point)
					writeAndCheck(t, url)
					switch mode {
					case "expand":
						applyAfterCrash(t, p, expandOptions(url))
						applyOK(t, p, contractOptions(url))
					case "contract":
						applyAfterCrash(t, p, contractOptions(url))
					case "abort":
						applyAfterCrash(t, p, abortOptions(url))
						if got := urlText(t, url, catalogDump); got != start {
							t.Fatalf("killed at %s: abort left\n%s\nwas\n%s", point, got, start)
						}
						applyOK(t, p, expandOptions(url))
						applyOK(t, p, contractOptions(url))
					}
					if n := count(t, url, resumeValues); n != 0 || count(t, url, "SELECT count(*)::int FROM account") != 250 {
						t.Fatalf("killed at %s: %d wrong values", point, n)
					}
					if openChanges(t, url) != 0 {
						t.Fatalf("killed at %s: change still open", point)
					}
					clean(t, p, url)
				}
				t.Logf("killed at %d points: %s", len(points), strings.Join(points, " "))
				if len(points) < 2 {
					t.Fatal("too few crash points")
				}
			})
		}
	}
}

func terminateApply(t *testing.T, db *sql.DB) {
	t.Helper()
	var n int
	err := db.QueryRow(`SELECT count(pg_terminate_backend(pid)) FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n)
	if err != nil || n != 1 {
		t.Errorf("terminate: %d %v", n, err)
	}
}

func TestExpandTerminate(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		for _, during := range []string{"backfill", "index"} {
			t.Run("pg"+v+"/"+during, func(t *testing.T) {
				root, p, url := expandProject(t, v, resumeBefore, resumeSeed)
				put(t, root, "schema/account.sql", resumeAfter())
				db := open(t, url)
				o := expandOptions(url)
				done, batches := make(chan struct{}), 0
				o.Hook = func(point string) {
					switch {
					case during == "backfill" && point == "batch-uncommitted":
						if batches++; batches == 2 {
							terminateApply(t, db)
						}
						return
					case during != "index" || point != "backfilled":
						return
					}
					tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := tx.Exec("SELECT 1"); err != nil {
						t.Fatal(err)
					}
					go func() {
						defer close(done)
						defer func() { _ = tx.Rollback() }()
						for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
							var n int
							if err := db.QueryRow(`SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = current_database()
								AND query LIKE 'CREATE INDEX CONCURRENTLY%' AND wait_event_type = 'Lock'`).Scan(&n); err != nil || n == 1 {
								return
							}
						}
						t.Error("the index build never waited")
					}()
				}
				r, errs := p.Apply(context.Background(), o, "test")
				if len(errs) > 0 || r.Applied {
					t.Fatalf("terminated apply: %v %+v", errs, r)
				}
				if during == "index" {
					<-done
					if count(t, url, "SELECT count(*)::int FROM pg_index WHERE NOT indisvalid") != 1 {
						t.Fatal("no invalid twin left behind")
					}
				}
				writeAndCheck(t, url)
				applyAfterCrash(t, p, expandOptions(url))
				clean(t, p, url)
				if count(t, url, resumeValues) != 0 || count(t, url, "SELECT count(*)::int FROM pg_index WHERE NOT indisvalid") != 0 {
					t.Fatal("wrong values or invalid index")
				}
			})
		}
	}
}

func TestExpandLockRetry(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			root, p, url := expandProject(t, v, resumeBefore, resumeSeed)
			put(t, root, "schema/account.sql", resumeAfter())
			db := open(t, url)
			o := expandOptions(url)
			var tx *sql.Tx
			retries := 0
			stalled := make(chan time.Duration, 1)
			o.Hook = func(point string) {
				switch point {
				case "ready":
					var err error
					if tx, err = db.Begin(); err != nil {
						t.Fatal(err)
					}
					if _, err := tx.Exec("SELECT count(*) FROM account"); err != nil {
						t.Fatal(err)
					}
					go func() {
						time.Sleep(500 * time.Millisecond)
						start := time.Now()
						_, err := db.Exec("SELECT count(*) FROM account")
						if err != nil {
							t.Error(err)
						}
						stalled <- time.Since(start)
					}()
				case "retry":
					if retries++; retries == 2 {
						_ = tx.Rollback()
					}
				}
			}
			applyOK(t, p, o)
			if d := <-stalled; retries != 2 || d > 3*time.Second {
				t.Fatalf("%d retries, a query stalled %s", retries, d)
			}
			clean(t, p, url)
		})
	}
}

func TestExpandLockTimeout(t *testing.T) {
	if os.Getenv("RIZOME_SLOW_TESTS") == "" {
		t.Skip("takes about 4 minutes; set RIZOME_SLOW_TESTS=1")
	}
	root, p, url := expandProject(t, "18", resumeBefore, resumeSeed)
	put(t, root, "schema/account.sql", resumeAfter())
	db := open(t, url)
	stopAt(t, p, expandOptions(url), "ready")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("SELECT count(*) FROM account"); err != nil {
		t.Fatal(err)
	}
	applyBlocked(t, p, expandOptions(url), postgres.CodeExpandLockTimeout)
	_ = tx.Rollback()
	applyOK(t, p, expandOptions(url))
	clean(t, p, url)
}

func TestExpandOpenChange(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			root, p, url := expandProject(t, v, resumeBefore, resumeSeed)
			start := urlText(t, url, catalogDump)
			applyOK(t, p, contractOptions(url))
			applyOK(t, p, abortOptions(url))
			after := resumeAfter()
			put(t, root, "schema/account.sql", after)

			for _, point := range []string{"prepared", "batch-uncommitted", "backfilled", "ready"} {
				stopAt(t, p, expandOptions(url), point)
				applyBlocked(t, p, contractOptions(url), postgres.CodeExpandInProgress)
				put(t, root, "schema/account.sql", strings.Replace(after, "n bigint", "n numeric", 1))
				applyBlocked(t, p, expandOptions(url), postgres.CodeExpandSpecChanged)
				put(t, root, "schema/account.sql", strings.Replace(after, "from integer", "from integer using n + 1", 1))
				applyBlocked(t, p, expandOptions(url), postgres.CodeExpandSpecChanged)
				put(t, root, "schema/account.sql", after)
				applyOK(t, p, abortOptions(url))
				if got := urlText(t, url, catalogDump); got != start || openChanges(t, url) != 0 {
					t.Fatalf("abort at %s left\n%s\nwas\n%s", point, got, start)
				}
			}

			stopAt(t, p, expandOptions(url), "ready")
			execSQL(t, url, `ALTER TABLE account DISABLE TRIGGER "~rizome_sync"`)
			applyBlocked(t, p, expandOptions(url), postgres.CodeExpandStateChanged)
			applyOK(t, p, abortOptions(url))

			stopAt(t, p, expandOptions(url), "ready")
			stopAt(t, p, abortOptions(url), "aborting")
			execSQL(t, url, "INSERT INTO account (id, n) VALUES (600, 600); UPDATE account SET n = 1 WHERE id = 1; "+
				"UPDATE account SET n = 1 WHERE id = 1; DELETE FROM account WHERE id = 600")
			applyBlocked(t, p, expandOptions(url), postgres.CodeExpandInProgress)
			applyOK(t, p, abortOptions(url))
			execSQL(t, url, "UPDATE account SET n = 1 WHERE id = 1")

			applyOK(t, p, expandOptions(url))
			r, errs := p.Status(context.Background(), url, "")
			if len(errs) > 0 || len(r.Expand) != 1 || r.Expand[0].Phase != postgres.PhaseSwapped {
				t.Fatalf("status: %v %+v", errs, r)
			}
			applyBlocked(t, p, abortOptions(url), postgres.CodeExpandInProgress)
			put(t, root, "schema/account.sql", strings.Replace(after, "n bigint", "n numeric", 1))
			applyBlocked(t, p, expandOptions(url), postgres.CodeExpandSpecChanged)
			put(t, root, "schema/account.sql", strings.Replace(after, "  id int PRIMARY KEY,\n", "  id int PRIMARY KEY,\n  extra int,\n", 1))
			applyBlocked(t, p, expandOptions(url), postgres.CodeExpandInProgress)
			force := expandOptions(url)
			force.Force = true
			pr, errs := p.Plan(context.Background(), force)
			if len(errs) > 0 || !slices.Contains(codes(pr.Errors), postgres.CodeExpandInProgress) {
				t.Fatalf("force: %v %+v", errs, pr)
			}
			put(t, root, "schema/account.sql", strings.Replace(after, "CREATE TABLE other (id int PRIMARY KEY);", "CREATE TABLE other (id int PRIMARY KEY, note text);", 1))
			applyOK(t, p, expandOptions(url))

			execSQL(t, url, `ALTER TABLE account DISABLE TRIGGER "~rizome_retire"`)
			applyBlocked(t, p, contractOptions(url), postgres.CodeExpandStateChanged)
			execSQL(t, url, `ALTER TABLE account ENABLE ALWAYS TRIGGER "~rizome_retire"`)
			if count(t, url, "SELECT count(*)::int FROM pg_attribute WHERE attrelid = 'account'::regclass AND attname LIKE '\\_\\_rz\\_old%'") != 1 {
				t.Fatal("old column is gone")
			}
		})
	}
}

func TestExpandUnfilled(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			root, p, url := expandProject(t, v, refusalBase, "INSERT INTO account SELECT g, g FROM generate_series(1, 30) g")
			put(t, root, "schema/account.sql", "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint\n);\n")
			o := expandOptions(url)
			o.SkipBackfill = true
			applyOK(t, p, o)
			execSQL(t, url, "UPDATE account SET n = 1 WHERE id = 1; UPDATE account SET n = 2 WHERE id = 2; UPDATE account SET n = NULL WHERE id = 2")
			r := applyBlocked(t, p, contractOptions(url), postgres.CodeExpandUnfilled)
			if !strings.HasPrefix(r.Errors[0].Msg, "28 row(s)") {
				t.Fatal(r.Errors[0].Msg)
			}
			forced := contractOptions(url)
			forced.ForceContract = true
			if _, errs := p.Apply(context.Background(), forced, "test"); !slices.Contains(codes(errs), CodeHazard) {
				t.Fatalf("force without the hazard: %v", errs)
			}
			forced.AllowHazards = []string{"DELETES_DATA"}
			applyOK(t, p, forced)
			clean(t, p, url)
			if openChanges(t, url) != 0 || count(t, url, "SELECT count(*)::int FROM rizome_migration.audit WHERE result = 'contracted'") != 1 {
				t.Fatal("not contracted")
			}
		})
	}
}

func TestExpandOwner(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			_, root := repoProject(t, "", map[string]string{"schema/account.sql": resumeBefore})
			p := opened(t, root)
			url := targetDB(t, v)
			database := urlText(t, url, "SELECT current_database()")
			role := "rz_own_" + strings.TrimPrefix(database, "rizome_")
			execSQL(t, url, "CREATE ROLE "+role+" LOGIN PASSWORD 'x'; GRANT CREATE, CONNECT ON DATABASE "+database+" TO "+role+"; ALTER SCHEMA public OWNER TO "+role)
			owner := strings.Replace(url, "postgres:postgres@", role+":x@", 1)
			applyOK(t, p, PlanOptions{DB: owner})
			execSQL(t, owner, resumeSeed)
			put(t, root, "schema/account.sql", resumeAfter())
			execSQL(t, url, "ALTER TABLE account OWNER TO postgres; GRANT SELECT ON account TO "+role)
			applyBlocked(t, p, expandOptions(owner), postgres.CodeExpandRefused)
			execSQL(t, url, "ALTER TABLE account OWNER TO "+role)
			stopAt(t, p, expandOptions(owner), "ready")
			applyOK(t, p, abortOptions(owner))
			applyOK(t, p, expandOptions(owner))
			applyOK(t, p, contractOptions(owner))
			clean(t, p, owner)
		})
	}
}

func TestExpandSuggestAndCheck(t *testing.T) {
	root, p, url := expandProject(t, "18", refusalBase, "")
	wide := "CREATE TABLE account (id int PRIMARY KEY, n bigint);\n"
	put(t, root, "schema/account.sql", wide)
	o := PlanOptions{DB: url, AllowHazards: []string{"all"}}
	r, errs := p.Plan(context.Background(), o)
	if len(errs) > 0 || slices.Contains(codes(r.Warnings), postgres.CodeExpandSuggested) {
		t.Fatalf("suggested for a small table: %v %+v", errs, r.Warnings)
	}
	defer func(size int64) { expandSuggestSize = size }(expandSuggestSize)
	expandSuggestSize = 0
	r, errs = p.Plan(context.Background(), o)
	if len(errs) > 0 || !slices.Contains(codes(r.Warnings), postgres.CodeExpandSuggested) || len(r.Errors) != 0 {
		t.Fatalf("not suggested: %v %+v", errs, r)
	}
	applyOK(t, p, o)
	for using, ok := range map[string]bool{"": true, " using n::bigint": true, " using missing": false} {
		put(t, root, "schema/account.sql", "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer"+using+"\n  n bigint\n);\n")
		l, errs := p.Load(context.Background(), p.WorkingTree())
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		if got := p.checkExpand(context.Background(), l); (len(got) == 0) != ok {
			t.Errorf("using %q: %v", using, got)
		}
	}
}

func TestExpandAnnotationRunsNoQuery(t *testing.T) {
	root, p, url := expandProject(t, "18", refusalBase, "")
	for text, want := range map[string]string{
		"from ) AS (SELECT 1/0":                                  "the type is not valid",
		"from integer); SELECT 1/0; --":                          "the type is not valid",
		"from integer using n) STORED, x int DEFAULT (1":         "the expression is not valid",
		"from numeric(10,2) using n::bigint":                     "",
		"from text[] using cardinality(n)::bigint":               "",
		"from text using replace(n, ')', '(')::bigint":           "",
		"from integer using CASE WHEN (n > 0) THEN n ELSE 0 END": "",
	} {
		put(t, root, "schema/account.sql", "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand "+text+"\n  n bigint\n);\n")
		l, errs := p.Load(context.Background(), p.WorkingTree())
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		got := p.checkExpand(context.Background(), l)
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0].Msg != "@rizome:expand: "+want) {
			t.Errorf("check %q: %v", text, got)
		}
		if want == "" {
			continue
		}
		r, errs := p.Plan(context.Background(), expandOptions(url))
		if len(errs) > 0 || len(r.Errors) != 1 || r.Errors[0].Code != postgres.CodeExpandRefused || !strings.HasSuffix(r.Errors[0].Msg, want) {
			t.Errorf("plan %q: %v %+v", text, errs, r)
		}
	}
}
