package app

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/eularixs/rizome/adapters/postgres"
)

func wideAccount(extra string) string {
	return "CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint\n);\n" + extra
}

func expectText(t *testing.T, url, query, want string) {
	t.Helper()
	if got := urlText(t, url, query); got != want {
		t.Errorf("%s: got %q, want %q", query, got, want)
	}
}

const (
	nType    = "SELECT format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 'account'::regclass AND attname = 'n'"
	leftover = "SELECT count(*)::text FROM pg_attribute WHERE attrelid = 'account'::regclass AND attname LIKE '\\_\\_rz\\_%' AND NOT attisdropped"
)

var expandPoints = []string{"prepared", "backfilled", "ready", "swapped"}

func applyWriting(t *testing.T, p *Project, url string, write func(point string)) {
	t.Helper()
	var seen []string
	o := expandOptions(url)
	o.Hook = func(point string) {
		if slices.Contains(expandPoints, point) {
			seen = append(seen, point)
			write(point)
		}
	}
	applyOK(t, p, o)
	if !slices.Equal(seen, expandPoints) {
		t.Fatalf("points: %v", seen)
	}
}

func TestExpandSafetyUserTriggers(t *testing.T) {
	triggers := "CREATE FUNCTION positive() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN NEW.n := abs(NEW.n); RETURN NEW; END';\n" +
		"CREATE TRIGGER a_positive BEFORE INSERT OR UPDATE ON account FOR EACH ROW EXECUTE FUNCTION positive();\n" +
		"CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN NEW.touched := OLD.touched + 1; RETURN NEW; END';\n" +
		"CREATE TRIGGER b_touch BEFORE UPDATE OF n ON account FOR EACH ROW EXECUTE FUNCTION touch();\n"
	table := func(n string) string {
		return "CREATE TABLE account (\n  id int PRIMARY KEY,\n" + n + ",\n  touched int NOT NULL DEFAULT 0\n);\n" + triggers
	}
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			root, p, url := expandProject(t, v, table("  n integer"),
				"ALTER TABLE account DISABLE TRIGGER a_positive; INSERT INTO account (id, n) SELECT g, -g FROM generate_series(1, 300) g; "+
					"ALTER TABLE account ENABLE TRIGGER a_positive")
			put(t, root, "schema/account.sql", table("  -- @rizome:expand from integer\n  n bigint"))
			next, updates := 1000, 0
			write := func(string) {
				next++
				updates++
				execSQL(t, url, "INSERT INTO account (id, n) VALUES ("+strconv.Itoa(next)+", -"+strconv.Itoa(next)+")")
				execSQL(t, url, "UPDATE account SET n = -(abs(n) + 1000) WHERE id = 1")
				expectText(t, url, "SELECT n::text || ' ' || touched::text FROM account WHERE id = 1",
					strconv.Itoa(1+1000*updates)+" "+strconv.Itoa(updates))
			}
			applyWriting(t, p, url, write)
			write("after apply")
			applyOK(t, p, contractOptions(url))
			write("contracted")
			expectText(t, url, nType, "bigint")
			expectText(t, url, "SELECT count(*)::text FROM account WHERE id <> 1 AND (n <> id OR touched <> 0 OR n IS NULL)", "0")
			expectText(t, url, "SELECT count(*)::text FROM account", strconv.Itoa(300+next-1000))
			expectText(t, url, leftover, "0")
			clean(t, p, url)
		})
	}
}

