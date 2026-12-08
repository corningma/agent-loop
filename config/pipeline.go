package config

import (
	"fmt"
	"strings"

	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/expr"
)

// ---------------------------------------------------------------------------
// 管线（pipeline）：把编排与节点业务逻辑变成配置
//
// 引擎保持通用：这里只做「YAML → 声明式 AST」的解析与校验，不 import flow
// （那会形成 config ← flow 的反向依赖）。运行时由 runtime 把 Pipeline 编译
// 成 flow.Definition，业务侧不需要写 Go 闭包。
//
// 能配置化的三档，按能力从弱到强：
//
//	1. 编排决策      branch.when / loop.while / when          → 表达式
//	2. 声明式动作    agent / tool / approval + 参数模板        → 字段
//	3. 纯计算        compute.set 里的表达式                    → 表达式
//
// 唯一保留给 Go 的是 kind=go：任意业务逻辑（调外部 API、状态机）。
// 这不是妥协 —— 强行把图灵完备逻辑塞进 DSL 会得到最难维护的东西。
// ---------------------------------------------------------------------------

// Pipeline is one declarative flow.
type Pipeline struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description" json:"description,omitempty"`
	Entry       string `yaml:"entry" json:"entry"`
	// MaxSteps bounds node transitions (cycle guard).
	MaxSteps int `yaml:"maxSteps" json:"maxSteps,omitempty"`
	// Retry is the default retry policy for nodes that do not override it.
	Retry *RetryConfig   `yaml:"retry" json:"retry,omitempty"`
	Nodes []PipelineNode `yaml:"nodes" json:"nodes"`
}

// PipelineNode is one declarative node.
//
// Every kind-specific field is optional and validated per kind, so a
// misconfigured node fails at load time with a precise message instead of
// silently doing nothing at runtime.
type PipelineNode struct {
	ID   string `yaml:"id" json:"id"`
	Kind string `yaml:"kind" json:"kind"`
	// Description is documentation only.
	Description string `yaml:"description" json:"description,omitempty"`

	// --- control flow (all kinds) ---
	// Next is the static successor.
	Next string `yaml:"next" json:"next,omitempty"`
	// When skips this node when the expression is false.
	When string `yaml:"when" json:"when,omitempty"`
	// OnErrorNext routes here instead of failing the flow.
	OnErrorNext string `yaml:"onErrorNext" json:"onErrorNext,omitempty"`
	// Timeout bounds one attempt (e.g. "30s").
	Timeout Duration `yaml:"timeout" json:"timeout,omitempty"`
	// Retry overrides the flow-level policy.
	Retry *RetryConfig `yaml:"retry" json:"retry,omitempty"`

	// --- kind: agent ---
	Agent  string `yaml:"agent" json:"agent,omitempty"`
	Prompt string `yaml:"prompt" json:"prompt,omitempty"`
	// Model overrides the agent's model for this node only, so one agent can be
	// cheap where it classifies and strong where it composes. Empty means "use
	// the agent's configured model". Only valid on kind: agent.
	Model string `yaml:"model" json:"model,omitempty"`

	// --- kind: tool ---
	Tool string         `yaml:"tool" json:"tool,omitempty"`
	Args map[string]any `yaml:"args" json:"args,omitempty"`

	// --- kind: branch ---
	Routes []PipelineRoute `yaml:"routes" json:"routes,omitempty"`
	Else   string          `yaml:"else" json:"else,omitempty"`

	// --- kind: compute ---
	Set map[string]string `yaml:"set" json:"set,omitempty"`

	// --- kind: loop ---
	MaxIterations int           `yaml:"maxIterations" json:"maxIterations,omitempty"`
	While         string        `yaml:"while" json:"while,omitempty"`
	Body          *PipelineNode `yaml:"body" json:"body,omitempty"`

	// --- kind: map ---
	// Items is an expression producing a list.
	Items       string `yaml:"items" json:"items,omitempty"`
	Concurrency int    `yaml:"concurrency" json:"concurrency,omitempty"`

	// --- kind: parallel ---
	Mode     string          `yaml:"mode" json:"mode,omitempty"`
	Branches []*PipelineNode `yaml:"branches" json:"branches,omitempty"`

	// --- kind: approval ---
	Question string `yaml:"question" json:"question,omitempty"`
	OnDeny   string `yaml:"onDeny" json:"onDeny,omitempty"`

	// --- kind: choose ---
	// Options is an expression evaluating to a list of options. Each element is
	// either a plain string (used as both value and label) or an object with
	// value/label keys, so a query node can return structured candidates.
	Options string `yaml:"options" json:"options,omitempty"`
	// Save is the state key the picked value lands in.
	Save string `yaml:"save" json:"save,omitempty"`
	// Default is used when no interactive chooser is wired.
	Default string `yaml:"default" json:"default,omitempty"`
	// Notice is an optional advisory rendered separately from the question,
	// e.g. "已退票，请重新选择". Keeping it out of `question` lets a UI style it
	// as a banner; appended to the question it made a repeat prompt look
	// identical to the first one.
	Notice string `yaml:"notice" json:"notice,omitempty"`

	// --- kind: subflow ---
	Flow     string         `yaml:"flow" json:"flow,omitempty"`
	SubInput map[string]any `yaml:"subInput" json:"subInput,omitempty"`

	// --- kind: go ---
	// Action names a function registered by the application via
	// flow.RegisterAction. This is the escape hatch for logic that cannot be
	// expressed declaratively.
	Action string `yaml:"action" json:"action,omitempty"`
}

