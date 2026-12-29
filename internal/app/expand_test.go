package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func open(t *testing.T, url string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx/v5", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func urlText(t *testing.T, url, query string) string {
	t.Helper()
	var s string
	if err := open(t, url).QueryRow(query).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s
}

const catalogDump = `SELECT string_agg(line, E'\n' ORDER BY line) FROM (
	SELECT format('col %s.%s %s %s %s %s %s', c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
		pg_get_expr(d.adbin, d.adrelid), a.attacl, col_description(c.oid, a.attnum)) AS line
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'v')
	UNION ALL SELECT format('idx %s %s', pg_get_indexdef(i.indexrelid), obj_description(i.indexrelid, 'pg_class'))
		FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid WHERE c.relnamespace = 'public'::regnamespace
	UNION ALL SELECT format('con %s %s %s %s', conname, pg_get_constraintdef(oid), convalidated, obj_description(oid, 'pg_constraint'))
		FROM pg_constraint WHERE connamespace = 'public'::regnamespace
	UNION ALL SELECT format('trg %s', pg_get_triggerdef(oid)) FROM pg_trigger WHERE NOT tgisinternal
	UNION ALL SELECT format('pol %s %s %s', polname, pg_get_expr(polqual, polrelid), pg_get_expr(polwithcheck, polrelid)) FROM pg_policy
	UNION ALL SELECT format('view %s %s %s %s', relname, pg_get_viewdef(oid), relacl, obj_description(oid, 'pg_class'))
		FROM pg_class WHERE relkind = 'v' AND relnamespace = 'public'::regnamespace
	UNION ALL SELECT format('seq %s %s %s', c.relname, s.seqtypid::regtype, (SELECT a.attname FROM pg_depend d JOIN pg_attribute a
			ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid WHERE d.objid = c.oid AND d.deptype = 'a'))
		FROM pg_sequence s JOIN pg_class c ON c.oid = s.seqrelid WHERE c.relnamespace = 'public'::regnamespace
	UNION ALL SELECT format('fn %s', proname) FROM pg_proc WHERE pronamespace = 'rizome_migration'::regnamespace
) x`

type writerCase struct {
	name, before, after, seed string
	key                       []string
	insert                    func(w, n int, v string) (string, []any)
	where                     func(key string) string
	value                     string
	setKey                    func(w, n int) (string, string)
	convert                   func(string) string
}

func digits(n int) string {
	if n%7 == 0 {
		return "NULL"
	}
	return "'" + strconv.Itoa(n%100000) + "'"
}

func writerCases() []writerCase {
	same := func(s string) string { return s }
	return []writerCase{
		{
			name:   "serial primary key",
			before: "CREATE TABLE account (id serial PRIMARY KEY, v text);\nCREATE INDEX account_v_id_idx ON account (v, id);\n",
			after: "CREATE TABLE account (\n  -- @rizome:expand from integer\n  id bigserial PRIMARY KEY,\n  v text\n);\n" +
				"CREATE INDEX account_v_id_idx ON account (v, id);\n",
			seed:  "INSERT INTO account (v) SELECT (g % 100000)::text FROM generate_series(1, 4000) g",
			key:   []string{"id"},
			value: "v",
			insert: func(w, n int, v string) (string, []any) {
				return fmt.Sprintf("INSERT INTO account (id, v) VALUES (%d, %s)", (w+1)*1000000+n, v), nil
			},
			where:   func(k string) string { return "id = " + k },
			setKey:  func(w, n int) (string, string) { k := strconv.Itoa((w+1)*1000000 + n); return "id = " + k, k },
			convert: same,
		},
		{
			name:   "text to integer",
			before: "CREATE TABLE account (id int PRIMARY KEY, age text);\nCREATE INDEX account_age_idx ON account (age);\n",
			after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from text using NULLIF(age, '')::integer\n  age integer\n);\n" +
				"CREATE INDEX account_age_idx ON account (age);\n",
			seed:  "INSERT INTO account SELECT g, CASE WHEN g % 11 = 0 THEN '' ELSE (g % 100000)::text END FROM generate_series(1, 4000) g",
			key:   []string{"id"},
			value: "age",
			insert: func(w, n int, v string) (string, []any) {
				return fmt.Sprintf("INSERT INTO account (id, age) VALUES (%d, %s)", (w+1)*1000000+n, v), nil
			},
			where:   func(k string) string { return "id = " + k },
			setKey:  func(w, n int) (string, string) { k := strconv.Itoa((w+1)*1000000 + n); return "id = " + k, k },
			convert: same,
		},
		{
			name:   "composite key",
			before: "CREATE TABLE account (a int, b text, qty int NOT NULL, CONSTRAINT account_pkey PRIMARY KEY (a, b));\n",
			after: "CREATE TABLE account (\n  a int,\n  b text,\n  -- @rizome:expand from integer\n  qty bigint NOT NULL,\n" +
				"  CONSTRAINT account_pkey PRIMARY KEY (a, b)\n);\n",
			seed:  "INSERT INTO account SELECT g / 10, 'k' || (g % 10), g % 100000 FROM generate_series(1, 4000) g",
			key:   []string{"a", "b"},
			value: "qty",
			insert: func(w, n int, v string) (string, []any) {
				if v == "NULL" {
					v = "'0'"
				}
				return fmt.Sprintf("INSERT INTO account (a, b, qty) VALUES (%d, 'w%d', %s)", (w+1)*1000000+n, w, v), nil
			},
			where: func(k string) string {
				a, b, _ := strings.Cut(k, "|")
				return "a = " + a + " AND b = '" + b + "'"
			},
			setKey: func(w, n int) (string, string) {
				a := strconv.Itoa((w+1)*1000000 + n)
				return "a = " + a, a
			},
			convert: same,
		},
	}
}

