package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/app"
	"github.com/eularixs/rizome/internal/config"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/spf13/cobra"
)

const (
	mcpMaxLine        = 1 << 20
	mcpParseError     = -32700
	mcpInvalidRequest = -32600
	mcpUnknownMethod  = -32601
	mcpInvalidParams  = -32602
	mcpInternalError  = -32603
)

var (
	mcpVersions = []string{"2025-11-25", "2025-06-18", "2024-11-05"}
	mcpRef      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/~^-]*$`)
)

type mcpArg struct {
	name, kind, desc string
	required         bool
}

type mcpTool struct {
	name, desc string
	args       []mcpArg
}

var mcpTools = []mcpTool{
	{"check", "Changed nodes against the target ref: dependents, plan cost, hazards, gates, conflicts.", []mcpArg{
		{name: "against", kind: "string", desc: "Git ref for base hashes (default: project.base)"},
		{name: "no_plan", kind: "boolean", desc: "Skip the scratch-database plan"},
		{name: "strict", kind: "boolean", desc: "Treat warnings as errors"},
	}},
	{"plan", "Plan against a target database. Read-only.", []mcpArg{
		{name: "db", kind: "string", desc: "Target name from rizome.hcl (URLs are refused)", required: true},
		{name: "to", kind: "string", desc: "Version (profile/x.y.z) or Git ref; default: the working tree"},
		{name: "profile", kind: "string", desc: "Ship only this profile's nodes"},
	}},
	{"show", "Node card: definition, hashes, edges, history.", []mcpArg{
		{name: "node", kind: "string", desc: "Node ID, e.g. column:public.account.email", required: true},
	}},
	{"resolve", "Shipped and left-out nodes of a profile, with reasons.", []mcpArg{
		{name: "profile", kind: "string", desc: "Profile name; default: every profile"},
	}},
	{"log", "History of one node from changesets.", []mcpArg{
		{name: "node", kind: "string", desc: "Node ID", required: true},
	}},
	{"blame", "Which changeset and feature produced each part of a table.", []mcpArg{
		{name: "table", kind: "string", desc: "Table name, e.g. account", required: true},
	}},
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

type mcpServer struct {
	project string
	stderr  io.Writer
	run     func(ctx context.Context, args []string, stdout, stderr io.Writer) int
}

func mcpCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Model Context Protocol server over stdio (read-only tools)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			stdout := os.Stdout
			os.Stdout = os.Stderr
			defer func() { os.Stdout = stdout }()
			s := &mcpServer{project: g.project, stderr: g.stderr, run: Run}
			if err := s.serve(cmd.Context(), cmd.InOrStdin(), g.stdout); err != nil {
				fprintf(g.stderr, "rizome mcp: %v\n", err)
				return &ExitError{ExitFailed}
			}
			return nil
		},
	}
}

func (s *mcpServer) serve(ctx context.Context, in io.Reader, w io.Writer) error {
	r := bufio.NewReader(in)
	enc := json.NewEncoder(w)
	for {
		line, tooLong, readErr := mcpLine(r)
		var res *mcpResponse
		switch {
		case tooLong:
			res = mcpFail(nil, mcpInvalidRequest, "message is larger than 1 MiB")
		case len(bytes.TrimSpace(line)) > 0:
			res = s.handle(ctx, line)
		}
		if res != nil {
			if err := enc.Encode(res); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func mcpLine(r *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		if !tooLong {
			line = append(line, chunk...)
			if len(line) > mcpMaxLine {
				line, tooLong = nil, true
			}
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, tooLong, err
		}
	}
}

func mcpFail(id json.RawMessage, code int, msg string) *mcpResponse {
	return &mcpResponse{JSONRPC: "2.0", ID: id, Error: &mcpError{Code: code, Message: msg}}
}

func mcpString(raw json.RawMessage) (string, bool) {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func mcpObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if raw == nil {
		return map[string]json.RawMessage{}, true
	}
	var m map[string]json.RawMessage
	err := json.Unmarshal(raw, &m)
	return m, err == nil && m != nil
}

func (s *mcpServer) handle(ctx context.Context, line []byte) (res *mcpResponse) {
	if !json.Valid(line) {
		return mcpFail(nil, mcpParseError, "parse error: not one JSON value")
	}
	var msg map[string]json.RawMessage
	if json.Unmarshal(line, &msg) != nil || msg == nil {
		return mcpFail(nil, mcpInvalidRequest, "a message must be one JSON object; batches are not supported")
	}
	id, isRequest := msg["id"]
	if isRequest && !strings.ContainsRune(`"-0123456789`, rune(id[0])) {
		return mcpFail(nil, mcpInvalidRequest, "id must be a string or a number")
	}
	method, ok := mcpString(msg["method"])
	version, _ := mcpString(msg["jsonrpc"])
	if !ok && version == "2.0" && (msg["result"] != nil || msg["error"] != nil) {
		return nil
	}
	if !ok || version != "2.0" {
		return mcpFail(id, mcpInvalidRequest, `a request needs "jsonrpc": "2.0" and a string "method"`)
	}
	if !isRequest {
		return nil
	}
	params, ok := mcpObject(msg["params"])
	if !ok {
		return mcpFail(id, mcpInvalidParams, "params must be an object")
	}
	defer func() {
		if p := recover(); p != nil {
			fprintf(s.stderr, "rizome mcp: panic in %s: %v\n", method, p)
			res = mcpFail(id, mcpInternalError, "internal error")
		}
	}()
	var result any
	var fail *mcpError
	switch method {
	case "initialize":
		result, fail = mcpInitialize(params)
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = mcpList()
	case "tools/call":
		result, fail = s.call(ctx, params)
	default:
		fail = &mcpError{mcpUnknownMethod, "unknown method " + method}
	}
	if fail != nil {
		return &mcpResponse{JSONRPC: "2.0", ID: id, Error: fail}
	}
	return &mcpResponse{JSONRPC: "2.0", ID: id, Result: result}
}

