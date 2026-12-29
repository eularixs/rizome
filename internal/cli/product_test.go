package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eularixs/rizome/internal/app"
)

func TestProductInstallOutsideAProject(t *testing.T) {
	dir := t.TempDir()
	release := "product \"p\" {\n  release = \"1\"\n  database \"a\" {\n    bundle  = \"nowhere\"\n    version = \"main/1.0.0\"\n  }\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "p.hcl"), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}
	db := "a=postgres://u:hunter2@127.0.0.1:1/x"
	for _, c := range []struct {
		code string
		args []string
	}{
		{app.CodeNoKey, []string{"p.hcl", "--db", db}},
		{app.CodeFiles, []string{"p/2", "--db", db, "--insecure-skip-signature"}},
		{app.CodeSignature, []string{"p.hcl", "--db", db, "--insecure-skip-signature"}},
		{app.CodeBadInput, []string{"p.hcl", "--insecure-skip-signature"}},
	} {
		var out bytes.Buffer
		code := Run(context.Background(), append([]string{"--json", "-C", dir, "product", "install"}, c.args...), &out, &out)
		var e envelope
		if err := json.Unmarshal(out.Bytes(), &e); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		if code != ExitFailed || e.Command != "product install" || len(e.Errors) == 0 || e.Errors[0].Code != c.code || strings.Contains(out.String(), "hunter2") {
			t.Errorf("%v: exit %d %s", c.args, code, out.String())
		}
	}
}
