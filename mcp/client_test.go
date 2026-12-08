package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/enterprise/agentloop/tool"
)

// fakeServer writes an executable that speaks just enough MCP over stdio.
//
// A hand-written shell script instead of a Go test server keeps the fixture
// tiny and makes the wire format explicit: if the client stops sending what MCP
// expects, this test fails rather than the fixture quietly adapting.
func fakeServer(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-mcp.sh")
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// echoServer answers initialize / tools/list / tools/call.
//
// It ECHOES the request id instead of hardcoding one: the client numbers
// requests sequentially, so a fixed id only lines up for the exact call order
// the fixture was written for. Hardcoding made CallTool wait forever on a
// response addressed to a different id.
const echoServer = `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | grep -o '"id":[0-9]*' | head -1 | cut -d: -f2)
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}\n' "$id"
      ;;
    *'"method":"notifications/initialized"'*)
      ;;
    *'"method":"tools/list"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"geo","description":"geocode","inputSchema":{"type":"object","properties":{"address":{"type":"string"}},"required":["address"]}},{"name":"route","description":"plan a route","inputSchema":{"type":"object","properties":{}}}]}}\n' "$id"
      ;;
    *'"method":"tools/call"'*)
      case "$line" in
        *'"name":"fail"'*)
          printf '{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"bad input"}],"isError":true}}\n' "$id"
          ;;
        *)
          printf '{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"call-ok"}],"isError":false}}\n' "$id"
          ;;
      esac
      ;;
  esac
done`

func TestStartAndListTools(t *testing.T) {
	bin := fakeServer(t, echoServer)
	c, err := Start(context.Background(), ServerConfig{Name: "amap", Command: bin})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer c.Close()

	tools, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("tools = %d, want 2", len(tools))
	}
	if tools[0].Name != "geo" || tools[0].Description != "geocode" {
		t.Fatalf("unexpected tool: %+v", tools[0])
	}
	// The input schema must survive untouched: re-deriving it would drop
	// constraints the server declared.
	if tools[0].InputSchema["type"] != "object" {
		t.Fatalf("schema lost: %+v", tools[0].InputSchema)
	}
}

func TestCallTool(t *testing.T) {
	bin := fakeServer(t, echoServer)
	c, err := Start(context.Background(), ServerConfig{Name: "amap", Command: bin})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer c.Close()

	text, isErr, err := c.CallTool(context.Background(), "geo", map[string]any{"address": "shenzhen"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if text != "call-ok" || isErr {
		t.Fatalf("text=%q isErr=%v", text, isErr)
	}
}

// TestToolsPrefixedAndAllowlisted is the property that keeps one agent's
// surface minimal: an agent that geocodes must not see a booking endpoint.
func TestToolsPrefixedAndAllowlisted(t *testing.T) {
	bin := fakeServer(t, echoServer)
	tools, closer, err := Tools(context.Background(), []ServerConfig{
		{Name: "amap", Command: bin, Tools: []string{"geo"}},
	})
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	defer closer()

	if len(tools) != 1 {
		t.Fatalf("exposed %d tools, want 1 (allowlist)", len(tools))
	}
	if tools[0].Name != "amap_geo" {
		t.Fatalf("name = %q, want amap_geo (server-prefixed)", tools[0].Name)
	}
	if tools[0].SideEffect != tool.SideEffectNetwork {
		t.Fatalf("side effect = %v, want network", tools[0].SideEffect)
	}
}

// TestUnknownAllowlistedToolFails: a configured tool the server never advertises
// is a typo or version drift, not something to ship silently.
func TestUnknownAllowlistedToolFails(t *testing.T) {
	bin := fakeServer(t, echoServer)
	_, closer, err := Tools(context.Background(), []ServerConfig{
		{Name: "amap", Command: bin, Tools: []string{"geo", "does_not_exist"}},
	})
	if closer != nil {
		defer closer()
	}
	if err == nil {
		t.Fatal("expected an error for an unadvertised tool")
	}
	if !strings.Contains(err.Error(), "does_not_exist") {
		t.Fatalf("error should name the missing tool: %v", err)
	}
}

// TestHandshakeFailureIsLoud: a server that never answers initialize must abort
// the build, not yield an empty tool set that looks like "found nothing".
func TestHandshakeFailureIsLoud(t *testing.T) {
	bin := fakeServer(t, `sleep 30`) // never answers
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, err := Start(ctx, ServerConfig{
		Name: "silent", Command: bin, InitTimeout: 300 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected a handshake failure")
	}
	if !strings.Contains(err.Error(), "handshake failed") {
		t.Fatalf("error should mention the handshake: %v", err)
	}
}

// TestMissingCommandFailsEarly: a typo in command must be a config error, not a
// mysterious empty registry.
func TestMissingCommandFailsEarly(t *testing.T) {
	_, err := Start(context.Background(), ServerConfig{Name: "x"})
	if err == nil || !strings.Contains(err.Error(), "needs a command") {
		t.Fatalf("want a 'needs a command' error, got %v", err)
	}
}

// TestCloseIsIdempotent: Loop.Close may run twice (defer + explicit), and a
// double-close must not panic.
func TestCloseIsIdempotent(t *testing.T) {
	bin := fakeServer(t, echoServer)
	c, err := Start(context.Background(), ServerConfig{Name: "amap", Command: bin})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second close must be a no-op: %v", err)
	}
}

// TestToolNameFormat pins the prefix rule: providers reject dotted names, so the
// separator must stay an underscore.
func TestToolNameFormat(t *testing.T) {
	got := ToolName("amap", "direction_transit")
	want := "amap_direction_transit"
	if got != want {
		t.Fatalf("ToolName = %q, want %q", got, want)
	}
	if strings.ContainsAny(got, ".:-") {
		t.Fatalf("tool name %q contains a separator providers reject", got)
	}
}

var _ = fmt.Sprintf