// PipelineRoute is one branch arm.
type PipelineRoute struct {
	// When is an expression; empty means "always".
	When string `yaml:"when" json:"when,omitempty"`
	To   string `yaml:"to" json:"to"`
}

// PipelineKinds are the node kinds a pipeline may declare.
var PipelineKinds = map[string]bool{
	"agent":    true,
	"tool":     true,
	"compute":  true,
	"branch":   true,
	"loop":     true,
	"map":      true,
	"parallel": true,
	"approval": true,
	"choose":   true,
	"subflow":  true,
	"go":       true,
}

// ValidatePipeline performs every check that does not need the flow package.
//
// Two classes of problem are caught here rather than at run time:
//   - structural (missing required fields, unknown kinds, dangling references)
//   - expression syntax (so a typo in `when:` fails on load, not mid-release)
func ValidatePipeline(p *Pipeline) error {
	if p == nil {
		return core.NewError(core.CodeConfigInvalid, "nil pipeline")
	}
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	if p.Name == "" {
		add("pipeline is missing a name")
	}
	if len(p.Nodes) == 0 {
		add("pipeline %q has no nodes", p.Name)
	}

	// Collect ids, including nested ones, so references can be checked.
	ids := map[string]struct{}{}
	var walk func(nodes []*PipelineNode, prefix string)
	walk = func(nodes []*PipelineNode, prefix string) {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			if n.ID == "" {
				add("%snode is missing an id", prefix)
				continue
			}
			full := prefix + n.ID
			if _, dup := ids[full]; dup {
				add("duplicate node id %q", full)
			}
			ids[full] = struct{}{}
			if n.Body != nil {
				walk([]*PipelineNode{n.Body}, full+"/")
			}
			if len(n.Branches) > 0 {
				walk(n.Branches, full+"/")
			}
		}
	}
	top := make([]*PipelineNode, len(p.Nodes))
	for i := range p.Nodes {
		top[i] = &p.Nodes[i]
	}
	walk(top, "")

	if p.Entry == "" {
		add("pipeline %q is missing entry", p.Name)
	} else if _, ok := ids[p.Entry]; !ok {
		add("entry node %q does not exist", p.Entry)
	}

	checkRef := func(from, to, where string) {
		if to == "" {
			return
		}
		if _, ok := ids[to]; !ok {
			add("%s.%s points to unknown node %q", from, where, to)
		}
	}
	checkExpr := func(from, where, src string) {
		if src == "" {
			return
		}
		if err := expr.ValidateExpr(src); err != nil {
			add("%s.%s: %v", from, where, err)
		}
	}

	var validateNode func(n *PipelineNode, path string)
	validateNode = func(n *PipelineNode, path string) {
		if n == nil {
			return
		}
		if !PipelineKinds[n.Kind] {
			add("%s: unknown kind %q (allowed: %s)", path, n.Kind, pipelineKindList())
			return
		}
		checkRef(path, n.Next, "next")
		checkRef(path, n.OnErrorNext, "onErrorNext")
		checkRef(path, n.OnDeny, "onDeny")
		checkExpr(path, "when", n.When)

		// `model` only means something on an agent node. Silently ignoring it on
		// other kinds would let an operator believe they changed the model.
		if n.Model != "" && n.Kind != "agent" {
			add("%s: `model` is only valid on kind: agent, not %q", path, n.Kind)
		}

		switch n.Kind {
		case "agent":
			if n.Agent == "" {
				add("%s: agent node needs `agent`", path)
			}
			if n.Prompt == "" {
				add("%s: agent node needs `prompt`", path)
			}
		case "tool":
			if n.Tool == "" {
				add("%s: tool node needs `tool`", path)
			}
		case "compute":
			if len(n.Set) == 0 {
				add("%s: compute node needs `set`", path)
			}
			for k, src := range n.Set {
				if err := expr.ValidateExpr(src); err != nil {
					add("%s.set.%s: %v", path, k, err)
				}
			}
		case "branch":
			if n.Next != "" {
				add("%s: branch node must use routes/else, not next", path)
			}
			if len(n.Routes) == 0 {
				add("%s: branch node needs at least one route", path)
			}
			for i, r := range n.Routes {
				if r.To == "" {
					add("%s.routes[%d] needs `to`", path, i)
				}
				checkRef(path, r.To, fmt.Sprintf("routes[%d].to", i))
				checkExpr(path, fmt.Sprintf("routes[%d].when", i), r.When)
			}
			if n.Else == "" {
				add("%s: branch node needs `else`", path)
			}
			checkRef(path, n.Else, "else")
		case "loop":
			if n.Body == nil {
				add("%s: loop node needs `body`", path)
			}
			if n.MaxIterations <= 0 {
				add("%s: loop node needs maxIterations > 0", path)
			}
			checkExpr(path, "while", n.While)
		case "map":
			if n.Body == nil {
				add("%s: map node needs `body`", path)
			}
			if n.Items == "" {
				add("%s: map node needs `items` (an expression producing a list)", path)
			} else if err := expr.ValidateExpr(n.Items); err != nil {
				add("%s.items: %v", path, err)
			}
		case "parallel":
			if len(n.Branches) == 0 {
				add("%s: parallel node needs `branches`", path)
			}
			if n.Mode != "" && n.Mode != "all" && n.Mode != "any" {
				add("%s: parallel mode must be all|any, got %q", path, n.Mode)
			}
		case "approval":
			if n.Question == "" {
				add("%s: approval node needs `question`", path)
			}
		case "choose":
			if n.Question == "" {
				add("%s: choose node needs `question`", path)
			}
			if n.Options == "" {
				add("%s: choose node needs `options` (an expression producing a list)", path)
			} else if err := expr.ValidateExpr(n.Options); err != nil {
				add("%s.options: %v", path, err)
			}
			if n.Save == "" {
				add("%s: choose node needs `save` (the state key for the picked value)", path)
			}
		case "subflow":
			if n.Flow == "" {
				add("%s: subflow node needs `flow`", path)
			}
		case "go":
			if n.Action == "" {
				add("%s: go node needs `action` (register it with flow.RegisterAction)", path)
			}
		}

		if n.Body != nil {
			validateNode(n.Body, path+"/"+n.Body.ID)
		}
		for _, b := range n.Branches {
			if b != nil {
				validateNode(b, path+"/"+b.ID)
			}
		}
	}
	for i := range p.Nodes {
		validateNode(&p.Nodes[i], p.Nodes[i].ID)
	}

	if len(problems) > 0 {
		return core.NewError(core.CodeConfigInvalid,
			"invalid pipeline %q:\n  - %s", p.Name, strings.Join(problems, "\n  - ")).
			WithDetails(map[string]any{"pipeline": p.Name, "problems": problems})
	}
	return nil
}