func TestExpandSafetyForcedRLS(t *testing.T) {
	rls := "ALTER TABLE account ENABLE ROW LEVEL SECURITY;\nALTER TABLE account FORCE ROW LEVEL SECURITY;\n" +
		"CREATE POLICY everyone ON account USING (true) WITH CHECK (true);\n"
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v+"/column grants", func(t *testing.T) {
			root, p, url := expandProject(t, v, refusalBase+rls, "INSERT INTO account SELECT g, g FROM generate_series(1, 300) g")
			database := urlText(t, url, "SELECT current_database()")
			role := "rz_rls_" + strings.TrimPrefix(database, "rizome_")
			execSQL(t, url, "CREATE ROLE "+role+" LOGIN PASSWORD 'x'; GRANT USAGE ON SCHEMA public TO "+role+
				"; GRANT SELECT (id, n), INSERT (id, n), UPDATE (n) ON account TO "+role)
			writerURL := strings.Replace(url, "postgres:postgres@", role+":x@", 1)
			put(t, root, "schema/account.sql", wideAccount(rls))
			next := 1000
			write := func(point string) {
				next++
				for _, q := range []string{
					"INSERT INTO account (id, n) VALUES (" + strconv.Itoa(next) + ", " + strconv.Itoa(next) + ")",
					"UPDATE account SET n = n + 1 WHERE id = 1",
				} {
					if _, err := open(t, writerURL).Exec(q); err != nil {
						t.Errorf("writer at %s: %s: %v", point, q, err)
					}
				}
			}
			applyWriting(t, p, url, write)
			applyOK(t, p, contractOptions(url))
			write("contracted")
			expectText(t, url, nType, "bigint")
			expectText(t, url, "SELECT count(*)::text FROM account WHERE id <> 1 AND n IS DISTINCT FROM id", "0")
			expectText(t, url, "SELECT n::text FROM account WHERE id = 1", strconv.Itoa(1+next-1000))
			expectText(t, url, "SELECT count(*)::text FROM account", strconv.Itoa(300+next-1000))
			expectText(t, url, "SELECT relforcerowsecurity::text FROM pg_class WHERE oid = 'account'::regclass", "true")
			expectText(t, writerURL, "SELECT has_column_privilege('account', 'n', 'UPDATE')::text", "true")
		})
		t.Run("pg"+v+"/filtered apply role", func(t *testing.T) {
			_, root := repoProject(t, "", map[string]string{"schema/account.sql": refusalBase + rls})
			p := opened(t, root)
			url := targetDB(t, v)
			database := urlText(t, url, "SELECT current_database()")
			role := "rz_own_" + strings.TrimPrefix(database, "rizome_")
			execSQL(t, url, "CREATE ROLE "+role+" LOGIN PASSWORD 'x'; GRANT CREATE, CONNECT ON DATABASE "+database+" TO "+role+
				"; ALTER SCHEMA public OWNER TO "+role)
			owner := strings.Replace(url, "postgres:postgres@", role+":x@", 1)
			applyOK(t, p, PlanOptions{DB: owner, AllowHazards: []string{"all"}})
			execSQL(t, url, "INSERT INTO account VALUES (1, 1)")
			before := urlText(t, url, catalogDump)
			put(t, root, "schema/account.sql", wideAccount(rls))
			r := applyBlocked(t, p, expandOptions(owner), postgres.CodeExpandRefused)
			if !strings.Contains(r.Errors[0].Msg, "row level security") {
				t.Errorf("refusal: %v", r.Errors)
			}
			expectText(t, url, catalogDump, before)
		})
	}
}

func TestExpandSafetyReplicaRole(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			root, p, url := expandProject(t, v, refusalBase, "INSERT INTO account SELECT g, g FROM generate_series(1, 300) g")
			put(t, root, "schema/account.sql", wideAccount(""))
			next := 1000
			write := func(point string) {
				next++
				db := open(t, url)
				db.SetMaxOpenConns(1)
				for _, q := range []string{
					"SET session_replication_role = replica",
					"INSERT INTO account (id, n) VALUES (" + strconv.Itoa(next) + ", " + strconv.Itoa(next) + ")",
					"UPDATE account SET n = -id WHERE id = " + strconv.Itoa(next-999),
				} {
					if _, err := db.Exec(q); err != nil {
						t.Errorf("replica at %s: %s: %v", point, q, err)
					}
				}
				if point == "swapped" {
					if _, err := db.Exec("INSERT INTO account VALUES (5000, 1, 1)"); err == nil || !strings.Contains(err.Error(), "name the columns") {
						t.Errorf("positional insert as replica: %v", err)
					}
				}
			}
			applyWriting(t, p, url, write)
			write("after apply")
			applyOK(t, p, contractOptions(url))
			expectText(t, url, nType, "bigint")
			updated := next - 1000
			expectText(t, url, "SELECT count(*)::text FROM account WHERE n IS DISTINCT FROM CASE WHEN id BETWEEN 2 AND "+
				strconv.Itoa(1+updated)+" THEN -id ELSE id END", "0")
			expectText(t, url, "SELECT count(*)::text FROM account", strconv.Itoa(300+updated))
			clean(t, p, url)
		})
	}
}

