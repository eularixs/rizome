package app

import (
	"context"
	"database/sql"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/config"
	"github.com/eularixs/rizome/internal/core/graph"
)

const pubTables = `CREATE TABLE account (id int PRIMARY KEY, email varchar(40), active boolean NOT NULL DEFAULT true);
CREATE TABLE post (id int PRIMARY KEY, body text);
`

const pubBilling = `CREATE SCHEMA billing;
CREATE TABLE billing.invoice (id int PRIMARY KEY);
`

const publicationsOf = `SELECT coalesce(string_agg(p.pubname || ':' || p.puballtables::text || ':' || p.pubinsert::text || p.pubupdate::text ||
	p.pubdelete::text || p.pubtruncate::text || p.pubviaroot::text || ':' ||
	coalesce((SELECT string_agg(r.prrelid::regclass::text, ',' ORDER BY 1) FROM pg_publication_rel r WHERE r.prpubid = p.oid), ''), ' ' ORDER BY p.pubname), '')
	FROM pg_publication p`

func TestPublicationsLifecycle(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p, write := objectsProject(t)
			target := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", target)
			defer db.Close()

			write(pubTables + "CREATE PUBLICATION feed FOR TABLE account;\n")
			applyAll(t, p, target)
			if got := text(t, db, publicationsOf); got != "feed:false:truetruetruetruefalse:account" {
				t.Fatalf("create: %s", got)
			}
			mustExec(t, db, `CREATE PUBLICATION theirs FOR TABLE account`)
			if got := driftNodes(t, p, target); len(got) > 0 {
				t.Fatalf("an undeclared publication is drift: %v", got)
			}
			const theirs = `SELECT p.oid::text || ':' || count(r.*)::text FROM pg_publication p
				JOIN pg_publication_rel r ON r.prpubid = p.oid WHERE p.pubname = 'theirs' GROUP BY p.oid`
			before := text(t, db, theirs)

			write(pubTables + `CREATE PUBLICATION feed FOR TABLE account, post WITH (publish = 'insert, update', publish_via_partition_root = true);
CREATE PUBLICATION everything FOR ALL TABLES WITH (publish = 'insert');
`)
			r := applyAll(t, p, target)
			if !strings.Contains(r.SQL, "ALTER PUBLICATION feed SET TABLE account, post") {
				t.Fatalf("plan:\n%s", r.SQL)
			}
			want := "everything:true:truefalsefalsefalsefalse: feed:false:truetruefalsefalsetrue:account,post theirs:false:truetruetruetruefalse:account"
			if got := text(t, db, publicationsOf); got != want {
				t.Fatalf("change: %s", got)
			}

			mustExec(t, db, `ALTER PUBLICATION feed DROP TABLE post`)
			if got := driftNodes(t, p, target); !slices.Equal(got, []string{"publication:feed"}) {
				t.Fatalf("drift %v", got)
			}
			mustExec(t, db, `ALTER PUBLICATION feed ADD TABLE post`, `DROP TABLE post`)
			if got := driftNodes(t, p, target); !slices.Contains(got, "publication:feed") {
				t.Fatalf("drift after drop table %v", got)
			}
			p.Cfg.Targets = append(p.Cfg.Targets, config.Target{Name: "forced", URL: target, AllowForce: true})
			forced, errs := p.Apply(ctx, PlanOptions{DB: "forced", Force: true}, "test")
			if len(errs) > 0 || len(forced.Errors) > 0 || !forced.Applied {
				t.Fatalf("force: %v %+v", errs, forced)
			}
			if got := text(t, db, publicationsOf); got != want {
				t.Fatalf("recreated table: %s\n%s", got, forced.SQL)
			}

			mustExec(t, db, `CREATE TABLE stray (id int PRIMARY KEY)`, `ALTER PUBLICATION feed ADD TABLE stray`)
			if got := driftNodes(t, p, target); !slices.Equal(got, []string{"publication:feed"}) {
				t.Fatalf("stray table drift %v", got)
			}
			forced, errs = p.Apply(ctx, PlanOptions{DB: "forced", Force: true}, "test")
			if len(errs) > 0 || len(forced.Errors) > 0 || !forced.Applied {
				t.Fatalf("force stray: %v %+v", errs, forced)
			}
			if got := text(t, db, publicationsOf); got != want {
				t.Fatalf("stray table: %s\n%s", got, forced.SQL)
			}
			mustExec(t, db, `DROP TABLE stray`)

			write(pubTables + "CREATE PUBLICATION feed;\nCREATE PUBLICATION everything FOR TABLE post;\n")
			r = applyAll(t, p, target)
			if !slices.Contains(hazardTypes(r), "PUBLICATION_DROPPED") {
				t.Fatalf("hazards %v\n%s", hazardTypes(r), r.SQL)
			}
			if got := text(t, db, publicationsOf); got != "everything:false:truetruetruetruefalse:post feed:false:truetruetruetruefalse: theirs:false:truetruetruetruefalse:account" {
				t.Fatalf("empty and replaced: %s", got)
			}

			write(pubTables)
			r = applyAll(t, p, target)
			if !slices.Contains(hazardTypes(r), "PUBLICATION_DROPPED") {
				t.Fatalf("hazards %v\n%s", hazardTypes(r), r.SQL)
			}
			if got := text(t, db, publicationsOf); got != "theirs:false:truetruetruetruefalse:account" {
				t.Fatalf("drop: %s", got)
			}
			if got := text(t, db, theirs); got != before {
				t.Fatalf("undeclared publication touched: %s, was %s", got, before)
			}
		})
	}
}

