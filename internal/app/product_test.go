package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type productFixture struct {
	dir, pub     string
	billing, ids string
}

const releaseText = `product "clinic-pro" {
  release = "2026.11"

  database "billing" {
    bundle  = "../../bundles/billing/main-1.0.0.bundle"
    version = "main/1.0.0"
  }

  database "identity" {
    bundle  = "../../bundles/identity/main-1.0.0.bundle"
    version = "main/1.0.0"
  }
}
`

func newProduct(t *testing.T) productFixture {
	t.Helper()
	ctx := context.Background()
	f := productFixture{dir: t.TempDir()}
	key, pub, errs := Keygen(filepath.Join(f.dir, "k"))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	f.pub = pub
	for name, schema := range map[string]string{
		"billing":  "CREATE TABLE invoice (id int);\n",
		"identity": "CREATE TABLE account (id int);\n-- @rizome:assert SELECT NOT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'blocked')\n--   | identity is not ready\nCREATE VIEW account_view AS SELECT id FROM account;\n",
	} {
		dir, p := emptyProject(t)
		put(t, dir, "profiles/main.profile", "profile \"main\" {\n  revision = 1\n  nodes = [\"*\"]\n}\n")
		put(t, dir, "schema/t.sql", schema)
		if _, errs := p.CreateVersion(ctx, "main", "1.0.0"); len(errs) > 0 {
			t.Fatal(errs)
		}
		if _, errs := p.Bundle(ctx, BundleOptions{Version: "main/1.0.0", Out: filepath.Join(f.dir, "bundles", name), Key: key}); len(errs) > 0 {
			t.Fatal(errs)
		}
	}
	put(t, f.dir, "products/clinic-pro/2026.11.hcl", releaseText)
	f.billing, f.ids = targetDB(t, "14"), targetDB(t, "18")
	return f
}

func (f productFixture) options(t *testing.T) ProductOptions {
	s18, s14 := scratch(t, "18"), scratch(t, "14")
	cache := t.TempDir()
	return ProductOptions{Release: "clinic-pro/2026.11", Dir: f.dir, PubKey: f.pub,
		DBs: []string{"billing=" + f.billing, "identity=" + f.ids},
		Prepare: func(p *Project) {
			p.UseScratch(s18)
			p.UseScratch(s14)
			p.UseCache(cache)
		}}
}

