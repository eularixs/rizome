package app

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/model"
)

const partitionedSQL = `CREATE TABLE event (
  id int NOT NULL,
  region text NOT NULL,
  body text,
  CONSTRAINT event_pkey PRIMARY KEY (id, region),
  CONSTRAINT event_body CHECK (body <> '')
) PARTITION BY LIST (region);
CREATE INDEX event_body_idx ON event (body);
CREATE TABLE event_eu PARTITION OF event FOR VALUES IN ('eu');
CREATE TABLE event_other PARTITION OF event DEFAULT;
ALTER TABLE event ENABLE ROW LEVEL SECURITY;
CREATE POLICY eu_only ON event FOR SELECT TO rz_user USING (region = 'eu');
GRANT SELECT ON event TO rz_user;
CREATE PUBLICATION feed FOR TABLE event WITH (publish_via_partition_root = true);
`

func TestPartitionsLifecycle(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p, write := objectsProject(t)
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			securityRoles(t, db)
			mustExec(t, db, `ALTER DEFAULT PRIVILEGES GRANT ALL ON TABLES TO rz_api`)

			write(partitionedSQL)
			applyAll(t, p, url)
			mustExec(t, db, `INSERT INTO event VALUES (1, 'eu', 'a'), (2, 'us', 'b')`)
			expect(t, db, "rz_user", `SELECT count(*)::text FROM event`, "1")
			expect(t, db, "rz_user", `SELECT count(*)::text FROM event_eu`, "denied")
			expect(t, db, "rz_api", `SELECT count(*)::text FROM event_other`, "denied")

			mustExec(t, db, `CREATE TABLE event_runtime PARTITION OF event FOR VALUES IN ('jp')`)
			if got := driftNodes(t, p, url); len(got) != 0 {
				t.Fatalf("a run-time partition is drift: %v", got)
			}

			write(partitionedSQL + "CREATE TABLE event_us PARTITION OF event FOR VALUES IN ('id');\n")
			applyAll(t, p, url)
			if text(t, db, `SELECT count(*)::text FROM pg_inherits WHERE inhparent = 'event'::regclass`) != "4" {
				t.Fatal("the run-time partition is gone or the new one is missing")
			}

			write(partitionedSQL + "CREATE TABLE event_us PARTITION OF event FOR VALUES IN ('id');\nCREATE INDEX event_region_idx ON event (region);\n")
			_, errs := p.Plan(ctx, PlanOptions{DB: url})
			if !slices.ContainsFunc(errs, func(e *model.Error) bool { return e.Code == postgres.CodePartitionChange }) {
				t.Fatalf("an index on an existing partitioned table must be refused: %v", errs)
			}
		})
	}
}

func TestPartitionsPullRoundTrip(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p, write := objectsProject(t)
			url := targetDB(t, v)
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			securityRoles(t, db)
			write(partitionedSQL)
			applyAll(t, p, url)
			r, errs := p.Pull(ctx, url, false)
			if len(errs) > 0 || len(r.Changed) != 0 {
				t.Fatalf("pull after apply changed %v (%v)", r, errs)
			}
		})
	}
}
