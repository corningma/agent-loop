package tool_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/tool"
	"github.com/corningma/agent-loop/tool/builtin"
)

type echoArgs struct {
	Text  string `json:"text" desc:"text to echo" minlen:"1" maxlen:"100"`
	Count int    `json:"count,omitempty" desc:"repetitions" min:"1" max:"5"`
}

func echoTool() *tool.Registered {
	return tool.Define(tool.Definition[echoArgs]{
		Name:        "echo",
		Description: "Echoes text.",
		Execute: func(ctx *tool.Context, a echoArgs) (tool.Result, error) {
			times := a.Count
			if times == 0 {
				times = 1
			}
			return tool.Result{Content: strings.Repeat(a.Text, times)}, nil
		},
	})
}

func testCtx() *tool.Context {
	return &tool.Context{
		Ctx:     context.Background(),
		RunID:   "test",
		AgentID: "a",
		Turn:    1,
		Logger:  core.NopLogger{},
		State:   map[string]any{},
		Config:  map[string]any{},
		Inputs:  map[string]any{},
	}
}

func TestSchemaGeneration(t *testing.T) {
	schema := tool.SchemaFor(mustType(echoArgs{}))
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("no properties: %v", schema)
	}
	text, ok := props["text"].(map[string]any)
	if !ok {
		t.Fatalf("missing text property: %v", props)
	}
	if text["type"] != "string" {
		t.Errorf("text type = %v", text["type"])
	}
	if text["description"] != "text to echo" {
		t.Errorf("description = %v (desc tag must flow into the schema)", text["description"])
	}
	if text["minLength"] != 1 || text["maxLength"] != 100 {
		t.Errorf("length constraints missing: %v", text)
	}
	count, _ := props["count"].(map[string]any)
	if count["minimum"] != float64(1) && count["minimum"] != 1 {
		t.Errorf("minimum = %v", count["minimum"])
	}

	required, _ := schema["required"].([]string)
	if len(required) != 1 || required[0] != "text" {
		t.Errorf("required = %v (omitempty fields must not be required)", required)
	}
}

func TestDecodeArgsRejectsUnknownFields(t *testing.T) {
	_, err := tool.DecodeArgs[echoArgs](map[string]any{"text": "hi", "bogus": 1})
	if err == nil {
		t.Fatal("expected unknown field rejection")
	}
}

func TestDecodeArgsEnforcesConstraints(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"too short", map[string]any{"text": ""}, "minlen"},
		{"too long", map[string]any{"text": strings.Repeat("x", 101)}, "maxlen"},
		{"below min", map[string]any{"text": "a", "count": 0}, ""},
		{"above max", map[string]any{"text": "a", "count": 9}, "maximum"},
		{"wrong type", map[string]any{"text": 5}, "expected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tool.DecodeArgs[echoArgs](tc.args)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error mentioning %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err.Error(), tc.want)
			}
		})
	}
}

func TestRegistryRejectsBadTools(t *testing.T) {
	r := tool.NewRegistry()

	if err := r.TryRegister(&tool.Registered{Name: "bad.name", Description: "d"}); err == nil {
		t.Error("dot in tool name must be rejected (providers disallow it)")
	}
	if err := r.TryRegister(&tool.Registered{Name: "ok", Description: ""}); err == nil {
		t.Error("empty description must be rejected")
	}

	if err := r.TryRegister(echoTool()); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := r.TryRegister(echoTool()); err == nil {
		t.Error("duplicate registration must be rejected")
	}
}

func TestExecutionReturnsValidationErrorsToTheModel(t *testing.T) {
	r := tool.NewRegistry().Register(echoTool())
	res, err := r.Get("echo")
	if err != nil {
		t.Fatal(err)
	}
	out, err := res.Execute(testCtx(), map[string]any{"text": ""})
	if err != nil {
		t.Fatalf("validation must not be an error: %v", err)
	}
	if !out.IsError {
		t.Error("expected IsError for invalid args")
	}
	if !strings.Contains(out.Content, "Invalid arguments") {
		t.Errorf("content = %q", out.Content)
	}
}

func TestTransformArgsNormalises(t *testing.T) {
	trim := tool.Define(tool.Definition[echoArgs]{
		Name:        "trim",
		Description: "Trims input.",
		TransformArgs: func(ctx *tool.Context, a echoArgs) (echoArgs, error) {
			a.Text = strings.TrimSpace(strings.ToUpper(a.Text))
			return a, nil
		},
		Execute: func(ctx *tool.Context, a echoArgs) (tool.Result, error) {
			return tool.Result{Content: "<" + a.Text + ">"}, nil
		},
	})
	out, err := trim.Execute(testCtx(), map[string]any{"text": "  padded  "})
	if err != nil {
		t.Fatal(err)
	}
	if out.Content != "<PADDED>" {
		t.Errorf("content = %q", out.Content)
	}
}

func TestFSToolsRespectWorkspace(t *testing.T) {
	dir := t.TempDir()
	reg := tool.NewRegistry()
	for _, def := range builtin.FSTools(builtin.FSOptions{Root: dir}) {
		reg.Register(def)
	}

	write, _ := reg.Get("fs_write")
	if _, err := write.Execute(testCtx(), map[string]any{"path": "notes/a.txt", "content": "line1\nline2"}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes/a.txt")); err != nil {
		t.Fatalf("file not created: %v", err)
	}

	read, _ := reg.Get("fs_read")
	out, err := read.Execute(testCtx(), map[string]any{"path": "notes/a.txt"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(out.Content, "1\tline1") {
		t.Errorf("numbered output missing: %q", out.Content)
	}

	if _, err := read.Execute(testCtx(), map[string]any{"path": "../../etc/passwd"}); err == nil {
		t.Error("path traversal must be denied")
	}
}

func TestDeleteRefusesDirectories(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	del := builtin.DeleteFile(builtin.FSOptions{Root: dir})
	if _, err := del.Execute(testCtx(), map[string]any{"path": "sub"}); err == nil {
		t.Fatal("deleting a directory must be denied")
	}
}

func TestScratchpadRoundTrip(t *testing.T) {
	reg := tool.NewRegistry()
	for _, def := range builtin.StateTools() {
		reg.Register(def)
	}
	ctx := testCtx()

	set, _ := reg.Get("state_set")
	if _, err := set.Execute(ctx, map[string]any{"key": "order", "value": map[string]any{"id": "A1"}}); err != nil {
		t.Fatal(err)
	}
	get, _ := reg.Get("state_get")
	out, err := get.Execute(ctx, map[string]any{"key": "order"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Content, `"A1"`) {
		t.Errorf("content = %q", out.Content)
	}

	missing, _ := get.Execute(ctx, map[string]any{"key": "nope"})
	if !missing.IsError {
		t.Error("missing key should be reported as an error")
	}
}

func TestHTTPHostAllowlist(t *testing.T) {
	def := builtin.HTTPRequest(builtin.HTTPOptions{
		AllowHosts: []string{"api.internal"},
	})
	if _, err := def.Execute(testCtx(), map[string]any{"url": "https://evil.example.com/x"}); err == nil {
		t.Fatal("host outside the allowlist must be denied")
	}
	if _, err := def.Execute(testCtx(), map[string]any{"url": "https://api.internal/x"}); err == nil {
		t.Fatal("expected a connection error, not a policy denial")
	} else if strings.Contains(err.Error(), "not allowed") {
		t.Errorf("allowlisted host was denied: %v", err)
	}
}
