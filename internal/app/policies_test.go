package app

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/state"
)

func securitySQL(t *testing.T, replace ...string) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/policies/schema/policies.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for i := 0; i < len(replace); i += 2 {
		if !strings.Contains(s, replace[i]) {
			t.Fatalf("fixture has no %q", replace[i])
		}
		s = strings.Replace(s, replace[i], replace[i+1], 1)
	}
	return s
}

func securityRoles(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, r := range []string{"rz_user", "rz_admin", "rz_api"} {
		mustExec(t, db, `DO $r$ BEGIN CREATE ROLE `+r+` NOLOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $r$`)
	}
}

func as(t *testing.T, db *sql.DB, role, user, query string) (string, error) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{"SET LOCAL ROLE " + role, "SELECT set_config('app.user', '" + user + "', true)"} {
		if _, err := tx.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	var out string
	if err := tx.QueryRow(query).Scan(&out); err != nil {
		return "", err
	}
	return out, tx.Commit()
}

func expect(t *testing.T, db *sql.DB, role, query, want string) {
	t.Helper()
	got, err := as(t, db, role, "ann", query)
	if want == "denied" {
		if err == nil || !strings.Contains(err.Error(), "permission denied") && !strings.Contains(err.Error(), "row-level security") {
			t.Errorf("%s: %s: want denied, got %q %v", role, query, got, err)
		}
		return
	}
	if err != nil || got != want {
		t.Errorf("%s: %s: got %q %v, want %q", role, query, got, err, want)
	}
}

func driftNodes(t *testing.T, p *Project, url string) []string {
	t.Helper()
	r, errs := p.Status(context.Background(), url, "")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	var out []string
	for _, d := range r.Drift {
		out = append(out, d.Node)
	}
	return out
}

const (
	countNotes = `SELECT count(*)::text FROM note`
	insertOwn  = `INSERT INTO note (owner, body) VALUES ('ann', 'mine') RETURNING owner`
	insertBob  = `INSERT INTO note (owner, body) VALUES ('bob', 'x') RETURNING owner`
)