func mcpInitialize(params map[string]json.RawMessage) (any, *mcpError) {
	v, ok := mcpString(params["protocolVersion"])
	if !ok {
		return nil, &mcpError{mcpInvalidParams, "protocolVersion must be a string"}
	}
	if !slices.Contains(mcpVersions, v) {
		v = mcpVersions[0]
	}
	return map[string]any{
		"protocolVersion": v,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "rizome", "version": Version},
	}, nil
}

func mcpList() any {
	var tools []any
	for _, t := range mcpTools {
		props, required := map[string]any{}, []string{}
		for _, a := range t.args {
			props[a.name] = map[string]any{"type": a.kind, "description": a.desc}
			if a.required {
				required = append(required, a.name)
			}
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		tools = append(tools, map[string]any{"name": t.name, "description": t.desc, "inputSchema": schema})
	}
	return map[string]any{"tools": tools}
}

func mcpArguments(t mcpTool, raw json.RawMessage) (map[string]any, *mcpError) {
	in, ok := mcpObject(raw)
	if !ok {
		return nil, &mcpError{mcpInvalidParams, "arguments must be an object"}
	}
	out := map[string]any{}
	for _, a := range t.args {
		r, ok := in[a.name]
		if !ok {
			if a.required {
				return nil, &mcpError{mcpInvalidParams, t.name + " needs the argument " + a.name}
			}
			continue
		}
		var v any
		if err := json.Unmarshal(r, &v); err != nil {
			return nil, &mcpError{mcpInvalidParams, "argument " + a.name + ": " + err.Error()}
		}
		switch v.(type) {
		case string:
			ok = a.kind == "string"
		case bool:
			ok = a.kind == "boolean"
		default:
			ok = false
		}
		if !ok {
			return nil, &mcpError{mcpInvalidParams, "argument " + a.name + " must be a " + a.kind}
		}
		out[a.name] = v
		delete(in, a.name)
	}
	for name := range in {
		if _, known := out[name]; !known {
			return nil, &mcpError{mcpInvalidParams, t.name + " has no argument " + name}
		}
	}
	return out, nil
}

func (s *mcpServer) call(ctx context.Context, params map[string]json.RawMessage) (any, *mcpError) {
	name, ok := mcpString(params["name"])
	if !ok {
		return nil, &mcpError{mcpInvalidParams, "name must be a string"}
	}
	i := slices.IndexFunc(mcpTools, func(t mcpTool) bool { return t.name == name })
	if i < 0 {
		return nil, &mcpError{mcpInvalidParams, "unknown tool " + name}
	}
	args, fail := mcpArguments(mcpTools[i], params["arguments"])
	if fail != nil {
		return nil, fail
	}
	var buf bytes.Buffer
	code := ExitFailed
	if errs := s.refuse(args); len(errs) > 0 {
		o := &out{w: &buf, json: true, command: name}
		_ = o.done(nil, errs, true, nil, "")
	} else {
		code = s.run(ctx, mcpCommand(s.project, mcpTools[i], args), &buf, s.stderr)
	}
	text := bytes.TrimSpace(buf.Bytes())
	if !json.Valid(text) {
		return nil, &mcpError{mcpInternalError, name + " produced no result"}
	}
	return map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": string(text)}},
		"structuredContent": json.RawMessage(text),
		"isError":           code != ExitOK,
	}, nil
}

func mcpCommand(project string, t mcpTool, args map[string]any) []string {
	argv := []string{"--json", "--project=" + project, t.name}
	switch t.name {
	case "check", "plan":
		for _, a := range t.args {
			if v, ok := args[a.name]; ok {
				argv = append(argv, "--"+strings.ReplaceAll(a.name, "_", "-")+"="+fmt.Sprint(v))
			}
		}
		return argv
	}
	v, _ := args[t.args[0].name].(string)
	if t.name == "resolve" && v == "" {
		return append(argv, "--all-profiles")
	}
	return append(argv, "--", v)
}

func (s *mcpServer) refuse(args map[string]any) model.Errors {
	p, errs := app.Open(s.project, io.Discard)
	if len(errs) > 0 {
		return errs
	}
	if db, ok := args["db"].(string); ok && p.Cfg.Target(db) == nil {
		return app.Fail(app.CodeNoTarget, "db must be the name of a target in rizome.hcl; URLs are refused", "use a target name from rizome.hcl")
	}
	for _, name := range []string{"against", "to"} {
		if v, _ := args[name].(string); v != "" && (!mcpRef.MatchString(v) || strings.Contains(v, "..")) {
			return app.Fail(app.CodeBadInput, name+" is not a plain Git ref or version name", "pass a branch, tag, commit or profile/x.y.z")
		}
	}
	return mcpNoSymlinks(p)
}

func mcpNoSymlinks(p *app.Project) model.Errors {
	root, err := filepath.EvalSymlinks(p.Dir)
	if err != nil {
		return app.Fail(app.CodeFiles, err.Error(), "")
	}
	pr := p.Cfg.Project
	for _, name := range []string{config.FileName, pr.SchemaDir, pr.ChangesDir, pr.ProfilesDir, pr.VersionsDir, ".rizome"} {
		path := filepath.Join(root, name)
		err := filepath.WalkDir(path, func(at string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			target, err := filepath.EvalSymlinks(at)
			if err != nil || target != at || d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%s is or goes through a symbolic link", name)
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return app.Fail(app.CodeNotAllowed, "rizome mcp reads only files inside the project: "+err.Error(), "replace the link with a real file or folder")
		}
	}
	return nil
}