func TestExpandSafetyFiresTriggers(t *testing.T) {
	triggers := "CREATE FUNCTION keep() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';\n" +
		"CREATE TRIGGER a_before BEFORE UPDATE ON account FOR EACH ROW EXECUTE FUNCTION keep();\n" +
		"CREATE TRIGGER b_after AFTER UPDATE ON account FOR EACH ROW EXECUTE FUNCTION keep();\n" +
		"CREATE TRIGGER c_only_n BEFORE UPDATE OF n ON account FOR EACH ROW EXECUTE FUNCTION keep();\n"
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			root, p, url := expandProject(t, v, refusalBase+triggers, "INSERT INTO account VALUES (1, 1)")
			put(t, root, "schema/account.sql", wideAccount(triggers))
			planned, errs := p.Plan(context.Background(), PlanOptions{DB: url})
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			var others []string
			found := false
			for _, h := range planned.Plan.Hazards {
				if h.Type != postgres.HazardExpandTriggers {
					others = append(others, h.Type)
					continue
				}
				found = true
				if !strings.Contains(h.Message, "a_before, b_after") || strings.Contains(h.Message, "c_only_n") {
					t.Errorf("hazard: %s", h.Message)
				}
			}
			if !found {
				t.Fatalf("hazards: %+v", planned.Plan.Hazards)
			}
			o := PlanOptions{DB: url, AllowHazards: others}
			r := applyBlocked(t, p, o, CodeHazard)
			if len(r.Errors) != 1 || !strings.Contains(r.Errors[0].Msg, postgres.HazardExpandTriggers) || !strings.Contains(r.Errors[0].Msg, "a_before, b_after") {
				t.Errorf("refusal: %v", r.Errors)
			}
			expectText(t, url, nType, "integer")
			expectText(t, url, leftover, "0")
			o.AllowHazards = append(o.AllowHazards, postgres.HazardExpandTriggers)
			applyOK(t, p, o)
			expectText(t, url, nType, "bigint")
		})
	}
}

func TestExpandSafetyTwoTables(t *testing.T) {
	schema := func(account, ledger, note string) string {
		return "CREATE TABLE account (\n  id int PRIMARY KEY,\n" + account + "\n);\nCREATE TABLE ledger (\n  id int PRIMARY KEY,\n" + ledger +
			"\n);\nCREATE TABLE note (\n  id int" + note + "\n);\n"
	}
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			root, p, url := expandProject(t, v, schema("  n integer", "  total integer", ""),
				"INSERT INTO account SELECT g, g FROM generate_series(1, 300) g; INSERT INTO ledger SELECT g, g * 2 FROM generate_series(1, 300) g")
			put(t, root, "schema/account.sql", schema("  -- @rizome:expand from integer\n  n bigint",
				"  -- @rizome:expand from integer\n  total numeric", ",\n  body text"))
			r := applyOK(t, p, expandOptions(url))
			if len(r.Expand) != 2 {
				t.Errorf("expand: %+v", r.Expand)
			}
			if n := openChanges(t, url); n != 2 {
				t.Errorf("open: %d", n)
			}
			clean(t, p, url)
			applyOK(t, p, contractOptions(url))
			if n := openChanges(t, url); n != 0 {
				t.Errorf("open after contract: %d", n)
			}
			expectText(t, url, nType, "bigint")
			expectText(t, url, "SELECT data_type FROM information_schema.columns WHERE table_name = 'ledger' AND column_name = 'total'", "numeric")
			expectText(t, url, "SELECT count(*)::text FROM information_schema.columns WHERE table_name = 'note' AND column_name = 'body'", "1")
			expectText(t, url, "SELECT count(*)::text FROM account a JOIN ledger l USING (id) WHERE a.n = a.id AND l.total = a.id * 2", "300")
			expectText(t, url, "SELECT count(*)::text FROM information_schema.columns WHERE column_name LIKE '\\_\\_rz\\_%'", "0")
			clean(t, p, url)
		})
	}
}

type expandRelease struct {
	p                *Project
	dir, pub         string
	before, after    string
	beforeHCL, newer string
}

func newExpandRelease(t *testing.T) expandRelease {
	t.Helper()
	ctx := context.Background()
	f := expandRelease{dir: t.TempDir()}
	key, pub, errs := Keygen(filepath.Join(f.dir, "k"))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	f.pub = pub
	dir, p := emptyProject(t)
	f.p = p
	put(t, dir, "profiles/main.profile", "profile \"main\" {\n  revision = 1\n  nodes = [\"*\"]\n}\n")
	for _, step := range []struct {
		version, schema string
		bundle, release *string
	}{
		{"1.0.0", refusalBase, &f.before, &f.beforeHCL},
		{"2.0.0", wideAccount(""), &f.after, &f.newer},
	} {
		put(t, dir, "schema/account.sql", step.schema)
		if _, errs := p.CreateVersion(ctx, "main", step.version); len(errs) > 0 {
			t.Fatal(errs)
		}
		out, errs := p.Bundle(ctx, BundleOptions{Version: "main/" + step.version, Out: filepath.Join(f.dir, "bundles", step.version), Key: key})
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		*step.bundle = out
		rel, err := filepath.Rel(filepath.Join(f.dir, "products", "clinic"), out)
		if err != nil {
			t.Fatal(err)
		}
		*step.release = "clinic/" + step.version
		put(t, f.dir, "products/clinic/"+step.version+".hcl", "product \"clinic\" {\n  release = \""+step.version+
			"\"\n\n  database \"main\" {\n    bundle  = \""+filepath.ToSlash(rel)+"\"\n    version = \"main/"+step.version+"\"\n  }\n}\n")
	}
	return f
}