func TestPoliciesLifecycle(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p, write := objectsProject(t)
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			securityRoles(t, db)

			write(securitySQL(t))
			r := applyAll(t, p, url)
			if len(r.Plan.Steps) != 1 {
				t.Fatalf("one transaction expected:\n%s", r.SQL)
			}
			mustExec(t, db, `INSERT INTO note (owner, body, secret) VALUES ('bob', 'his', 's')`, `INSERT INTO billing.invoice VALUES (1, 5)`,
				`REFRESH MATERIALIZED VIEW note_count`)
			expect(t, db, "rz_user", insertOwn, "ann")
			expect(t, db, "rz_user", countNotes, "1")
			expect(t, db, "rz_user", insertBob, "denied")
			expect(t, db, "rz_user", `UPDATE note SET body = 'y' RETURNING body`, "denied")
			expect(t, db, "rz_admin", `SELECT count(id)::text FROM note`, "2")
			expect(t, db, "rz_admin", `SELECT max(secret) FROM note`, "denied")
			expect(t, db, "rz_user", `SELECT total::text FROM billing.invoice`, "5")
			expect(t, db, "rz_user", `SELECT max(owner) FROM note_count`, "bob")
			expect(t, db, "rz_user", `SELECT sum(n)::text FROM note_count`, "denied")
			expect(t, db, "rz_user", `SELECT nextval('ticket_no')::text`, "1")
			expect(t, db, "rz_admin", `SELECT nextval('ticket_no')::text`, "denied")
			expect(t, db, "rz_admin", `SELECT total::text FROM billing.invoice`, "denied")
			expect(t, db, "rz_api", countNotes, "denied")

			changed := []string{
				`owner text NOT NULL,`, `owner varchar(40) NOT NULL,`,
				`FOR SELECT TO rz_admin USING (true);`, `FOR SELECT TO rz_admin USING (kind = 'private');`,
				`CREATE POLICY no_empty ON note AS RESTRICTIVE FOR INSERT TO rz_user WITH CHECK (body <> '');`, ``,
				`GRANT SELECT, INSERT ON TABLE note TO rz_user;`, `GRANT SELECT, INSERT, DELETE ON TABLE note TO rz_user;`,
				`GRANT SELECT ON billing.invoice TO rz_user;`, ``,
			}
			write(securitySQL(t, changed...))
			r = applyAll(t, p, url)
			for _, h := range []string{"AUTHZ_UPDATE", "POLICY_DROPPED"} {
				if !slices.Contains(hazardTypes(r), h) {
					t.Errorf("no %s in %v\n%s", h, hazardTypes(r), r.SQL)
				}
			}
			if !slices.Contains(r.Plan.Dropped, "view:public.note_list") || !slices.Contains(r.Plan.Dropped, "matview:public.note_count") {
				t.Errorf("recreated %v\n%s", r.Plan.Dropped, r.SQL)
			}
			mustExec(t, db, `REFRESH MATERIALIZED VIEW note_count`)
			expect(t, db, "rz_user", `SELECT max(owner) FROM note_count`, "bob")
			expect(t, db, "rz_user", `SELECT sum(n)::text FROM note_count`, "denied")
			expect(t, db, "rz_user", countNotes, "1")
			expect(t, db, "rz_user", `SELECT total::text FROM billing.invoice`, "denied")
			if got := text(t, db, `SELECT has_table_privilege('rz_user', 'note_list', 'SELECT WITH GRANT OPTION')::text`); got != "true" {
				t.Errorf("view lost its grant option")
			}
			expect(t, db, "rz_user", `WITH d AS (DELETE FROM note RETURNING 1) SELECT count(*)::text FROM d`, "1")

			for id, q := range map[string][2]string{
				"policy:public.note.sneaky":   {`CREATE POLICY sneaky ON note TO rz_api USING (true)`, `DROP POLICY sneaky ON note`},
				"table:public.note":           {`ALTER TABLE note DISABLE ROW LEVEL SECURITY`, `ALTER TABLE note ENABLE ROW LEVEL SECURITY`},
				"view:public.note_list":       {`GRANT SELECT ON note_list TO rz_api`, `REVOKE SELECT ON note_list FROM rz_api`},
				"column:public.note.secret":   {`GRANT SELECT (secret) ON note TO rz_admin`, `REVOKE SELECT (secret) ON note FROM rz_admin`},
				"column:public.note.id":       {`REVOKE USAGE ON SEQUENCE note_id_seq FROM rz_user`, `GRANT USAGE ON SEQUENCE note_id_seq TO rz_user`},
				"sequence:public.ticket_no":   {`GRANT SELECT ON SEQUENCE ticket_no TO rz_api`, `REVOKE SELECT ON SEQUENCE ticket_no FROM rz_api`},
				"enum:public.note_kind":       {`GRANT USAGE ON TYPE note_kind TO PUBLIC`, `REVOKE USAGE ON TYPE note_kind FROM PUBLIC`},
				"domain:public.short_text":    {`GRANT USAGE ON DOMAIN short_text TO rz_api`, `REVOKE USAGE ON DOMAIN short_text FROM rz_api`},
				"schema:billing":              {`GRANT CREATE ON SCHEMA billing TO rz_api`, `REVOKE CREATE ON SCHEMA billing FROM rz_api`},
				"policy:public.note.no_empty": {`CREATE POLICY no_empty ON note USING (true)`, `DROP POLICY no_empty ON note`},
			} {
				mustExec(t, db, q[0])
				if got := driftNodes(t, p, url); !slices.Equal(got, []string{id}) {
					t.Errorf("%q: drift %v, want %s", q[0], got, id)
				}
				mustExec(t, db, q[1])
			}
			mustExec(t, db, `GRANT SELECT ON billing.invoice TO rz_api`, `ALTER TABLE billing.invoice ENABLE ROW LEVEL SECURITY`,
				`CREATE POLICY own ON billing.invoice USING (true)`)
			if got := driftNodes(t, p, url); len(got) > 0 {
				t.Errorf("hand security on an unmanaged table is drift: %v", got)
			}

			mustExec(t, db, `ALTER POLICY note_owner ON note USING (true)`, `GRANT TRUNCATE ON note TO rz_api`)
			pulled, errs := p.Pull(ctx, url, false)
			if len(errs) > 0 || len(pulled.Changed) != 2 {
				t.Fatalf("pull drift: %v %+v", errs, pulled)
			}
			if again, errs := p.Pull(ctx, url, false); len(errs) > 0 || len(again.Changed) != 0 {
				t.Fatalf("second pull changed %v (%v)", again.Changed, errs)
			}
			forced, errs := p.Apply(ctx, PlanOptions{DB: url, Force: true}, "test")
			if len(errs) == 0 && forced.Applied {
				t.Fatal("force needs allow_force")
			}

			write(`CREATE TABLE note (id bigserial PRIMARY KEY, owner varchar(40) NOT NULL);
ALTER TABLE note ENABLE ROW LEVEL SECURITY;
`)
			fresh := targetDB(t, v)
			fdb, _ := sql.Open("pgx/v5", fresh)
			defer fdb.Close()
			applyAll(t, p, fresh)
			expect(t, fdb, "rz_user", countNotes, "denied")
			write(`CREATE TABLE note (id bigserial PRIMARY KEY, owner varchar(40) NOT NULL);
`)
			r = applyAll(t, p, fresh)
			if !slices.Contains(hazardTypes(r), "RLS_DISABLED") {
				t.Errorf("hazards %v\n%s", hazardTypes(r), r.SQL)
			}
			if got := driftNodes(t, p, fresh); len(got) > 0 {
				t.Errorf("drift %v", got)
			}
		})
	}
}

