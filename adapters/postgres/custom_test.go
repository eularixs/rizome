package postgres

import (
	"errors"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/eularixs/rizome/internal/core/model"
)

func TestParseCustom(t *testing.T) {
	src := `custom "tag" {
  feature = "sharding"
  uses    = ["table:public.account"]
  apply   = <<SQL
-- first
COMMENT ON TABLE account IS 'a ${"$"}{x};';
SELECT 1;
SQL
  check   = "SELECT 1;"
  remove  = "COMMENT ON TABLE account IS NULL"
}
`
	nodes, errs := ParseCustom("schema/tag.custom", []byte(src))
	if len(errs) > 0 || len(nodes) != 1 {
		t.Fatal(errs)
	}
	n := nodes[0]
	if n.ID != "custom:tag" || n.Pos.Line != 1 || n.Feature != "sharding" || len(n.Custom.Apply) != 2 || n.Custom.Check != "SELECT 1" {
		t.Fatalf("%+v %+v", n, n.Custom)
	}
	again, errs := ParseCustom("schema/tag.custom", []byte(FormatCustom(n)))
	if len(errs) > 0 || !slices.Equal(again[0].Custom.Apply, n.Custom.Apply) || !slices.Equal(again[0].Custom.Remove, n.Custom.Remove) {
		t.Fatalf("round trip: %v\n%s", errs, FormatCustom(n))
	}
	for name, bad := range map[string]string{
		"two checks":   `custom "a" { apply = "SELECT 1" check = "SELECT 1; SELECT 2" }`,
		"commit":       `custom "a" { apply = "COMMIT" check = "SELECT 1" }`,
		"concurrently": `custom "a" { apply = "CREATE INDEX CONCURRENTLY i ON t (a)" check = "SELECT 1" }`,
		"name":         `custom "a.b" { apply = "SELECT 1" check = "SELECT 1" }`,
		"uses":         `custom "a" { uses = ["account"] apply = "SELECT 1" check = "SELECT 1" }`,
	} {
		if _, errs := ParseCustom("a.custom", []byte(bad)); len(errs) == 0 {
			t.Errorf("%s accepted", name)
		}
	}
	_, err := ParseDir(fstest.MapFS{
		"schema/a.sql":    {Data: []byte("-- @rizome:uses custom:a\nCREATE TABLE t (x int);")},
		"schema/a.custom": {Data: []byte("custom \"a\" {\n apply = \"SELECT 1\"\n check = \"SELECT 1\"\n}\n")},
	}, "schema")
	var list model.Errors
	if !errors.As(err, &list) || len(list) != 1 || list[0].Code != CodeCustom {
		t.Fatal("a table may not use a custom node:", err)
	}
}
