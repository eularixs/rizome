package cli

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
)

type mcpReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   *mcpError       `json:"error"`
	Result  struct {
		ProtocolVersion string `json:"protocolVersion"`
		Tools           []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
		Content []struct {
			Type, Text string
		} `json:"content"`
		Structured *envelope `json:"structuredContent"`
		IsError    bool      `json:"isError"`
	} `json:"result"`
}

func runMCP(t *testing.T, dir string, lines ...string) []mcpReply {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()
	go func() {
		_, _ = io.WriteString(inW, strings.Join(lines, "\n"))
		_ = inW.Close()
	}()
	read := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(outR)
		read <- b
	}()
	var stderr bytes.Buffer
	code := Run(context.Background(), []string{"mcp", "--project", dir}, os.Stdout, &stderr)
	_ = outW.Close()
	b := <-read
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var replies []mcpReply
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var r mcpReply
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil || r.JSONRPC != "2.0" {
			t.Fatalf("not a protocol message on stdout: %q", sc.Text())
		}
		replies = append(replies, r)
	}
	return replies
}

func toolCall(id int, name, args string) string {
	b, _ := json.Marshal(id)
	return `{"jsonrpc":"2.0","id":` + string(b) + `,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
}

func mcpInit(t *testing.T, dir string) {
	t.Helper()
	var out bytes.Buffer
	if code := Run(context.Background(), []string{"init", dir}, &out, &out); code != 0 {
		t.Fatalf("init: %d\n%s", code, out.String())
	}
}

func TestMCPProtocol(t *testing.T) {
	dir := t.TempDir()
	mcpInit(t, dir)
	want := func(r mcpReply, id string, code int) {
		t.Helper()
		if r.Error == nil || r.Error.Code != code || string(r.ID) != id {
			t.Errorf("id %s code %d: got id %s error %+v", id, code, r.ID, r.Error)
		}
	}
	replies := runMCP(t, dir,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/unknown"}`,
		`{"jsonrpc":"2.0","id":9,"result":{}}`,
		``,
		`{"jsonrpc":"2.0","id":"p","method":"ping"}`,
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{not json`,
		`[{"jsonrpc":"2.0","id":4,"method":"ping"}]`,
		`null`,
		`{"jsonrpc":"1.0","id":5,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":6,"method":"server/discover"}`,
		toolCall(7, "apply", `{}`),
		toolCall(8, "show", `{"node":1}`),
		toolCall(10, "show", `{}`),
		toolCall(11, "show", `{"node":"a","extra":true}`),
		toolCall(12, "check", `{"no_plan":"yes"}`),
		toolCall(13, "check", `[]`),
		`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":[]}`,
		strings.Repeat("x", mcpMaxLine+10),
		`{"jsonrpc":"2.0","id":15,"method":"ping"}`,
	)
	if len(replies) != 19 {
		t.Fatalf("%d replies: %+v", len(replies), replies)
	}
	if replies[0].Result.ProtocolVersion != "2025-06-18" || replies[1].Error != nil || string(replies[1].ID) != `"p"` || replies[2].Result.ProtocolVersion != "2025-11-25" {
		t.Errorf("handshake: %+v", replies[:3])
	}
	var names []string
	for _, tool := range replies[3].Result.Tools {
		names = append(names, tool.Name)
		if tool.InputSchema["type"] != "object" || tool.InputSchema["additionalProperties"] != false {
			t.Errorf("schema of %s: %v", tool.Name, tool.InputSchema)
		}
	}
	if strings.Join(names, " ") != "check plan show resolve log blame" {
		t.Errorf("tools: %v", names)
	}
	want(replies[4], "null", mcpParseError)
	want(replies[5], "null", mcpInvalidRequest)
	want(replies[6], "null", mcpInvalidRequest)
	want(replies[7], "5", mcpInvalidRequest)
	want(replies[8], "null", mcpInvalidRequest)
	want(replies[9], "6", mcpUnknownMethod)
	for i, id := range []string{"7", "8", "10", "11", "12", "13", "14"} {
		want(replies[10+i], id, mcpInvalidParams)
	}
	want(replies[17], "null", mcpInvalidRequest)
	if replies[18].Error != nil || string(replies[18].ID) != "15" {
		t.Errorf("after the oversized line: %+v", replies[18])
	}
}

func TestMCPPanic(t *testing.T) {
	dir := t.TempDir()
	mcpInit(t, dir)
	var out, stderr bytes.Buffer
	s := &mcpServer{project: dir, stderr: &stderr, run: func(context.Context, []string, io.Writer, io.Writer) int { panic("boom") }}
	in := toolCall(1, "resolve", `{}`) + "\n" + `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	if err := s.serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	want := `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal error"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"result":{}}` + "\n"
	if out.String() != want || !strings.Contains(stderr.String(), "boom") {
		t.Errorf("%s / %s", out.String(), stderr.String())
	}
}

func refused(t *testing.T, r mcpReply, code string) {
	t.Helper()
	e := r.Result.Structured
	if !r.Result.IsError || e == nil || len(e.Errors) == 0 || e.Errors[0].Code != code {
		t.Errorf("want %s, got %+v %+v", code, r.Error, r.Result.Content)
	}
}

func TestMCPRefusals(t *testing.T) {
	dir := t.TempDir()
	mcpInit(t, dir)
	replies := runMCP(t, dir,
		toolCall(1, "plan", `{"db":"postgres://u:secretpw@db.example.com/x"}`),
		toolCall(2, "plan", `{"db":"nope"}`),
		toolCall(3, "plan", `{"db":"local","to":"../../etc/passwd"}`),
		toolCall(4, "plan", `{"db":"local","to":"/etc/passwd"}`),
		toolCall(5, "check", `{"against":"--upstream"}`),
		toolCall(6, "check", `{"against":"refs/../../x"}`),
	)
	for i, code := range []string{"UNKNOWN_TARGET", "UNKNOWN_TARGET", "BAD_INPUT", "BAD_INPUT", "BAD_INPUT", "BAD_INPUT"} {
		refused(t, replies[i], code)
	}
	if strings.Contains(replies[0].Result.Content[0].Text, "secretpw") {
		t.Error("the refused URL is echoed")
	}

	outside := filepath.Join(t.TempDir(), "secret.sql")
	if err := os.WriteFile(outside, []byte("CREATE TABLE secret (a int);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "schema", "link.sql")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	refused(t, runMCP(t, dir, toolCall(1, "show", `{"node":"table:public.secret"}`))[0], "NOT_ALLOWED")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "schema")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "schema")); err != nil {
		t.Fatal(err)
	}
	refused(t, runMCP(t, dir, toolCall(1, "resolve", `{}`))[0], "NOT_ALLOWED")

	refused(t, runMCP(t, t.TempDir(), toolCall(1, "check", `{}`))[0], "NO_PROJECT")
}

func TestMCPTools(t *testing.T) {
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
	db, err := sql.Open("pgx/v5", admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, "CREATE DATABASE app"); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/app"
	app, err := sql.Open("pgx/v5", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	dir := t.TempDir()
	mcpInit(t, dir)
	put := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("rizome.hcl", `project "t" {}
scratch { url = "`+admin+`" }
target "local" { url = "`+u.String()+`" }
`)
	put("schema/account.sql", "CREATE TABLE account (id int, email text);\n")
	for _, args := range [][]string{
		{"init", "-b", "main"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "base"},
	} {
		if b, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, b)
		}
	}
	put("schema/account.sql", "CREATE TABLE account (id int, email text, nick text);\n")

	calls := []struct{ name, args string }{
		{"check", `{}`},
		{"plan", `{"db":"local"}`},
		{"show", `{"node":"account.email"}`},
		{"resolve", `{}`},
		{"log", `{"node":"account.email"}`},
		{"blame", `{"table":"account"}`},
		{"show", `{"node":"--help"}`},
		{"blame", `{"table":"../../etc/passwd"}`},
		{"resolve", `{"profile":"../../x"}`},
		{"plan", `{"db":"local","to":"main"}`},
	}
	var lines []string
	for i, call := range calls {
		lines = append(lines, toolCall(i, call.name, call.args))
	}
	replies := runMCP(t, dir, lines...)
	if len(replies) != len(calls) {
		t.Fatalf("%d replies", len(replies))
	}
	for i, r := range replies {
		if r.Error != nil || r.Result.Structured == nil || len(r.Result.Content) != 1 || r.Result.Structured.Command != calls[i].name {
			t.Fatalf("%v: %+v", calls[i], r)
		}
	}
	for _, i := range []int{1, 2, 3, 4, 5, 9} {
		if replies[i].Result.IsError {
			t.Errorf("%v: %s", calls[i], replies[i].Result.Content[0].Text)
		}
	}
	refused(t, replies[0], "CHANGESET_MISSING")
	refused(t, replies[6], "UNKNOWN_NODE")
	refused(t, replies[7], "UNKNOWN_NODE")
	if !replies[8].Result.IsError {
		t.Errorf("unknown profile: %s", replies[8].Result.Content[0].Text)
	}

	var cli bytes.Buffer
	Run(ctx, []string{"--json", "-C", dir, "show", "account.email"}, &cli, io.Discard)
	if strings.TrimSpace(cli.String()) != replies[2].Result.Content[0].Text {
		t.Errorf("show differs from --json:\n%s\n%s", cli.String(), replies[2].Result.Content[0].Text)
	}

	put("schema/account.sql", "-- @rizome:requires CREATE TABLE hacked (a int) | no\nCREATE TABLE account (id int, email text, nick text);\n")
	r := runMCP(t, dir, toolCall(1, "plan", `{"db":"local"}`))[0]
	refused(t, r, "REQUIREMENT_FAILED")
	var n int
	if err := app.QueryRowContext(ctx, "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')").Scan(&n); err != nil || n != 0 {
		t.Errorf("the target was written to: %d objects, %v", n, err)
	}
}
