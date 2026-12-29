package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/core/model"
)

func TestHiddenStatementsNeverRun(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		outcome := func(src, extra string) string {
			stmts, errs := ParseFile("t.sql", src)
			if len(errs) == 0 {
				sch := model.NewSchema()
				for _, st := range stmts {
					st.SQL += extra
					if err := sch.Add(st); err != nil {
						t.Fatal(err)
					}
				}
				errs = Build(context.Background(), tempDB(t, s).DB, sch)
			}
			if len(errs) == 0 {
				return ""
			}
			return errs.Error()
		}
		for _, c := range [][2]string{
			{"CREATE TABLE t (a int --\r); SELECT 1/0; CREATE TABLE u (b int\n);\n", ""},
			{"CREATE TABLE t (a text DEFAULT E'a'\n'\\' '); SELECT 1/0; CREATE TABLE u (b int --'\n);\n", ""},
			{"CREATE TABLE t (a int);", "; SELECT 1/0"},
		} {
			if got := outcome(c[0], c[1]); got == "" || strings.Contains(got, "division by zero") {
				t.Errorf("%q: %q", c, got)
			}
		}
		for _, src := range []string{"CREATE TABLE t (a int --x\r\n);\r\n", "CREATE TABLE t (a text DEFAULT E'a\\''\n'b\\'');\n"} {
			if got := outcome(src, ""); got != "" {
				t.Errorf("%q: %s", src, got)
			}
		}
	})
}