func pipelineKindList() string {
	kinds := make([]string, 0, len(PipelineKinds))
	for k := range PipelineKinds {
		kinds = append(kinds, k)
	}
	sortStrings(kinds)
	return strings.Join(kinds, ", ")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// ---------------------------------------------------------------------------
// MCP & Skill 配置
//
// 两者定位不同，不能合并成一个"能力"列表：
//
//	MCP   = 可执行能力   → 变成 tool.Registered，模型能调用
//	Skill = 提示词文档   → 拼进 systemPrompt，改变模型怎么想
//
// 把 skill 当 tool 会导致"技能"里藏代码；把 MCP 当 prompt 则完全无效。
// ---------------------------------------------------------------------------

// MCPConfig declares Model Context Protocol servers.
type MCPConfig struct {
	Servers []MCPServer `yaml:"servers" json:"servers,omitempty"`
}

// MCPServer is one stdio MCP server.
type MCPServer struct {
	// Name prefixes every tool from this server: "amap" → "amap_geo".
	Name    string   `yaml:"name" json:"name"`
	Command string   `yaml:"command" json:"command"`
	Args    []string `yaml:"args" json:"args,omitempty"`
	Env     []string `yaml:"env" json:"env,omitempty"`
	// Dir is the working directory for the server process.
	Dir string `yaml:"dir" json:"dir,omitempty"`
	// Tools is an allowlist of tool names (unprefixed). Empty exposes all.
	// An allowlist keeps one agent's surface minimal: an agent that geocodes
	// must not see a booking endpoint.
	Tools []string `yaml:"tools" json:"tools,omitempty"`
	// Timeout bounds one tools/call.
	Timeout Duration `yaml:"timeout" json:"timeout,omitempty"`
}

// SkillRef declares one skill document.
//
// Either Path (a SKILL.md file) or Dir (a directory of skills) may be set.
type SkillRef struct {
	// Name overrides the name found in frontmatter.
	Name string `yaml:"name" json:"name,omitempty"`
	// Path is a single SKILL.md file.
	Path string `yaml:"path" json:"path,omitempty"`
	// Dir loads every */SKILL.md under it.
	Dir string `yaml:"dir" json:"dir,omitempty"`
}