func countRows(t *testing.T, url, query string) int {
	t.Helper()
	db, err := sql.Open("pgx/v5", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func execOn(t *testing.T, url, query string) {
	t.Helper()
	db, err := sql.Open("pgx/v5", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

const (
	stateSchemas = `SELECT count(*) FROM pg_namespace WHERE nspname = 'rizome_migration'`
	audits       = `SELECT count(*) FROM rizome_migration.audit`
)

func statuses(r *ProductResult) string {
	var out []string
	for _, d := range r.Databases {
		out = append(out, d.Name+"="+d.Status)
	}
	return strings.Join(out, " ")
}

func TestProductInstall(t *testing.T) {
	ctx := context.Background()
	f := newProduct(t)
	r, errs := ProductInstall(ctx, f.options(t))
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Installed || statuses(r) != "billing=installed identity=installed" {
		t.Fatalf("install: %v %+v", errs, r)
	}
	if b, err := json.Marshal(r); err != nil || strings.Contains(string(b), "postgres:postgres") {
		t.Fatalf("result: %v %s", err, b)
	}
	if n := countRows(t, f.billing, `SELECT count(*) FROM rizome_migration.audit WHERE command LIKE '%://%'`); n != 0 {
		t.Fatal("a URL was recorded in the audit log")
	}
	o := f.options(t)
	o.Release = filepath.Join("products", "clinic-pro", "2026.11.hcl")
	r, errs = ProductInstall(ctx, o)
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Installed || statuses(r) != "billing=already_installed identity=already_installed" {
		t.Fatalf("again: %v %+v", errs, r)
	}
	if countRows(t, f.billing, audits) != 1 || countRows(t, f.ids, audits) != 1 {
		t.Fatal("a second run wrote to the targets")
	}
}

func TestProductInstallBlockedAndFailed(t *testing.T) {
	ctx := context.Background()
	f := newProduct(t)

	execOn(t, f.ids, `CREATE SCHEMA blocked`)
	gated, errs := ProductInstall(ctx, f.options(t))
	if len(errs) > 0 || gated.Installed || len(gated.Errors) != 1 || gated.Errors[0].Code != CodeGate ||
		gated.Errors[0].Msg != "identity: identity is not ready" || statuses(gated) != "billing=untouched identity=untouched" {
		t.Fatalf("gate on the second: %v %+v", errs, gated)
	}
	if countRows(t, f.billing, stateSchemas) != 0 || countRows(t, f.ids, stateSchemas) != 0 {
		t.Fatal("a failed gate did not stop the install")
	}
	execOn(t, f.ids, `DROP SCHEMA blocked`)

	execOn(t, f.ids, `CREATE TABLE account (id bigint, secret text)`)
	r, errs := ProductInstall(ctx, f.options(t))
	if len(errs) > 0 || r.Installed || len(r.Errors) == 0 || r.Errors[0].Code != CodeHazard ||
		!strings.HasPrefix(r.Errors[0].Msg, "identity: ") ||
		statuses(r) != "billing=untouched identity=untouched" {
		t.Fatalf("hazard on the second: %v %+v %v", errs, r, r.Errors)
	}
	if countRows(t, f.billing, stateSchemas) != 0 || countRows(t, f.billing, `SELECT count(*) FROM pg_tables WHERE tablename = 'invoice'`) != 0 {
		t.Fatal("a failed check on the second database changed the first")
	}
	execOn(t, f.ids, `DROP TABLE account`)

	execOn(t, f.ids, `CREATE FUNCTION public.refuse() RETURNS event_trigger LANGUAGE plpgsql AS $$
BEGIN IF current_query() LIKE '%account%' THEN RAISE EXCEPTION 'refused by the test'; END IF; END $$;
CREATE EVENT TRIGGER refuse ON ddl_command_start WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION public.refuse()`)
	r, errs = ProductInstall(ctx, f.options(t))
	if len(errs) > 0 || r.Installed || len(r.Errors) != 1 || r.Errors[0].Code != CodeApplyFailed ||
		statuses(r) != "billing=installed identity=failed" ||
		!strings.Contains(r.Errors[0].Msg, "refused by the test") ||
		!strings.Contains(r.Errors[0].Msg, "installed: billing; failed: identity; untouched: none") {
		t.Fatalf("failing apply: %v %+v %v", errs, r, r.Errors)
	}

	execOn(t, f.ids, `DROP EVENT TRIGGER refuse; DROP FUNCTION public.refuse()`)
	r, errs = ProductInstall(ctx, f.options(t))
	if len(errs) > 0 || len(r.Errors) > 0 || !r.Installed || statuses(r) != "billing=already_installed identity=installed" {
		t.Fatalf("rerun: %v %+v %v", errs, r, r.Errors)
	}
	if countRows(t, f.billing, audits) != 1 {
		t.Fatal("the rerun changed the installed database")
	}
}

func TestProductInstallRefusals(t *testing.T) {
	ctx := context.Background()
	f := newProduct(t)
	refused := func(name, code, text string, change func(*ProductOptions)) {
		t.Helper()
		o := f.options(t)
		change(&o)
		r, errs := ProductInstall(ctx, o)
		if r != nil || len(errs) == 0 || errs[0].Code != code || !strings.Contains(errs.Error(), text) || strings.Contains(errs.Error(), "hunter2") {
			t.Errorf("%s: %+v %v", name, r, errs)
		}
		if countRows(t, f.billing, stateSchemas) != 0 || countRows(t, f.ids, stateSchemas) != 0 {
			t.Fatalf("%s: a database was changed", name)
		}
	}
	refused("missing db", CodeBadInput, "no --db for database identity", func(o *ProductOptions) { o.DBs = o.DBs[:1] })
	refused("unknown db", CodeNoTarget, "no database ledger", func(o *ProductOptions) { o.DBs = append(o.DBs, "ledger="+f.ids) })
	refused("same database", CodeBadInput, "the same database", func(o *ProductOptions) { o.DBs[1] = "identity=" + f.billing })
	refused("not a URL", CodeBadInput, "needs a postgres:// URL", func(o *ProductOptions) { o.DBs[1] = "identity=password=hunter2" })
	refused("URL without a name", CodeBadInput, "is not <database>=<url>", func(o *ProductOptions) {
		o.DBs[1] = "postgres://u:hunter2@localhost/x?sslmode=disable"
	})
	refused("unreachable", CodeTargetDown, "identity: ", func(o *ProductOptions) {
		o.DBs[1] = "identity=postgres://u:hunter2@127.0.0.1:1/x?password=hunter2"
	})
	refused("bad option", CodeTargetDown, "identity: ", func(o *ProductOptions) {
		o.DBs[1] = "identity=postgres://u@127.0.0.1:1/x?password=hunter2&sslmode=nope"
	})

	locked, err := sql.Open("pgx/v5", f.ids)
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Close()
	conn, err := locked.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock(hashtext('rizome_migration'))"); err != nil {
		t.Fatal(err)
	}
	refused("locked", CodeLocked, "identity: ", func(*ProductOptions) {})
	_ = conn.Close()
	locked.Close()

	release := "products/clinic-pro/2026.11.hcl"
	put(t, f.dir, release, strings.Replace(releaseText, `version = "main/1.0.0"`, `version = "main/1.0.1"`, 1))
	refused("version mismatch", CodeVersionPins, "billing: the release pins main/1.0.1", func(*ProductOptions) {})
	put(t, f.dir, release, releaseText)
	refused("wrong release", CodeFiles, "declares clinic-pro/2026.11", func(o *ProductOptions) {
		put(t, f.dir, "products/clinic-pro/2026.12.hcl", releaseText)
		o.Release = "clinic-pro/2026.12"
	})

	put(t, f.dir, "bundles/identity/main-1.0.0.bundle/schema/tables/account.sql", "CREATE TABLE x (a int);\n")
	refused("tampered", CodeSignature, "identity: ", func(*ProductOptions) {})
}

func TestProductInstallTwice(t *testing.T) {
	ctx := context.Background()
	f := newProduct(t)
	options := []ProductOptions{f.options(t), f.options(t)}
	slices.Reverse(options[1].DBs)
	results := make([]*ProductResult, len(options))
	failures := make([]error, len(options))
	var wg sync.WaitGroup
	for i, o := range options {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, errs := ProductInstall(ctx, o)
			results[i] = r
			if len(errs) > 0 {
				failures[i] = errs
			}
		}()
	}
	wg.Wait()
	ok := 0
	for i, r := range results {
		switch {
		case failures[i] != nil:
			if !strings.Contains(failures[i].Error(), CodeLocked) {
				t.Fatal(failures[i])
			}
		case r.Installed && len(r.Errors) == 0:
			ok++
		default:
			t.Fatalf("%+v %v", r, r.Errors)
		}
	}
	if ok == 0 || countRows(t, f.billing, audits) != 1 || countRows(t, f.ids, audits) != 1 {
		t.Fatalf("%d runs succeeded, %v", ok, failures)
	}
}
