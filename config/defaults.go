package config

import (
	"time"
)

// NewDefaults returns a fully-populated configuration. Every field that a config
// file may omit gets a safe value here, which is why an empty file is valid.
func NewDefaults() Config {
	return Config{
		Version: Version,
		Defaults: Defaults{
			Model:  "fast",
			Budget: DefaultBudget(),
			Retry:  DefaultRetry(),
			Policy: DefaultPolicy(),
		},
		Providers:  map[string]Provider{},
		Models:     []Model{},
		Agents:     []Agent{},
		Guardrails: []GuardrailDef{},
		Memory:     DefaultMemory(),
		Observability: Observability{
			LogLevel:   "info",
			TraceDir:   ".agent-loop/traces",
			RedactKeys: []string{"apiKey", "authorization", "password", "token", "secret", "cookie"},
		},
		Server: Server{Host: "127.0.0.1", Port: 8787, MaxBodyBytes: 1 << 20},
		Custom: map[string]any{},
	}
}

// DefaultBudget is the run envelope applied when nothing is configured.
func DefaultBudget() Budget {
	warn := 0.8
	return Budget{
		MaxTurns:        12,
		MaxToolCalls:    40,
		MaxInputTokens:  400_000,
		MaxOutputTokens: 32_000,
		MaxCostUSD:      2,
		MaxWallClock:    Duration{5 * time.Minute},
		WarnAtRatio:     &warn,
	}
}

// DefaultRetry mirrors core.DefaultRetry without importing it.
func DefaultRetry() RetryConfig {
	j := 0.25
	return RetryConfig{Attempts: 3, Base: Duration{400 * time.Millisecond}, Max: Duration{8 * time.Second}, Jitter: &j}
}

// DefaultPolicy is permissive on visibility but empty on grants.
func DefaultPolicy() Policy {
	return Policy{MaxOutputChars: 8_000, Timeouts: map[string]Duration{}}
}

// DefaultMemory prefers token-budget compaction with on-disk snapshots.
func DefaultMemory() MemoryConfig {
	persist := true
	return MemoryConfig{
		Strategy:           StrategyTokenBudget,
		KeepLastTurns:      8,
		CompactAfterTokens: 24_000,
		ReserveForOutput:   2_000,
		Persist:            &persist,
		Dir:                ".agent-loop/runs",
		LongTerm: LongTermConfig{
			Enabled:    false,
			Dir:        ".agent-loop/memory",
			MaxEntries: 500,
		},
	}
}

// ---------------------------------------------------------------------------
// Resolution: defaults < global defaults < agent overrides
// ---------------------------------------------------------------------------

// ResolveBudget layers non-zero values so a partially-specified config never
// wipes out a default with 0 (the classic map-merge bug).
func ResolveBudget(layers ...Budget) Budget {
	out := DefaultBudget()
	for _, l := range layers {
		if l.MaxTurns > 0 {
			out.MaxTurns = l.MaxTurns
		}
		if l.MaxToolCalls > 0 {
			out.MaxToolCalls = l.MaxToolCalls
		}
		if l.MaxInputTokens > 0 {
			out.MaxInputTokens = l.MaxInputTokens
		}
		if l.MaxOutputTokens > 0 {
			out.MaxOutputTokens = l.MaxOutputTokens
		}
		if l.MaxCostUSD > 0 {
			out.MaxCostUSD = l.MaxCostUSD
		}
		if l.MaxWallClock.Duration > 0 {
			out.MaxWallClock = l.MaxWallClock
		}
		if l.WarnAtRatio != nil {
			out.WarnAtRatio = l.WarnAtRatio
		}
	}
	return out
}

// ResolveRetry layers retry settings.
func ResolveRetry(layers ...RetryConfig) RetryConfig {
	out := DefaultRetry()
	for _, l := range layers {
		if l.Attempts > 0 {
			out.Attempts = l.Attempts
		}
		if l.Base.Duration > 0 {
			out.Base = l.Base
		}
		if l.Max.Duration > 0 {
			out.Max = l.Max
		}
		if l.Jitter != nil {
			out.Jitter = l.Jitter
		}
	}
	return out
}

// ResolvePolicy merges policy layers. Slices and maps in later layers replace
// earlier ones when non-nil; an explicitly empty slice clears the allowlist and
// therefore means "no restrictions".
func ResolvePolicy(layers ...Policy) Policy {
	out := DefaultPolicy()
	for _, l := range layers {
		if l.Allow != nil {
			out.Allow = l.Allow
		}
		if l.Deny != nil {
			out.Deny = l.Deny
		}
		if l.RequireApproval != nil {
			out.RequireApproval = l.RequireApproval
		}
		if l.Timeouts != nil {
			out.Timeouts = l.Timeouts
		}
		if l.MaxOutputChars > 0 {
			out.MaxOutputChars = l.MaxOutputChars
		}
	}
	if out.Timeouts == nil {
		out.Timeouts = map[string]Duration{}
	}
	return out
}