const writers = 8

type writer struct {
	w, n  int
	truth map[string]string
	done  atomic.Int64
	worst time.Duration
	err   error
}

func rowsOf(t *testing.T, db *sql.DB, c writerCase) map[string]string {
	t.Helper()
	key := "(" + c.key[0] + ")::text"
	if len(c.key) == 2 {
		key = c.key[0] + "::text || '|' || " + c.key[1]
	}
	rows, err := db.Query("SELECT " + key + ", coalesce(" + c.value + "::text, 'NULL') FROM account")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (w *writer) key(c writerCase) string {
	if len(c.key) == 2 {
		return fmt.Sprintf("%d|w%d", (w.w+1)*1000000+w.n, w.w)
	}
	return strconv.Itoa((w.w+1)*1000000 + w.n)
}

func stored(literal string) string { return strings.Trim(literal, "'") }

func (w *writer) run(ctx context.Context, db *sql.DB, c writerCase) {
	keys := slices.Sorted(mapKeys(w.truth))
	pick := func() (int, string) {
		if len(keys) == 0 {
			return -1, ""
		}
		i := rand.IntN(len(keys))
		return i, keys[i]
	}
	for ctx.Err() == nil {
		w.n++
		v := digits(rand.IntN(1000000))
		if c.value == "qty" && v == "NULL" {
			v = "'0'"
		}
		var q string
		var apply func()
		i, k := pick()
		switch op := rand.IntN(10); {
		case op < 3 || i < 0:
			q, _ = c.insert(w.w, w.n, v)
			k = w.key(c)
			apply = func() { w.truth[k] = stored(v); keys = append(keys, k) }
		case op < 6:
			q = "UPDATE account SET " + c.value + " = " + v + " WHERE " + c.where(k)
			apply = func() { w.truth[k] = stored(v) }
		case op < 7:
			if len(c.key) == 2 {
				a, b, _ := strings.Cut(k, "|")
				q = fmt.Sprintf("INSERT INTO account (a, b, qty) VALUES (%s, '%s', %s) ON CONFLICT (a, b) DO UPDATE SET qty = EXCLUDED.qty", a, b, v)
			} else {
				q = fmt.Sprintf("INSERT INTO account (id, %s) VALUES (%s, %s) ON CONFLICT (id) DO UPDATE SET %s = EXCLUDED.%s", c.value, k, v, c.value, c.value)
			}
			apply = func() { w.truth[k] = stored(v) }
		case op < 8:
			q = "DELETE FROM account WHERE " + c.where(k)
			apply = func() {
				delete(w.truth, k)
				keys = slices.Delete(keys, i, i+1)
			}
		default:
			set, next := c.setKey(w.w, w.n)
			if len(c.key) == 2 {
				_, b, _ := strings.Cut(k, "|")
				next += "|" + b
			}
			q = "UPDATE account SET " + set + " WHERE " + c.where(k)
			apply = func() {
				w.truth[next] = w.truth[k]
				delete(w.truth, k)
				keys[i] = next
			}
		}
		start := time.Now()
		res, err := db.ExecContext(context.Background(), q, pgx.QueryExecModeSimpleProtocol)
		w.worst = max(w.worst, time.Since(start))
		var pe *pgconn.PgError
		switch {
		case errors.As(err, &pe) && pe.Code == "23505" && strings.HasPrefix(pe.ConstraintName, "__rz_"):
			continue
		case err != nil:
			w.err = fmt.Errorf("%s: %w", q, err)
			return
		}
		if n, _ := res.RowsAffected(); n != 1 {
			w.err = fmt.Errorf("%s: %d rows", q, n)
			return
		}
		apply()
		w.done.Add(1)
	}
}

func TestExpandWriters(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		for _, c := range writerCases() {
			t.Run("pg"+v+"/"+c.name, func(t *testing.T) { expandWriters(t, v, c) })
		}
	}
}