func (f expandRelease) check(t *testing.T, url string) {
	t.Helper()
	expectText(t, url, nType, "bigint")
	if n := openChanges(t, url); n != 1 {
		t.Errorf("open: %d", n)
	}
	applyOK(t, f.p, contractOptions(url))
	expectText(t, url, "SELECT count(*)::text FROM account WHERE n = id", "300")
	expectText(t, url, leftover, "0")
	clean(t, f.p, url)
}

func TestExpandSafetyProductInstall(t *testing.T) {
	ctx := context.Background()
	f := newExpandRelease(t)
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			url := targetDB(t, v)
			s18, s14, cache := scratch(t, "18"), scratch(t, "14"), t.TempDir()
			o := ProductOptions{Release: f.beforeHCL, Dir: f.dir, PubKey: f.pub, DBs: []string{"main=" + url}, AllowHazards: []string{"all"},
				Prepare: func(p *Project) {
					p.UseScratch(s18)
					p.UseScratch(s14)
					p.UseCache(cache)
				}}
			r, errs := ProductInstall(ctx, o)
			if len(errs) > 0 || len(r.Errors) > 0 || !r.Installed {
				t.Fatalf("install: %v %+v", errs, r)
			}
			execSQL(t, url, "INSERT INTO account SELECT g, g FROM generate_series(1, 300) g")
			o.Release, o.AllowHazards = f.newer, nil
			r, errs = ProductInstall(ctx, o)
			if len(errs) > 0 || r.Installed || !slices.Contains(codes(r.Errors), CodeHazard) {
				t.Fatalf("without approval: %v %+v", errs, r)
			}
			expectText(t, url, nType, "integer")
			o.AllowHazards = []string{"all"}
			r, errs = ProductInstall(ctx, o)
			if len(errs) > 0 || len(r.Errors) > 0 || !r.Installed || statuses(r) != "main=installed" {
				t.Fatalf("expand install: %v %+v", errs, r)
			}
			r, errs = ProductInstall(ctx, o)
			if len(errs) > 0 || len(r.Errors) > 0 || statuses(r) != "main=already_installed" {
				t.Errorf("again: %v %+v", errs, r)
			}
			f.check(t, url)
		})
	}
}

func TestExpandSafetyOfflineBundle(t *testing.T) {
	f := newExpandRelease(t)
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			url := targetDB(t, v)
			apply := func(dir string) {
				t.Helper()
				b, errs := Open(dir, io.Discard)
				if len(errs) > 0 {
					t.Fatal(errs)
				}
				b.UseScratch(scratch(t, "18"))
				b.UseScratch(scratch(t, "14"))
				b.UseCache(t.TempDir())
				o := expandOptions(url)
				o.DesiredOptions = DesiredOptions{Bundle: dir, PubKey: f.pub}
				applyOK(t, b, o)
			}
			apply(f.before)
			execSQL(t, url, "INSERT INTO account SELECT g, g FROM generate_series(1, 300) g")
			apply(f.after)
			f.check(t, url)
		})
	}
}

func TestExpandSafetyVerifyFailed(t *testing.T) {
	skip := "CREATE FUNCTION frozen() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END';\n" +
		"CREATE TRIGGER a_frozen BEFORE UPDATE ON account FOR EACH ROW WHEN (OLD.id = 7) EXECUTE FUNCTION frozen();\n"
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			root, p, url := expandProject(t, v, refusalBase+skip, "INSERT INTO account SELECT g, g FROM generate_series(1, 300) g")
			before := urlText(t, url, catalogDump)
			put(t, root, "schema/account.sql", wideAccount(skip))
			r, errs := p.Apply(ctx, expandOptions(url), "test")
			if r != nil {
				errs = append(errs, r.Errors...)
			}
			if (r != nil && r.Applied) || !slices.Contains(codes(errs), postgres.CodeExpandVerify) {
				t.Fatalf("want %s: %v %+v", postgres.CodeExpandVerify, errs, r)
			}
			expectText(t, url, nType, "integer")
			expectText(t, url, "SELECT count(*)::text FROM account WHERE n = id", "300")
			applyOK(t, p, abortOptions(url))
			expectText(t, url, catalogDump, before)
			expectText(t, url, "SELECT count(*)::text FROM account WHERE n = id", "300")
		})
	}
}
