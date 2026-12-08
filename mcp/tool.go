package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/tool"
)

// ToolPrefixSeparator joins a server name and a tool name.
//
// Underscore, not a dot: every model provider rejects dotted tool names, and
// the engine's own name validator rejects them too.
const ToolPrefixSeparator = "_"

// ToolName returns the registry name for a server's tool ("amap_geo").
func ToolName(server, toolName string) string {
	return server + ToolPrefixSeparator + toolName
}

// Tools connects to the configured servers and returns every exposed tool.
//
// The returned closer shuts the child processes down; the caller must call it
// when the loop closes, otherwise a worker-process leak accumulates on every
// rebuild.
func Tools(ctx context.Context, servers []ServerConfig) ([]*tool.Registered, func(), error) {
	var (
		out     []*tool.Registered
		clients []*Client
	)
	closeAll := func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}

	for _, cfg := range servers {
		c, err := Start(ctx, cfg)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		clients = append(clients, c)

		descriptors, err := c.ListTools(ctx)
		if err != nil {
			closeAll()
			return nil, nil, err
		}

		allow := toSet(cfg.Tools)
		exposed := 0
		for _, d := range descriptors {
			if len(allow) > 0 {
				if _, ok := allow[d.Name]; !ok {
					// An allowlist keeps the model's surface minimal: an agent that
					// only needs geocoding must not see a booking endpoint.
					continue
				}
			}
			out = append(out, adaptTool(c, cfg, d))
			exposed++
		}
		if len(allow) > 0 && exposed != len(allow) {
			// A configured tool the server never advertised is a typo or a
			// version drift. Report it rather than shipping a registry that is
			// quietly missing a capability.
			var missing []string
			for name := range allow {
				found := false
				for _, d := range descriptors {
					if d.Name == name {
						found = true
						break
					}
				}
				if !found {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				closeAll()
				return nil, nil, core.NewError(core.CodeConfigInvalid,
					"mcp server %q does not advertise configured tool(s): %s",
					cfg.Name, strings.Join(missing, ", "))
			}
		}
	}

	return out, closeAll, nil
}

// adaptTool wraps one MCP tool as a tool.Registered.
//
// The MCP inputSchema is passed through unchanged: it is already a JSON Schema
// object, and re-deriving it would lose constraints the server declared.
func adaptTool(c *Client, cfg ServerConfig, d ToolDescriptor) *tool.Registered {
	schema := d.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	desc := d.Description
	if desc == "" {
		desc = fmt.Sprintf("%s (from MCP server %q)", d.Name, cfg.Name)
	}

	return &tool.Registered{
		Name:        ToolName(cfg.Name, d.Name),
		Description: desc,
		Timeout:     int64(timeout),
		// MCP tools reach the outside world by definition; declaring network is
		// the conservative choice for policy and audit.
		SideEffect: tool.SideEffectNetwork,
		Tags:       []string{"mcp", cfg.Name},
		Source:     "mcp:" + cfg.Name,
		Schema:     schema,
		Execute: func(tctx *tool.Context, raw map[string]any) (tool.Result, error) {
			ctx := tctx.Ctx
			if ctx == nil {
				ctx = context.Background()
			}
			callCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			text, isError, err := c.CallTool(callCtx, d.Name, raw)
			if err != nil {
				return tool.Result{}, err
			}
			if isError {
				// A tool-level failure is data for the model to react to, not a
				// framework error: the model may retry with different arguments.
				return tool.Result{Content: text, IsError: true}, nil
			}
			return tool.Result{Content: text, Data: map[string]any{"text": text}}, nil
		},
	}
}

func toSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(items))
	for _, s := range items {
		if s = strings.TrimSpace(s); s != "" {
			out[s] = struct{}{}
		}
	}
	return out
}