func expandProject(t *testing.T, v, before, seed string) (string, *Project, string) {
	t.Helper()
	_, root := repoProject(t, "", map[string]string{"schema/account.sql": before})
	p := opened(t, root)
	url := targetDB(t, v)
	applyOK(t, p, PlanOptions{DB: url, AllowHazards: []string{"all"}})
	if seed != "" {
		execSQL(t, url, seed)
	}
	return root, p, url
}

func expandOptions(url string) PlanOptions {
	return PlanOptions{DB: url, AllowHazards: []string{"all"}, BatchSize: 100}
}

func expandWriters(t *testing.T, v string, c writerCase) {
	root, p, url := expandProject(t, v, c.before, c.seed)
	db := open(t, url)
	db.SetMaxOpenConns(writers + 2)
	seeded := rowsOf(t, db, c)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	all := make([]*writer, writers)
	for i := range all {
		all[i] = &writer{w: i, truth: map[string]string{}}
	}
	i := 0
	for _, k := range slices.Sorted(mapKeys(seeded)) {
		val := seeded[k]
		if val == "" {
			val = "NULL"
		}
		if c.value == "age" && k == "11" {
			continue
		}
		all[i%writers].truth[k] = val
		i++
	}
	var wg sync.WaitGroup
	for _, w := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.run(ctx, db, c)
		}()
	}
	progress := func() {
		for _, w := range all {
			from := w.done.Load()
			for deadline := time.Now().Add(10 * time.Second); w.done.Load() < from+3; {
				if time.Now().After(deadline) {
					t.Errorf("writer %d is stuck", w.w)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	progress()
	points := map[string]int{}
	o := expandOptions(url)
	o.BatchDelay = 20 * time.Millisecond
	ops := map[string]int64{}
	o.Hook = func(point string) {
		points[point]++
		if point != "swap-uncommitted" && point != "batch-uncommitted" && point != "contract-uncommitted" {
			progress()
			for _, w := range all {
				ops[point] += w.done.Load()
			}
		}
	}
	put(t, root, "schema/account.sql", c.after)
	r := applyOK(t, p, o)
	progress()
	contract := PlanOptions{DB: url, Phase: "contract", Hook: o.Hook}
	if c.value == "age" {
		applyBlocked(t, p, contract, postgres.CodeExpandUnfilled)
		contract.ForceContract, contract.AllowHazards = true, []string{"DELETES_DATA"}
	}
	applyOK(t, p, contract)
	progress()
	cancel()
	wg.Wait()

	truth := map[string]string{}
	if c.value == "age" {
		truth["11"] = "NULL"
	}
	for _, w := range all {
		if w.err != nil {
			t.Error(w.err)
		}
		if w.worst > 3*time.Second {
			t.Errorf("writer %d waited %s", w.w, w.worst)
		}
		for k, val := range w.truth {
			truth[k] = c.convert(val)
		}
	}
	got := rowsOf(t, db, c)
	bad := 0
	for k, want := range truth {
		if have, ok := got[k]; !ok || have != want {
			bad++
			if bad < 10 {
				t.Errorf("row %s: have %q (%v), want %q", k, have, ok, want)
			}
		}
	}
	if bad > 0 || len(got) != len(truth) {
		t.Fatalf("%d wrong or lost, %d rows, want %d", bad, len(got), len(truth))
	}
	if len(r.Expand) != 1 || points["backfilled"] != 1 || points["swapped"] != 1 {
		t.Fatalf("not an expand: %+v %v", r.Expand, points)
	}
	if during := ops["backfilled"] - ops["prepared"]; during < writers*20 {
		t.Fatalf("only %d writes during the backfill", during)
	} else {
		t.Logf("%d writes during the backfill, %d batches", during, points["batch-uncommitted"])
	}
	clean(t, p, url)
	if openChanges(t, url) != 0 || points["contracted"] != 1 {
		t.Fatal("not contracted")
	}
}

func clean(t *testing.T, p *Project, url string) {
	t.Helper()
	ctx := context.Background()
	st, errs := p.Status(ctx, url, "")
	if len(errs) > 0 || len(st.Drift) != 0 || len(st.Pending) != 0 {
		t.Fatalf("drift while open: %v %+v", errs, st)
	}
	r, errs := p.Plan(ctx, PlanOptions{DB: url})
	if len(errs) > 0 || len(r.Errors) != 0 || !r.Plan.Empty() || len(r.Changes) != 0 {
		t.Fatalf("plan after swap: %v %+v", errs, r)
	}
	pulled, errs := p.Pull(ctx, url, true)
	if len(errs) > 0 || len(pulled.Written) != 0 || len(pulled.Changed) != 0 {
		t.Fatalf("pull: %v %+v", errs, pulled)
	}
}

const preserveBefore = `CREATE TABLE account (
  id int PRIMARY KEY,
  n int NOT NULL DEFAULT 5 CHECK (n > 0),
  ref int,
  CONSTRAINT account_ref_key UNIQUE (ref),
  CONSTRAINT account_n_small CHECK (n < 100000)
);
CREATE TABLE other (id int PRIMARY KEY);
CREATE TABLE child (id serial PRIMARY KEY, n int CONSTRAINT child_n_fk REFERENCES other (id));
CREATE INDEX account_n_idx ON account ((n + 1)) WHERE n > 2;
CREATE INDEX account_n_hash ON account USING hash (n);
CREATE VIEW account_view AS SELECT id, n FROM account;
CREATE VIEW account_view_view AS SELECT n FROM account_view;
CREATE FUNCTION account_total() RETURNS bigint LANGUAGE sql BEGIN ATOMIC SELECT sum(n) FROM account; END;
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER a_touch BEFORE UPDATE OF n ON account FOR EACH ROW WHEN (NEW.n > 0) EXECUTE FUNCTION touch();
ALTER TABLE account ENABLE ROW LEVEL SECURITY;
CREATE POLICY account_all ON account USING (n > 0) WITH CHECK (n > 0);
`

func TestExpandPreserves(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) { expandPreserves(t, v) })
	}
}

