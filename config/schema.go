// Package config defines the agent-loop configuration model, its defaults and
// its validation rules.
//
// The model is deliberately plain structs with explicit defaults so that a
// config file may be empty: Defaults() returns a fully usable configuration.
package config

import (
	"strings"
)

// Version is the only accepted schema version.
const Version = 1

// ---------------------------------------------------------------------------
// Providers and models
// ---------------------------------------------------------------------------

// ProviderKind selects an adapter.
type ProviderKind string

const (
	ProviderOpenAI    ProviderKind = "openai"
	ProviderAnthropic ProviderKind = "anthropic"
	ProviderMock      ProviderKind = "mock"
	ProviderCustom    ProviderKind = "custom"
)

// Provider is the connection settings for one upstream.
type Provider struct {
	Kind ProviderKind `yaml:"kind" json:"kind"`
	// Module points at a Go plugin/registration key when Kind == custom.
	Module     string            `yaml:"module" json:"module,omitempty"`
	BaseURL    string            `yaml:"baseUrl" json:"baseUrl,omitempty"`
	APIKey     string            `yaml:"apiKey" json:"apiKey,omitempty"`
	APIKeyEnv  string            `yaml:"apiKeyEnv" json:"apiKeyEnv,omitempty"`
	Headers    map[string]string `yaml:"headers" json:"headers,omitempty"`
	APIVersion string            `yaml:"apiVersion" json:"apiVersion,omitempty"`
	Timeout    Duration          `yaml:"timeout" json:"timeout,omitempty"`
	ExtraBody  map[string]any    `yaml:"extraBody" json:"extraBody,omitempty"`
	// MaxRetries mirrors the anthropic/openai server-side retry count.
	MaxRetries int `yaml:"maxRetries" json:"maxRetries,omitempty"`
}

// Pricing is per-million-token USD pricing used for cost accounting.
type Pricing struct {
	InputPerMTok     float64 `yaml:"inputPerMTok" json:"inputPerMTok"`
	OutputPerMTok    float64 `yaml:"outputPerMTok" json:"outputPerMTok"`
	CacheReadPerMTok float64 `yaml:"cacheReadPerMTok" json:"cacheReadPerMTok,omitempty"`
}

// Model is a logical alias an agent refers to.
type Model struct {
	ID                string   `yaml:"id" json:"id"`
	DisplayName       string   `yaml:"displayName" json:"displayName,omitempty"`
	Model             string   `yaml:"model" json:"model"`
	Provider          string   `yaml:"provider" json:"provider"`
	ContextWindow     int      `yaml:"contextWindow" json:"contextWindow,omitempty"`
	MaxOutputTokens   int      `yaml:"maxOutputTokens" json:"maxOutputTokens,omitempty"`
	Temperature       float64  `yaml:"temperature" json:"temperature,omitempty"`
	TopP              float64  `yaml:"topP" json:"topP,omitempty"`
	SupportsTools     *bool    `yaml:"supportsTools" json:"supportsTools,omitempty"`
	SupportsVision    *bool    `yaml:"supportsVision" json:"supportsVision,omitempty"`
	SupportsStreaming *bool    `yaml:"supportsStreaming" json:"supportsStreaming,omitempty"`
	Pricing           *Pricing `yaml:"pricing" json:"pricing,omitempty"`
	Fallback          []string `yaml:"fallback" json:"fallback,omitempty"`
	Tags              []string `yaml:"tags" json:"tags,omitempty"`
}

// ToolsEnabled reports whether the model accepts tool definitions.
func (m Model) ToolsEnabled() bool { return m.SupportsTools == nil || *m.SupportsTools }

// ---------------------------------------------------------------------------
// Policy, retry, budget
// ---------------------------------------------------------------------------

// RetryConfig mirrors core.RetryPolicy for YAML.
type RetryConfig struct {
	Attempts int      `yaml:"attempts" json:"attempts,omitempty"`
	Base     Duration `yaml:"base" json:"base,omitempty"`
	Max      Duration `yaml:"max" json:"max,omitempty"`
	Jitter   *float64 `yaml:"jitter" json:"jitter,omitempty"`
}

// Budget caps one run along six dimensions.
type Budget struct {
	MaxTurns        int      `yaml:"maxTurns" json:"maxTurns,omitempty"`
	MaxToolCalls    int      `yaml:"maxToolCalls" json:"maxToolCalls,omitempty"`
	MaxInputTokens  int      `yaml:"maxInputTokens" json:"maxInputTokens,omitempty"`
	MaxOutputTokens int      `yaml:"maxOutputTokens" json:"maxOutputTokens,omitempty"`
	MaxCostUSD      float64  `yaml:"maxCostUsd" json:"maxCostUsd,omitempty"`
	MaxWallClock    Duration `yaml:"maxWallClock" json:"maxWallClock,omitempty"`
	WarnAtRatio     *float64 `yaml:"warnAtRatio" json:"warnAtRatio,omitempty"`
}