func TestPoliciesPullRoundTrip(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			securityRoles(t, db)
			mustExec(t, db, securitySQL(t))
			p, _ := objectsProject(t)
			r, errs := p.Pull(ctx, url, false)
			if len(errs) > 0 || r.Baseline == "" || len(r.Warnings) > 0 {
				t.Fatalf("pull: %v %+v", errs, r)
			}
			if again, errs := p.Pull(ctx, url, false); len(errs) > 0 || len(again.Changed) != 0 {
				t.Fatalf("second pull changed %v (%v)", again.Changed, errs)
			}
			src, write := objectsProject(t)
			write(securitySQL(t))
			want, errs := src.Load(ctx, src.WorkingTree())
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			got, errs := p.Load(ctx, p.WorkingTree())
			if len(errs) > 0 {
				t.Fatal(errs)
			}
			if diff := graph.Diff(want.Tree, got.Tree); len(diff) > 0 {
				t.Errorf("pulled files differ from the source: %+v", diff)
			}
			a, errs := p.Apply(ctx, PlanOptions{DB: url}, "test")
			if len(errs) > 0 || len(a.Errors) > 0 || !a.Plan.Empty() {
				t.Fatalf("adopt: %v %v\n%s", errs, a.Errors, a.SQL)
			}
			for format, want := range map[string]string{"sql": "ENABLE ROW LEVEL SECURITY", "hcl": `policy "Admins read all"`} {
				out, errs := src.Render(ctx, format, "")
				if len(errs) > 0 || !strings.Contains(out, want) {
					t.Errorf("render %s: %v\n%s", format, errs, out)
				}
			}
		})
	}
}

const unsecured = `CREATE TABLE doc (id serial PRIMARY KEY, owner text, size int);
CREATE VIEW doc_list AS SELECT id, owner, size FROM doc;
CREATE MATERIALIZED VIEW doc_count AS SELECT size, count(*) AS n FROM doc GROUP BY size;
`