func expandPreserves(t *testing.T, v string) {
	root, p, url := expandProject(t, v, preserveBefore, "INSERT INTO other VALUES (1), (2); INSERT INTO account SELECT g, g, g FROM generate_series(1, 50) g")
	role := "rz_app_" + strings.TrimPrefix(urlText(t, url, "SELECT current_database()"), "rizome_")
	execSQL(t, url, "CREATE ROLE "+role+" LOGIN PASSWORD 'x'; GRANT USAGE ON SCHEMA public TO "+role+"; GRANT SELECT (n), INSERT (id, n), UPDATE (n) ON account TO "+role+
		"; GRANT SELECT (id) ON account TO "+role+"; GRANT SELECT ON account_view TO "+role+
		"; COMMENT ON COLUMN account.n IS 'the n'; COMMENT ON INDEX account_n_hash IS 'h'; COMMENT ON CONSTRAINT account_n_small ON account IS 'small'"+
		"; COMMENT ON VIEW account_view IS 'view'; ALTER TABLE account ALTER COLUMN n SET STATISTICS 77"+
		"; CREATE POLICY account_app ON account TO "+role+" USING (true)")
	execSQL(t, url, "DROP POLICY account_app ON account")
	before := urlText(t, url, catalogDump)
	after := strings.Replace(preserveBefore, "  n int NOT NULL", "  -- @rizome:expand from integer\n  n bigint NOT NULL", 1)
	put(t, root, "schema/account.sql", after)
	o := expandOptions(url)
	app := open(t, strings.Replace(url, "postgres:postgres@", role+":x@", 1))
	wrote := 0
	o.Hook = func(point string) {
		if point == "swap-uncommitted" || point == "batch-uncommitted" {
			return
		}
		if point == "ready" {
			midChange(t, p, url)
		}
		wrote++
		if _, err := app.Exec(fmt.Sprintf("INSERT INTO account (id, n) VALUES (%d, %d)", 1000+wrote, wrote+1)); err != nil {
			t.Errorf("%s: %v", point, err)
		}
		if _, err := app.Exec(fmt.Sprintf("UPDATE account SET n = %d WHERE id = %d", 500+wrote, wrote)); err != nil {
			t.Errorf("%s: %v", point, err)
		}
	}
	applyOK(t, p, o)
	if wrote < 5 || count(t, url, "SELECT count(*)::int FROM account") != 50+wrote {
		t.Fatalf("writes lost: %d", wrote)
	}
	if n := count(t, url, fmt.Sprintf("SELECT count(*)::int FROM account WHERE (id <= %d AND n <> 500 + id) OR (id > 1000 AND n <> id - 999) OR (id > %d AND id <= 50 AND n <> id)", wrote, wrote)); n != 0 {
		t.Fatalf("%d wrong values", n)
	}
	clean(t, p, url)
	got := urlText(t, url, catalogDump)
	strip := func(s string) string {
		var keep []string
		for _, line := range strings.Split(s, "\n") {
			if strings.Contains(line, "__rz_") || strings.Contains(line, "~rizome") || strings.HasPrefix(line, "fn ") {
				continue
			}
			for _, rel := range []string{"account", "account_view", "account_view_view"} {
				line = strings.ReplaceAll(line, "col "+rel+".n bigint", "col "+rel+".n integer")
			}
			keep = append(keep, line)
		}
		return strings.Join(keep, "\n")
	}
	if a, b := strip(before), strip(got); a != b {
		t.Errorf("not preserved:\n%s\n---\n%s", a, b)
	}
	if count(t, url, "SELECT attstattarget::int FROM pg_attribute WHERE attrelid = 'account'::regclass AND attname = 'n'") != 77 {
		t.Error("statistics target lost")
	}
}