func TestPublicationsColumnsAndSchemas(t *testing.T) {
	ctx := context.Background()
	p, write := objectsProject(t)
	target := targetDB(t, "18")
	db, _ := sql.Open("pgx/v5", target)
	defer db.Close()
	const shape = `SELECT coalesce((SELECT string_agg(prrelid::regclass::text || ' ' || coalesce(prattrs::text, '-') || ' ' ||
		coalesce(pg_get_expr(prqual, prrelid), '-'), ', ' ORDER BY prrelid::regclass::text) FROM pg_publication_rel), '') || ' | ' ||
		coalesce((SELECT string_agg(pnnspid::regnamespace::text, ',') FROM pg_publication_namespace), '')`

	source := pubBilling + pubTables + "CREATE PUBLICATION feed FOR TABLE account (id, email) WHERE (id > 0);\nCREATE PUBLICATION spaces FOR TABLES IN SCHEMA billing;\n"
	write(source)
	applyAll(t, p, target)
	if got := text(t, db, shape); got != "account 1 2 (id > 0) | billing" {
		t.Fatalf("create: %s", got)
	}
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for id, pub := range map[string]string{"table:public.account": "publication:feed", "column:public.account.email": "publication:feed",
		"column:public.account.id": "publication:feed", "schema:billing": "publication:spaces"} {
		if !slices.Contains(l.Tree.Nodes[pub].Uses, id) {
			t.Errorf("no edge to %s: %v", id, l.Tree.Nodes[pub].Uses)
		}
	}
	for format, want := range map[string]string{
		"sql": "CREATE PUBLICATION feed FOR TABLE account (email, id) WHERE ((id > 0))",
		"hcl": `publication "feed"`, "mermaid-graph": "publication_feed",
	} {
		out, errs := p.Render(ctx, format, "")
		if len(errs) > 0 || !strings.Contains(out, want) {
			t.Errorf("render %s: %v\n%s", format, errs, out)
		}
	}

	source = strings.Replace(source, "email varchar(40)", "email text", 1)
	write(source)
	r := applyAll(t, p, target)
	if got := text(t, db, shape); got != "account 1 2 (id > 0) | billing" {
		t.Fatalf("column type: %s\n%s", got, r.SQL)
	}
	source = strings.Replace(source, "(id, email) WHERE (id > 0)", "(id, active) WHERE (id > 1)", 1)
	write(source)
	applyAll(t, p, target)
	if got := text(t, db, shape); got != "account 1 3 (id > 1) | billing" {
		t.Fatalf("list and filter: %s", got)
	}
	source = strings.Replace(source, ", active boolean NOT NULL DEFAULT true", "", 1)
	source = strings.Replace(source, "(id, active)", "(id, email)", 1)
	write(source)
	r = applyAll(t, p, target)
	if got := text(t, db, shape); got != "account 1 2 (id > 1) | billing" {
		t.Fatalf("dropped column: %s\n%s", got, r.SQL)
	}

	other := targetDB(t, "18")
	db2, _ := sql.Open("pgx/v5", other)
	defer db2.Close()
	applyAll(t, p, other)
	mustExec(t, db2, `ALTER PUBLICATION feed SET TABLE post`, `CREATE PUBLICATION theirs FOR ALL TABLES`)
	pulled, errs := p.Pull(ctx, other, false)
	if len(errs) > 0 || !slices.Contains(pulled.Changed, "publication:feed") || !slices.Contains(pulled.Changed, "publication:theirs") {
		t.Fatalf("pull: %v %+v", errs, pulled)
	}
	if again, errs := p.Pull(ctx, other, false); len(errs) > 0 || len(again.Changed) != 0 {
		t.Fatalf("second pull changed %v (%v)", again.Changed, errs)
	}

	fresh, _ := objectsProject(t)
	res, errs := fresh.Pull(ctx, target, false)
	if len(errs) > 0 || res.Baseline == "" {
		t.Fatalf("pull into empty project: %v %+v", errs, res)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w.Msg, "publication") {
			t.Errorf("warning %s", w.Msg)
		}
	}
	got, errs := fresh.Load(ctx, fresh.WorkingTree())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	original, writeOriginal := objectsProject(t)
	writeOriginal(source)
	src, errs := original.Load(ctx, original.WorkingTree())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if d := graph.Diff(src.Tree, got.Tree); len(d) > 0 {
		t.Errorf("pulled files differ from the source: %+v", d)
	}
}

func TestPublicationsNeedSuperuser(t *testing.T) {
	ctx := context.Background()
	p, write := objectsProject(t)
	target := targetDB(t, "14")
	db, _ := sql.Open("pgx/v5", target)
	defer db.Close()
	mustExec(t, db,
		`DO $$ BEGIN CREATE ROLE rz_publisher LOGIN PASSWORD 'rz'; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
		`DO $$ BEGIN EXECUTE format('GRANT CREATE ON DATABASE %I TO rz_publisher', current_database()); END $$`)
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("rz_publisher", "rz")
	write("CREATE PUBLICATION everything FOR ALL TABLES;\n")
	r, errs := p.Apply(ctx, PlanOptions{DB: u.String()}, "test")
	if len(errs) > 0 || r.Applied || len(r.Errors) != 1 || !strings.Contains(r.Errors[0].Msg, "need a superuser") {
		t.Fatalf("%v %+v", errs, r)
	}
}
