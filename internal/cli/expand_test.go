package cli

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestExpandFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (needs Docker)")
	}
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "rizome-scratch:18", tcpg.WithDatabase("postgres"),
		tcpg.WithUsername("postgres"), tcpg.WithPassword("postgres"), tcpg.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	admin, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	server, err := sql.Open("pgx/v5", admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	if _, err := server.ExecContext(ctx, "CREATE DATABASE app"); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/app"
	target := u.String()
	db, err := sql.Open("pgx/v5", target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	dir := t.TempDir()
	run := func(code int, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if got := Run(ctx, append([]string{"-C", dir}, args...), &out, &errOut); got != code {
			t.Fatalf("%v: exit %d, want %d\n%s%s", args, got, code, out.String(), errOut.String())
		}
		return out.String() + errOut.String()
	}
	run(0, "init")
	config := filepath.Join(dir, "rizome.hcl")
	hcl, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, append(hcl, []byte("\nscratch {\n  url = \""+admin+"\"\n}\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	schema := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "schema", "account.sql"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schema("CREATE TABLE account (id int PRIMARY KEY, n int);\n")
	run(0, "apply", "--db", target)
	if _, err := db.Exec("INSERT INTO account SELECT g, g FROM generate_series(1, 20) g"); err != nil {
		t.Fatal(err)
	}
	schema("CREATE TABLE account (\n  id int PRIMARY KEY,\n  -- @rizome:expand from integer\n  n bigint\n);\n")
	if out := run(1, "plan", "--db", target, "--skip-backfill"); !strings.Contains(out, "EXPAND_DATA_HIDDEN") || strings.Contains(out, "backfill, in batches") {
		t.Fatal(out)
	}
	run(1, "apply", "--db", target)
	run(1, "apply", "--db", target, "--phase", "expand", "--skip-backfill", "--allow-hazards", "EXPAND_APP_COMPAT")
	run(0, "apply", "--db", target, "--skip-backfill", "--batch-size", "7", "--batch-delay", "1ms", "--allow-hazards", "all")
	if out := run(0, "status", "--db", target, "--json"); !strings.Contains(out, `"phase":"swapped"`) && !strings.Contains(out, `"phase": "swapped"`) {
		t.Fatal(out)
	}
	for _, bad := range [][]string{{"--phase", "later"}, {"--abort", "--phase", "contract"}, {"--force"}} {
		run(2, append([]string{"apply", "--db", target}, bad...)...)
	}
	run(1, "apply", "--db", target, "--abort")
	if out := run(1, "apply", "--db", target, "--phase", "contract"); !strings.Contains(out, "EXPAND_UNFILLED") {
		t.Fatal(out)
	}
	run(2, "apply", "--db", target, "--phase", "contract", "--force")
	if out := run(0, "apply", "--db", target, "--phase", "contract", "--force", "--allow-hazards", "DELETES_DATA"); !strings.Contains(out, "contracted column:public.account.n") {
		t.Fatal(out)
	}
	if out := run(0, "apply", "--db", target, "--abort"); !strings.Contains(out, "nothing to do") {
		t.Fatal(out)
	}
}