func midChange(t *testing.T, p *Project, url string) {
	t.Helper()
	ctx := context.Background()
	st, errs := p.Status(ctx, url, "")
	if len(errs) > 0 || len(st.Drift) != 0 || len(st.Expand) != 1 || st.Expand[0].Phase != postgres.PhaseReady {
		t.Errorf("status while open: %v %+v", errs, st)
	}
	r, errs := p.Plan(ctx, expandOptions(url))
	if len(errs) > 0 || len(r.Errors) != 0 || len(r.Drift) != 0 || len(r.Expand) != 1 || !r.Plan.Empty() {
		t.Errorf("plan while open: %v %+v", errs, r)
	}
	pulled, errs := p.Pull(ctx, url, true)
	if len(errs) > 0 || strings.Contains(fmt.Sprintf("%+v", pulled), "__rz_") {
		t.Errorf("pull while open: %v %+v", errs, pulled)
	}
	if _, errs := p.Apply(ctx, expandOptions(url), "second"); !slices.Contains(codes(errs), CodeLocked) {
		t.Errorf("a second apply was not locked out: %v", errs)
	}
}

func TestExpandMore(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v+"/long names and outgoing key", func(t *testing.T) {
			table, column := strings.Repeat("t", 63), strings.Repeat("c", 63)
			before := "CREATE TABLE o (id bigint PRIMARY KEY);\nCREATE TABLE " + table + " (\n  id int PRIMARY KEY,\n  " + column +
				" int CONSTRAINT long_fk REFERENCES o (id)\n);\nCREATE INDEX long_idx ON " + table + " (" + column + ");\n"
			root, p, url := expandProject(t, v, before, "INSERT INTO o VALUES (1); INSERT INTO "+table+" SELECT g, 1 FROM generate_series(1, 300) g")
			put(t, root, "schema/account.sql", strings.Replace(before, "  "+column+" int", "  -- @rizome:expand from integer\n  "+column+" bigint", 1))
			applyOK(t, p, expandOptions(url))
			clean(t, p, url)
			if n := count(t, url, "SELECT count(*)::int FROM "+table+" WHERE "+column+" = 1 AND pg_typeof("+column+") = 'bigint'::regtype"); n != 300 {
				t.Fatalf("%d rows", n)
			}
			if _, err := open(t, url).Exec("INSERT INTO " + table + " (id, " + column + ") VALUES (1000, 2)"); err == nil {
				t.Fatal("the foreign key is gone")
			}
		})
		t.Run("pg"+v+"/with a change elsewhere", func(t *testing.T) {
			root, p, url := expandProject(t, v, refusalBase+"CREATE TABLE o (id int PRIMARY KEY);\n",
				"INSERT INTO account SELECT g, g FROM generate_series(1, 300) g")
			put(t, root, "schema/account.sql", "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint\n);\n"+
				"CREATE TABLE o (id int PRIMARY KEY, extra text);\n")
			applyOK(t, p, expandOptions(url))
			clean(t, p, url)
			execSQL(t, url, "INSERT INTO o (id, extra) VALUES (1, 'x')")
		})
		t.Run("pg"+v+"/skip backfill", func(t *testing.T) {
			root, p, url := expandProject(t, v, refusalBase, "INSERT INTO account SELECT g, g FROM generate_series(1, 300) g")
			put(t, root, "schema/account.sql", "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint\n);\n")
			o := expandOptions(url)
			o.SkipBackfill = true
			o.Hook = func(point string) {
				if point == "prepared" {
					execSQL(t, url, "UPDATE account SET n = 7 WHERE id = 1")
				}
			}
			applyOK(t, p, o)
			clean(t, p, url)
			if count(t, url, "SELECT count(*)::int FROM account WHERE n IS NULL") != 299 || count(t, url, "SELECT n::int FROM account WHERE id = 1") != 7 {
				t.Fatal("wrong values")
			}
		})
	}
}

