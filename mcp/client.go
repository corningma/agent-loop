// Package mcp connects Model Context Protocol servers and exposes their tools
// to the agent-loop tool registry.
//
// Scope: tools only. MCP also defines resources, prompts, sampling and roots;
// none of those map onto this engine's abstractions (a tool has a JSON schema
// and a side-effect class; a prompt fragment does not, and sampling would let a
// server drive our model — a trust boundary we do not want to open implicitly).
// Keeping the surface at tools/list + tools/call is what makes this integration
// small enough to reason about.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/corningma/agent-loop/core"
)

// ServerConfig describes one MCP server to launch over stdio.
type ServerConfig struct {
	// Name prefixes every tool this server exposes ("amap_geo"), so two servers
	// may legitimately define a tool with the same name.
	Name    string
	Command string
	Args    []string
	Env     []string
	// Dir is the working directory for the child process.
	Dir string
	// Tools is an allowlist of tool names to expose (unprefixed). Empty means
	// "every tool the server advertises".
	Tools []string
	// Timeout bounds one tools/call. Zero uses 60s.
	Timeout time.Duration
	// InitTimeout bounds the handshake. Zero uses 20s.
	InitTimeout time.Duration
}

// ToolDescriptor is one tool as advertised by a server.
type ToolDescriptor struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Client is a live stdio connection to one MCP server.
type Client struct {
	cfg    ServerConfig
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader

	mu     sync.Mutex
	nextID int64

	// pending maps a request id to the channel that will receive its response.
	pendingMu sync.Mutex
	pending   map[int64]chan rpcResponse

	closed atomic.Bool
	done   chan struct{}
	// doneOnce guards close(done): both Close() and readLoop's return path need
	// to signal completion, and closing the same channel twice panics.
	doneOnce sync.Once
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message)
}

// Start launches the server and performs the MCP handshake.
//
// A failed handshake is a hard error: a server that cannot initialise will never
// return tools, and silently continuing would make an agent look like it "found
// nothing" instead of "could not ask".
func Start(ctx context.Context, cfg ServerConfig) (*Client, error) {
	if cfg.Name == "" {
		return nil, core.NewError(core.CodeConfigInvalid, "mcp server needs a name")
	}
	if cfg.Command == "" {
		return nil, core.NewError(core.CodeConfigInvalid,
			"mcp server %q needs a command", cfg.Name)
	}
	if cfg.InitTimeout <= 0 {
		cfg.InitTimeout = 20 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}

	// exec.Command with a config-supplied program is inherent to MCP stdio
	// transport: the whole protocol is "launch this server and talk JSON-RPC to
	// it". The trust boundary is the config file, which is operator-owned, and
	// no model output reaches Command or Args. Callers who accept MCP server
	// definitions from an untrusted source must validate them before Build.
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err,
			"mcp server %q: open stdin", cfg.Name)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err,
			"mcp server %q: open stdout", cfg.Name)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err,
			"mcp server %q: start %q", cfg.Name, cfg.Command)
	}

	c := &Client{
		cfg:     cfg,
		cmd:     cmd,
		stdin:   stdin,
		stdout:  bufio.NewReaderSize(stdout, 1<<20),
		pending: map[int64]chan rpcResponse{},
		done:    make(chan struct{}),
	}
	go c.readLoop()

	initCtx, cancel := context.WithTimeout(ctx, cfg.InitTimeout)
	defer cancel()
	if err := c.initialize(initCtx); err != nil {
		c.Close()
		if s := strings.TrimSpace(stderrBuf.String()); s != "" {
			return nil, core.NewError(core.CodeConfigInvalid,
				"mcp server %q handshake failed: %v (stderr: %s)", cfg.Name, err, s)
		}
		return nil, core.NewError(core.CodeConfigInvalid,
			"mcp server %q handshake failed: %v", cfg.Name, err)
	}
	return c, nil
}

// initialize performs the MCP handshake.
func (c *Client) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "agent-loop",
			"version": "1",
		},
	}
	if _, err := c.call(ctx, "initialize", params); err != nil {
		return err
	}
	// The spec requires this notification after a successful initialize.
	return c.notify("notifications/initialized", map[string]any{})
}

// ListTools returns the server's advertised tools.
func (c *Client) ListTools(ctx context.Context) ([]ToolDescriptor, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []ToolDescriptor `json:"tools"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, core.Wrap(core.CodeProviderError, err,
			"mcp server %q: decode tools/list", c.cfg.Name)
	}
	return out.Tools, nil
}

// CallTool invokes one tool and returns its textual result.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	params := map[string]any{"name": name, "arguments": args}
	raw, err := c.call(ctx, "tools/call", params)
	if err != nil {
		return "", true, err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", true, core.Wrap(core.CodeProviderError, err,
			"mcp server %q: decode tools/call", c.cfg.Name)
	}
	var sb strings.Builder
	for _, part := range out.Content {
		if part.Type == "text" {
			sb.WriteString(part.Text)
		}
	}
	return sb.String(), out.IsError, nil
}

// Close terminates the server.
func (c *Client) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.signalDone()
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	_, _ = c.cmd.Process.Wait()
	return nil
}

// signalDone closes the completion channel exactly once.
func (c *Client) signalDone() {
	c.doneOnce.Do(func() { close(c.done) })
}

// ---------------------------------------------------------------------------
// JSON-RPC plumbing
// ---------------------------------------------------------------------------

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.closed.Load() {
		return nil, core.NewError(core.CodeProviderError,
			"mcp server %q is closed", c.cfg.Name)
	}
	id := atomic.AddInt64(&c.nextID, 1)
	ch := make(chan rpcResponse, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()

	body, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0", ID: id, Method: method, Params: params,
	})
	if err != nil {
		return nil, core.Wrap(core.CodeInternal, err, "encode %s", method)
	}

	c.mu.Lock()
	_, werr := c.stdin.Write(append(body, '\n'))
	c.mu.Unlock()
	if werr != nil {
		return nil, core.Wrap(core.CodeProviderError, werr,
			"mcp server %q: write %s", c.cfg.Name, method)
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, core.NewError(core.CodeProviderError,
				"mcp server %q: %s failed: %s", c.cfg.Name, method, resp.Error.Error())
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, core.AbortError("mcp " + c.cfg.Name + " " + method)
	case <-c.done:
		return nil, core.NewError(core.CodeProviderError,
			"mcp server %q exited during %s", c.cfg.Name, method)
	}
}

func (c *Client) notify(method string, params any) error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	})
	if err != nil {
		return core.Wrap(core.CodeInternal, err, "encode notification %s", method)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, werr := c.stdin.Write(append(body, '\n'))
	return werr
}

// readLoop dispatches responses to their waiting callers.
func (c *Client) readLoop() {
	defer c.signalDone()
	for {
		line, err := c.stdout.ReadBytes('\n')
		if len(line) > 0 {
			c.dispatch(line)
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) dispatch(line []byte) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return
	}
	var resp rpcResponse
	if err := json.Unmarshal([]byte(trimmed), &resp); err != nil {
		// Servers may emit notifications or log lines; ignoring unparsable
		// frames is safer than tearing down a working connection.
		return
	}
	if resp.ID == 0 {
		return // notification, not a response
	}
	c.pendingMu.Lock()
	ch, ok := c.pending[resp.ID]
	delete(c.pending, resp.ID)
	c.pendingMu.Unlock()
	if ok {
		select {
		case ch <- resp:
		default:
		}
	}
}
