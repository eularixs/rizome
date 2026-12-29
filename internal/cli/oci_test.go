package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/eularixs/rizome/internal/app"
)

func TestBundlePushPullOutsideAProject(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		command, code string
		args          []string
	}{
		{"bundle pull", app.CodeNoKey, []string{"bundle", "pull", "localhost:1/r:v"}},
		{"bundle pull", app.CodeBadInput, []string{"bundle", "pull", "r:v", "--insecure-skip-signature"}},
		{"bundle push", app.CodeSignature, []string{"bundle", "push", "nowhere", "localhost:1/r:v"}},
		{"rizome", app.CodeBadInput, []string{"bundle", "push", "nowhere"}},
		{"bundle", app.CodeNoProject, []string{"bundle", "main/1.0.0"}},
	} {
		var out bytes.Buffer
		code := Run(context.Background(), append([]string{"--json", "-C", dir}, c.args...), &out, &out)
		var e envelope
		if err := json.Unmarshal(out.Bytes(), &e); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		if code != ExitFailed || e.Command != c.command || len(e.Errors) == 0 || e.Errors[0].Code != c.code {
			t.Errorf("%v: exit %d %s", c.args, code, out.String())
		}
	}
}