const refusalBase = "CREATE TABLE account (id int PRIMARY KEY, n int);\n"

const lateTrigger = "CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';\n" +
	"CREATE TRIGGER \"~zz\" BEFORE INSERT ON account FOR EACH ROW EXECUTE FUNCTION f();\n"

func TestExpandRefusals(t *testing.T) {
	wide := func(extra string) string {
		return "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint\n);\n" + extra
	}
	for _, c := range []struct {
		name, before, sql, after, code string
	}{
		{name: "incoming foreign key", before: "CREATE TABLE account (id int PRIMARY KEY, n int UNIQUE);\nCREATE TABLE child (n int REFERENCES account (n));\n",
			after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint UNIQUE\n);\nCREATE TABLE child (n int REFERENCES account (n));\n"},
		{name: "partitioned", before: "CREATE TABLE account (id int, n int, PRIMARY KEY (id)) PARTITION BY RANGE (id);\n",
			after: "CREATE TABLE account (\n  id int,\n  -- @rizome:expand from integer\n  n bigint,\n  CONSTRAINT account_pkey PRIMARY KEY (id)) PARTITION BY RANGE (id);\n"},
		{name: "materialized view", before: refusalBase + "CREATE MATERIALIZED VIEW m AS SELECT n FROM account;\n",
			after: wide("CREATE MATERIALIZED VIEW m AS SELECT n FROM account;\n")},
		{name: "unmanaged view", sql: "CREATE VIEW hand AS SELECT n FROM account", after: wide("")},
		{name: "publication", sql: "CREATE PUBLICATION p FOR ALL TABLES", after: wide("")},
		{name: "late trigger", before: refusalBase + lateTrigger, after: wide(lateTrigger)},
		{name: "extended statistics", sql: "CREATE STATISTICS s ON id, n FROM account", after: wide("")},
		{name: "no key", before: "CREATE TABLE account (id int, n int);\n",
			after: "CREATE TABLE account (\n  id int,\n  -- @rizome:expand from integer\n  n bigint\n);\n", code: postgres.CodeExpandNoKey},
		{name: "stale annotation", after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from text\n  n bigint\n);\n"},
		{name: "identity", before: "CREATE TABLE account (id int PRIMARY KEY, n int GENERATED ALWAYS AS IDENTITY);\n",
			after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint GENERATED ALWAYS AS IDENTITY\n);\n"},
		{name: "generated from it", before: "CREATE TABLE account (id int PRIMARY KEY, n int, d int GENERATED ALWAYS AS (n * 2) STORED);\n",
			after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint,\n  d int GENERATED ALWAYS AS (n * 2) STORED\n);\n"},
		{name: "cascading foreign key from it", before: "CREATE TABLE o (id bigint PRIMARY KEY);\nCREATE TABLE account (id int PRIMARY KEY, n int REFERENCES o (id) ON DELETE SET NULL);\n",
			after: "CREATE TABLE o (id bigint PRIMARY KEY);\nCREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint REFERENCES o (id) ON DELETE SET NULL\n);\n"},
		{name: "another change on the table", after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint,\n  extra int\n);\n"},
		{name: "no cast", after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n boolean\n);\n"},
		{name: "volatile using", after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer using n + random()\n  n bigint\n);\n"},
		{name: "using another column", after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer using n + id\n  n bigint\n);\n"},
		{name: "renamed", after: "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  -- @rizome:renamed-from column:public.account.n\n  m bigint\n);\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.before == "" {
				c.before = refusalBase
			}
			if c.code == "" {
				c.code = postgres.CodeExpandRefused
			}
			root, p, url := expandProject(t, "18", c.before, "")
			if c.sql != "" {
				execSQL(t, url, c.sql)
			}
			dump := urlText(t, url, catalogDump)
			put(t, root, "schema/account.sql", c.after)
			r, errs := p.Apply(context.Background(), expandOptions(url), "test")
			var got []string
			if r != nil {
				got = codes(r.Errors)
			}
			got = append(got, codes(errs)...)
			if (r != nil && r.Applied) || !slices.Contains(got, c.code) {
				t.Fatalf("want %s: %v %+v", c.code, errs, r)
			}
			if dump != urlText(t, url, catalogDump) {
				t.Fatal("something changed")
			}
		})
	}
}