// Policy constrains which tools may run and how.
type Policy struct {
	Allow           []string            `yaml:"allow" json:"allow,omitempty"`
	Deny            []string            `yaml:"deny" json:"deny,omitempty"`
	RequireApproval []string            `yaml:"requireApproval" json:"requireApproval,omitempty"`
	Timeouts        map[string]Duration `yaml:"timeouts" json:"timeouts,omitempty"`
	MaxOutputChars  int                 `yaml:"maxOutputChars" json:"maxOutputChars,omitempty"`
}

// ---------------------------------------------------------------------------
// Guardrails
// ---------------------------------------------------------------------------

// GuardrailStage is where a guardrail runs.
type GuardrailStage string

const (
	StageInput    GuardrailStage = "input"
	StagePreTool  GuardrailStage = "preTool"
	StagePostTool GuardrailStage = "postTool"
	StageOutput   GuardrailStage = "output"
)

// GuardrailAction is what happens on a hit.
type GuardrailAction string

const (
	ActionBlock  GuardrailAction = "block"
	ActionRedact GuardrailAction = "redact"
	ActionWarn   GuardrailAction = "warn"
)

// GuardrailDef is one configured check.
type GuardrailDef struct {
	ID      string          `yaml:"id" json:"id"`
	Kind    string          `yaml:"kind" json:"kind"`
	Stage   GuardrailStage  `yaml:"stage" json:"stage"`
	Action  GuardrailAction `yaml:"action" json:"action"`
	Config  map[string]any  `yaml:"config" json:"config,omitempty"`
	Enabled *bool           `yaml:"enabled" json:"enabled,omitempty"`
}

// IsEnabled defaults to true.
func (g GuardrailDef) IsEnabled() bool { return g.Enabled == nil || *g.Enabled }

// ---------------------------------------------------------------------------
// Agents
// ---------------------------------------------------------------------------

// Agent is the unit of work.
type Agent struct {
	ID               string   `yaml:"id" json:"id"`
	Description      string   `yaml:"description" json:"description,omitempty"`
	Model            string   `yaml:"model" json:"model"`
	SystemPrompt     string   `yaml:"systemPrompt" json:"systemPrompt,omitempty"`
	SystemPromptFile string   `yaml:"systemPromptFile" json:"systemPromptFile,omitempty"`
	Tools            []string `yaml:"tools" json:"tools,omitempty"`
	// Skills names entries from the top-level `skills:` list to mount into this
	// agent's system prompt. Mounting is per-agent on purpose: the requirement
	// analyst's methodology must not leak into every other agent's prompt.
	Skills          []string    `yaml:"skills" json:"skills,omitempty"`
	Policy          Policy      `yaml:"policy" json:"policy,omitempty"`
	Budget          Budget      `yaml:"budget" json:"budget,omitempty"`
	Retry           RetryConfig `yaml:"retry" json:"retry,omitempty"`
	Guardrails      []string    `yaml:"guardrails" json:"guardrails,omitempty"`
	Temperature     *float64    `yaml:"temperature" json:"temperature,omitempty"`
	MaxOutputTokens *int        `yaml:"maxOutputTokens" json:"maxOutputTokens,omitempty"`
	Tags            []string    `yaml:"tags" json:"tags,omitempty"`
}

// ---------------------------------------------------------------------------
// Memory, observability, server
// ---------------------------------------------------------------------------

// MemoryStrategy selects the compaction algorithm.
type MemoryStrategy string

const (
	StrategySlidingWindow MemoryStrategy = "sliding-window"
	StrategySummary       MemoryStrategy = "summary"
	StrategyTokenBudget   MemoryStrategy = "token-budget"
)

// LongTermConfig configures cross-run memory.
type LongTermConfig struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	Dir        string `yaml:"dir" json:"dir"`
	MaxEntries int    `yaml:"maxEntries" json:"maxEntries"`
}

// MemoryConfig governs conversation handling.
type MemoryConfig struct {
	Strategy           MemoryStrategy `yaml:"strategy" json:"strategy"`
	KeepLastTurns      int            `yaml:"keepLastTurns" json:"keepLastTurns"`
	CompactAfterTokens int            `yaml:"compactAfterTokens" json:"compactAfterTokens"`
	ReserveForOutput   int            `yaml:"reserveForOutput" json:"reserveForOutput"`
	Persist            *bool          `yaml:"persist" json:"persist,omitempty"`
	Dir                string         `yaml:"dir" json:"dir"`
	LongTerm           LongTermConfig `yaml:"longTerm" json:"longTerm"`
}