func TestUpgradeLeavesHandSecurityAlone(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p, write := objectsProject(t)
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			securityRoles(t, db)
			write(unsecured)
			applyAll(t, p, url)
			mustExec(t, db,
				`ALTER TABLE rizome_migration.node_state DROP COLUMN managed`,
				`ALTER TABLE doc ENABLE ROW LEVEL SECURITY`,
				`CREATE POLICY mine ON doc TO rz_api USING (owner = 'ann')`,
				`GRANT SELECT, INSERT ON doc TO rz_api`,
				`GRANT UPDATE (owner) ON doc TO rz_api`,
				`GRANT USAGE ON SEQUENCE doc_id_seq TO rz_api`,
				`GRANT SELECT ON doc_list TO rz_api WITH GRANT OPTION`,
				`GRANT SELECT (n) ON doc_count TO rz_api`)
			check := func(when string) {
				t.Helper()
				if got := driftNodes(t, p, url); len(got) > 0 {
					t.Fatalf("%s: drift %v", when, got)
				}
				got := text(t, db, `SELECT concat_ws(' ', has_table_privilege('rz_api', 'doc', 'SELECT'),
					has_table_privilege('rz_api', 'doc', 'INSERT'), has_column_privilege('rz_api', 'doc', 'owner', 'UPDATE'),
					has_sequence_privilege('rz_api', 'doc_id_seq', 'USAGE'), has_table_privilege('rz_api', 'doc_list', 'SELECT WITH GRANT OPTION'),
					has_column_privilege('rz_api', 'doc_count', 'n', 'SELECT'),
					(SELECT relrowsecurity FROM pg_class WHERE oid = 'doc'::regclass),
					(SELECT count(*) FROM pg_policy WHERE polrelid = 'doc'::regclass))`)
				if got != "t t t t t t t 1" {
					t.Fatalf("%s: hand security changed: %s", when, got)
				}
			}
			check("after upgrade")
			pr, errs := p.Plan(ctx, PlanOptions{DB: url})
			if len(errs) > 0 || len(pr.Errors) > 0 || !pr.Plan.Empty() {
				t.Fatalf("plan after upgrade: %v %v\n%s", errs, pr.Errors, pr.SQL)
			}

			write(strings.ReplaceAll(unsecured, "size int", "size bigint") + "CREATE TABLE other (a int);\n")
			r := applyAll(t, p, url)
			if strings.Contains(r.SQL, "POLICY") || strings.Contains(r.SQL, "ROW LEVEL") || strings.Contains(r.SQL, "REVOKE") {
				t.Errorf("plan touches hand security:\n%s", r.SQL)
			}
			check("after a change that recreates the views")

			write(strings.ReplaceAll(unsecured, "size int", "size bigint") + "CREATE TABLE other (a int);\nGRANT SELECT ON doc TO rz_user;\n")
			if got := driftNodes(t, p, url); len(got) > 0 {
				t.Fatalf("declaring a grant is not drift: %v", got)
			}
			r = applyAll(t, p, url)
			if !strings.Contains(r.SQL, "REVOKE ALL ON TABLE doc FROM rz_api") || !slices.Contains(hazardTypes(r), "AUTHZ_UPDATE") {
				t.Errorf("taking a table over must show the revoke:\n%s", r.SQL)
			}
			if got := text(t, db, `SELECT has_table_privilege('rz_api', 'doc', 'SELECT')::text || has_table_privilege('rz_api', 'doc_list', 'SELECT')::text`); got != "falsetrue" {
				t.Errorf("privileges %s", got)
			}

			write(strings.ReplaceAll(unsecured, "size int", "size bigint") + `CREATE TABLE other (a int);
ALTER TABLE doc ENABLE ROW LEVEL SECURITY;
CREATE POLICY mine ON doc TO rz_api USING (owner = 'ann');
`)
			applyAll(t, p, url)
			if got := text(t, db, `SELECT count(*)::text FROM pg_policy`); got != "1" {
				t.Errorf("policies %s", got)
			}
			mustExec(t, db, `CREATE POLICY extra ON doc USING (true)`)
			if got := driftNodes(t, p, url); !slices.Equal(got, []string{"policy:public.doc.extra"}) {
				t.Errorf("drift %v", got)
			}
		})
	}
}