func TestExpandBadData(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) { expandBadData(t, v) })
	}
}

func expandBadData(t *testing.T, v string) {
	const before = "CREATE TABLE account (id int PRIMARY KEY, n text);\n"
	for _, c := range []struct{ name, seed, after, want string }{
		{"not a number", "INSERT INTO account SELECT g, CASE WHEN g = 731 THEN 'x' ELSE g::text END FROM generate_series(1, 1000) g",
			"n integer", "(id=731)"},
		{"out of range", "INSERT INTO account VALUES (1, '1'), (2, '99999')", "n smallint", "(id=2)"},
		{"too long", "INSERT INTO account VALUES (1, 'ab'), (2, 'abc')", "n varchar(2)", "(id=2)"},
		{"null", "INSERT INTO account VALUES (1, '1'), (2, '')", "n integer NOT NULL", "null"},
		{"duplicate", "INSERT INTO account VALUES (1, '1'), (2, '01')", "n integer UNIQUE", "collide"},
	} {
		start := before
		if strings.Contains(c.after, "NOT NULL") {
			start = "CREATE TABLE account (id int PRIMARY KEY, n text NOT NULL);\n"
		}
		if strings.Contains(c.after, "UNIQUE") {
			start = "CREATE TABLE account (id int PRIMARY KEY, n text UNIQUE);\n"
		}
		root, p, url := expandProject(t, v, start, c.seed)
		dump := urlText(t, url, catalogDump)
		using := " using n::" + strings.Fields(c.after)[1]
		if c.name == "null" {
			using = " using NULLIF(n, '')::integer"
		}
		if c.name == "too long" {
			using = " using n"
		}
		put(t, root, "schema/account.sql", "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from text"+using+"\n  "+c.after+"\n);\n")
		r := applyBlocked(t, p, expandOptions(url), postgres.CodeExpandConversion)
		if !strings.Contains(r.Errors[0].Msg, c.want) {
			t.Errorf("%s: %s", c.name, r.Errors[0].Msg)
		}
		if dump != urlText(t, url, catalogDump) || count(t, url, "SELECT count(*)::int FROM rizome_migration.node_state WHERE node_id = 'column:public.account.n' AND live_hash = ''") != 0 {
			t.Fatalf("%s: something changed", c.name)
		}
	}
}