// Persists defaults to true.
func (m MemoryConfig) Persists() bool { return m.Persist == nil || *m.Persist }

// Observability controls logging and tracing.
type Observability struct {
	LogLevel   string   `yaml:"logLevel" json:"logLevel"`
	JSONLogs   *bool    `yaml:"jsonLogs" json:"jsonLogs,omitempty"`
	Trace      *bool    `yaml:"trace" json:"trace,omitempty"`
	TraceDir   string   `yaml:"traceDir" json:"traceDir"`
	RedactKeys []string `yaml:"redactKeys" json:"redactKeys,omitempty"`
}

// JSONOutput defaults to true.
func (o Observability) JSONOutput() bool { return o.JSONLogs == nil || *o.JSONLogs }

// TracingEnabled defaults to true.
func (o Observability) TracingEnabled() bool { return o.Trace == nil || *o.Trace }

// Server configures the HTTP API.
type Server struct {
	Host         string `yaml:"host" json:"host"`
	Port         int    `yaml:"port" json:"port"`
	APIKey       string `yaml:"apiKey" json:"apiKey,omitempty"`
	CORS         bool   `yaml:"cors" json:"cors,omitempty"`
	MaxBodyBytes int64  `yaml:"maxBodyBytes" json:"maxBodyBytes,omitempty"`
}

// Addr returns the listen address.
func (s Server) Addr() string { return joinHostPort(s.Host, s.Port) }

// Defaults carries the global fallbacks applied under every agent.
type Defaults struct {
	Model  string      `yaml:"model" json:"model"`
	Budget Budget      `yaml:"budget" json:"budget,omitempty"`
	Retry  RetryConfig `yaml:"retry" json:"retry,omitempty"`
	Policy Policy      `yaml:"policy" json:"policy,omitempty"`
}

// Config is the whole configuration tree.
type Config struct {
	Version       int                 `yaml:"version" json:"version"`
	Defaults      Defaults            `yaml:"defaults" json:"defaults"`
	Providers     map[string]Provider `yaml:"providers" json:"providers"`
	Models        []Model             `yaml:"models" json:"models"`
	Agents        []Agent             `yaml:"agents" json:"agents"`
	Guardrails    []GuardrailDef      `yaml:"guardrails" json:"guardrails,omitempty"`
	Memory        MemoryConfig        `yaml:"memory" json:"memory"`
	Observability Observability       `yaml:"observability" json:"observability"`
	Server        Server              `yaml:"server" json:"server"`
	// Pipelines are declarative flow definitions (YAML → flow.Definition at
	// runtime). This is how a business adds a flow without writing Go.
	Pipelines []Pipeline `yaml:"pipelines" json:"pipelines,omitempty"`
	// MCP declares Model Context Protocol servers whose tools become tools.
	MCP MCPConfig `yaml:"mcp" json:"mcp,omitempty"`
	// Skills declares SKILL.md documents that agents may mount into their prompt.
	Skills []SkillRef `yaml:"skills" json:"skills,omitempty"`
	// Flows is DEPRECATED and always empty. Flow registration happens through
	// Pipelines (declarative) or runtime.BuildOptions.Flows (programmatic).
	// The field is kept so an existing config that sets `flows:` fails loudly
	// in Validate instead of being silently ignored.
	Flows  []string       `yaml:"flows" json:"flows,omitempty"`
	Custom map[string]any `yaml:"custom" json:"custom,omitempty"`

	// Root is the directory the config file lives in; relative paths resolve
	// against it. Not serialised.
	Root string `yaml:"-" json:"-"`

	// rawModelTemperature records which models set temperature explicitly so an
	// intentional 0 is not replaced by the default 0.2.
	rawModelTemperature map[string]bool `yaml:"-" json:"-"`
}

// Model returns the model with the given ID.
func (c *Config) ModelByID(id string) (Model, bool) {
	for _, m := range c.Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// AgentByID returns the agent with the given ID.
func (c *Config) AgentByID(id string) (Agent, bool) {
	for _, a := range c.Agents {
		if a.ID == id {
			return a, true
		}
	}
	return Agent{}, false
}

// GuardrailByID returns the guardrail definition with the given ID.
func (c *Config) GuardrailByID(id string) (GuardrailDef, bool) {
	for _, g := range c.Guardrails {
		if g.ID == id {
			return g, true
		}
	}
	return GuardrailDef{}, false
}

func joinHostPort(host string, port int) string {
	if host == "" {
		host = "127.0.0.1"
	}
	if port == 0 {
		port = 8787
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]:" + itoa(port)
	}
	return host + ":" + itoa(port)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [12]byte
	pos := len(b)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}