func TestDefaultPrivilegesNeverWiden(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			p, write := objectsProject(t)
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			securityRoles(t, db)
			mustExec(t, db,
				`ALTER DEFAULT PRIVILEGES GRANT ALL ON TABLES TO rz_api`,
				`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON SEQUENCES TO rz_api`,
				`ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO rz_api`,
				`ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO PUBLIC`)
			write("CREATE TABLE seed (a int);\n")
			applyAll(t, p, url)
			write(`CREATE TABLE seed (a int);
CREATE TABLE closed (id serial PRIMARY KEY, a int);
REVOKE ALL ON closed FROM PUBLIC;
CREATE TABLE narrow (a int);
GRANT SELECT ON narrow TO rz_user;
CREATE VIEW narrow_view AS SELECT a FROM narrow;
GRANT SELECT ON narrow_view TO rz_user;
CREATE SEQUENCE no;
GRANT USAGE ON SEQUENCE no TO rz_user;
CREATE TABLE open (a int);
CREATE FUNCTION one() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; END;
REVOKE ALL ON FUNCTION one() FROM PUBLIC;
`)
			applyAll(t, p, url)
			got := text(t, db, `SELECT concat_ws(' ', has_table_privilege('rz_api', 'closed', 'SELECT'),
				has_table_privilege('rz_api', 'narrow', 'SELECT'), has_table_privilege('rz_api', 'narrow_view', 'SELECT'),
				has_sequence_privilege('rz_api', 'no', 'USAGE'), has_function_privilege('rz_api', 'one()', 'EXECUTE'),
				has_table_privilege('rz_user', 'narrow', 'SELECT'), has_table_privilege('rz_api', 'open', 'SELECT'))`)
			if got != "f f f f f t t" {
				t.Errorf("privileges %s", got)
			}
			if got := driftNodes(t, p, url); len(got) > 0 {
				t.Errorf("drift %v", got)
			}
		})
	}
}

func TestSecurityInvokerViewAndRoles(t *testing.T) {
	ctx := context.Background()
	p, write := objectsProject(t)
	url := targetDB(t, "18")
	db, _ := sql.Open("pgx/v5", url)
	defer db.Close()
	securityRoles(t, db)
	schema := `CREATE TABLE note (id int, owner text);
ALTER TABLE note ENABLE ROW LEVEL SECURITY;
CREATE POLICY mine ON note USING (owner = current_setting('app.user', true));
CREATE VIEW note_list WITH (security_invoker = true) AS SELECT id, owner FROM note;
GRANT SELECT ON note, note_list TO rz_user;
`
	write(schema)
	applyAll(t, p, url)
	mustExec(t, db, `INSERT INTO note VALUES (1, 'ann'), (2, 'bob')`)
	expect(t, db, "rz_user", `SELECT count(*)::text FROM note_list`, "1")
	write(strings.Replace(schema, "SELECT id, owner FROM note;", "SELECT owner, id FROM note;", 1))
	applyAll(t, p, url)
	expect(t, db, "rz_user", `SELECT count(*)::text FROM note_list`, "1")

	old := targetDB(t, "14")
	write("CREATE TABLE t (a int);\nALTER TABLE t ENABLE ROW LEVEL SECURITY;\nCREATE POLICY p ON t TO rz_nobody_here USING (true);\n")
	pr, errs := p.Plan(ctx, PlanOptions{DB: old})
	if len(errs) > 0 || len(pr.Errors) != 1 || pr.Errors[0].Code != CodeRequirement {
		t.Fatalf("missing role: %v %+v", errs, pr)
	}
	var drift []state.DriftItem
	if !slices.Equal(pr.Drift, drift) {
		t.Errorf("drift %v", pr.Drift)
	}
}
