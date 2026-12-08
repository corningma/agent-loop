package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

const minimalYAML = `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: fast
    model: mock-1
    provider: mock
agents:
  - id: assistant
    model: fast
    systemPrompt: hi
`

func TestLoadMinimalConfigAppliesDefaults(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agent-loop.yaml", minimalYAML)

	cfg, err := Load(LoadOptions{Path: dir})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Agents) != 1 {
		t.Fatalf("want 1 agent, got %d", len(cfg.Agents))
	}
	if cfg.Defaults.Model != "fast" {
		t.Errorf("defaults.model = %q", cfg.Defaults.Model)
	}
	if cfg.Memory.Strategy != StrategyTokenBudget {
		t.Errorf("memory.strategy = %q", cfg.Memory.Strategy)
	}
	if cfg.Server.Port != 8787 {
		t.Errorf("server.port = %d", cfg.Server.Port)
	}
	if cfg.Models[0].MaxOutputTokens != 4096 {
		t.Errorf("maxOutputTokens default not applied: %d", cfg.Models[0].MaxOutputTokens)
	}
	if b := ResolveBudget(cfg.Defaults.Budget, cfg.Agents[0].Budget); b.MaxTurns != 12 {
		t.Errorf("resolved maxTurns = %d, want 12", b.MaxTurns)
	}
}

func TestInterpolateEnv(t *testing.T) {
	env := func(k string) (string, bool) {
		if k == "TOKEN" {
			return "secret123", true
		}
		return "", false
	}

	got, err := InterpolateEnv("a=${TOKEN}", env, "test")
	if err != nil || got != "a=secret123" {
		t.Fatalf("got %q err %v", got, err)
	}

	got, err = InterpolateEnv("b=${MISSING:-dflt}", env, "test")
	if err != nil || got != "b=dflt" {
		t.Fatalf("fallback failed: %q %v", got, err)
	}

	if _, err := InterpolateEnv("c=${MISSING}", env, "test"); err == nil {
		t.Fatal("expected an error for a missing variable without fallback")
	}
}

func TestDurationParsing(t *testing.T) {
	var d Duration
	if err := d.UnmarshalYAML(mustNode(t, "30s")); err != nil {
		t.Fatalf("unmarshal 30s: %v", err)
	}
	if d.Duration != 30*time.Second {
		t.Errorf("got %v", d.Duration)
	}

	if err := d.UnmarshalYAML(mustNode(t, "1h30m")); err != nil {
		t.Fatalf("unmarshal 1h30m: %v", err)
	}
	if d.Duration != 90*time.Minute {
		t.Errorf("got %v", d.Duration)
	}
}

func TestRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agent-loop.yaml", strings.Replace(minimalYAML,
		"systemPrompt: hi", "systemPrompt: hi\n    bogusField: 1", 1))

	if _, err := Load(LoadOptions{Path: dir}); err == nil {
		t.Fatal("expected unknown-field rejection")
	}
}

func TestRejectsUnknownProviderReference(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agent-loop.yaml", `
version: 1
providers: {}
models:
  - id: m
    model: x
    provider: nope
agents:
  - id: a
    model: m
`)
	_, err := Load(LoadOptions{Path: dir})
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("got %v", err)
	}
}

func TestRejectsUnknownDefaultModel(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agent-loop.yaml", minimalYAML+`
defaults:
  model: missing
`)
	_, err := Load(LoadOptions{Path: dir})
	if err == nil || !strings.Contains(err.Error(), "defaults.model") {
		t.Fatalf("got %v", err)
	}
}

func TestMergesExtendsByID(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "base.yaml", minimalYAML)
	writeFile(t, dir, "override.yaml", `
observability:
  logLevel: debug
agents:
  - id: assistant
    model: fast
    systemPrompt: patched
    temperature: 0.9
`)

	cfg, err := Load(LoadOptions{
		Path:    filepath.Join(dir, "base.yaml"),
		Extends: []string{filepath.Join(dir, "override.yaml")},
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Observability.LogLevel != "debug" {
		t.Errorf("logLevel = %q", cfg.Observability.LogLevel)
	}
	if cfg.Agents[0].SystemPrompt != "patched" {
		t.Errorf("systemPrompt = %q", cfg.Agents[0].SystemPrompt)
	}
	if cfg.Agents[0].Temperature == nil || *cfg.Agents[0].Temperature != 0.9 {
		t.Errorf("temperature override lost")
	}
}

func TestInlinesSystemPromptFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "prompt.md", "You are terse.")
	writeFile(t, dir, "agent-loop.yaml", strings.Replace(minimalYAML,
		"systemPrompt: hi", "systemPromptFile: prompt.md", 1))

	cfg, err := Load(LoadOptions{Path: dir, ResolvePromptFiles: true})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Agents[0].SystemPrompt != "You are terse." {
		t.Errorf("prompt not inlined: %q", cfg.Agents[0].SystemPrompt)
	}
}

func TestEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agent-loop.yaml", minimalYAML)

	cfg, err := Load(LoadOptions{
		Path:              dir,
		ApplyEnvOverrides: true,
		Env: func(k string) (string, bool) {
			switch k {
			case "AGENT_LOOP_LOG_LEVEL":
				return "error", true
			case "AGENT_LOOP_MAX_TURNS":
				return "3", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Observability.LogLevel != "error" {
		t.Errorf("logLevel = %q", cfg.Observability.LogLevel)
	}
	if cfg.Defaults.Budget.MaxTurns != 3 {
		t.Errorf("maxTurns = %d", cfg.Defaults.Budget.MaxTurns)
	}
}

func TestRejectsBlockingPostToolGuardrail(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agent-loop.yaml", minimalYAML+`
guardrails:
  - id: g
    kind: pii
    stage: postTool
    action: block
`)
	_, err := Load(LoadOptions{Path: dir})
	if err == nil || !strings.Contains(err.Error(), "postTool") {
		t.Fatalf("got %v", err)
	}
}

func TestBudgetLayeringIgnoresZeroValues(t *testing.T) {
	// A partial agent budget must not zero the global/default limits.
	warn := 0.9
	got := ResolveBudget(Budget{MaxTurns: 10, MaxCostUSD: 1}, Budget{MaxCostUSD: 0.25, WarnAtRatio: &warn})
	if got.MaxTurns != 10 {
		t.Errorf("maxTurns = %d, want 10 (zero must not override)", got.MaxTurns)
	}
	if got.MaxCostUSD != 0.25 {
		t.Errorf("maxCostUsd = %v", got.MaxCostUSD)
	}
	if got.MaxInputTokens != 400_000 {
		t.Errorf("default maxInputTokens lost: %d", got.MaxInputTokens)
	}
}
