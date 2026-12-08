package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/corningma/agent-loop/core"
	"gopkg.in/yaml.v3"
)

// LoadOptions controls Load.
type LoadOptions struct {
	// Path is a config file or a directory containing agent-loop.{yaml,yml,json}.
	Path string
	// Extends lists files merged in order over the base (later wins).
	Extends []string
	// Env substitutes ${VAR}. Defaults to os.LookupEnv.
	Env func(string) (string, bool)
	// ApplyEnvOverrides honours AGENT_LOOP_* variables.
	ApplyEnvOverrides bool
	// ResolvePromptFiles inlines systemPromptFile contents.
	ResolvePromptFiles bool
	// Overrides is a programmatic patch applied after files and before env.
	// Useful for tests and for eval suites that pin a mock provider.
	Overrides map[string]any
}

var defaultFileNames = []string{"agent-loop.yaml", "agent-loop.yml", "agent-loop.json"}

// ResolvePath finds the config file for a path (file or directory).
func ResolvePath(input string) (string, error) {
	if input == "" {
		for _, name := range defaultFileNames {
			if info, err := os.Stat(name); err == nil && !info.IsDir() {
				return filepath.Abs(name)
			}
		}
		return "", nil
	}
	abs, err := filepath.Abs(input)
	if err != nil {
		return "", core.Wrap(core.CodeConfigInvalid, err, "resolve config path %q", input)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", core.Wrap(core.CodeConfigInvalid, err, "config path does not exist: %s", abs)
	}
	if !info.IsDir() {
		return abs, nil
	}
	for _, name := range defaultFileNames {
		candidate := filepath.Join(abs, name)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate, nil
		}
	}
	return "", core.NewError(core.CodeConfigInvalid,
		"no config file found in directory %s (expected one of %s)", abs, strings.Join(defaultFileNames, ", "))
}

// Load reads, merges, interpolates, defaults and validates configuration.
//
// Precedence (low to high): struct defaults < file < extends < env overrides.
func Load(opts LoadOptions) (*Config, error) {
	if opts.Env == nil {
		opts.Env = os.LookupEnv
	}
	base, err := ResolvePath(opts.Path)
	if err != nil {
		return nil, err
	}

	files := make([]string, 0, len(opts.Extends)+1)
	if base != "" {
		files = append(files, base)
	}
	for _, extra := range opts.Extends {
		resolved, err := ResolvePath(extra)
		if err != nil {
			return nil, err
		}
		if resolved != "" {
			files = append(files, resolved)
		}
	}

	// Accumulate raw maps so merging can be field-wise (a later file that sets
	// only memory.dir must not wipe the rest of memory).
	merged := map[string]any{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, core.Wrap(core.CodeConfigInvalid, err, "read config %s", file)
		}
		interpolated, err := InterpolateEnv(string(raw), opts.Env, file)
		if err != nil {
			return nil, err
		}
		parsed, err := parseDocument(interpolated, file)
		if err != nil {
			return nil, err
		}
		merged = MergeMaps(merged, parsed)
	}
	if opts.Overrides != nil {
		merged = MergeMaps(merged, opts.Overrides)
	}
	if opts.ApplyEnvOverrides {
		merged = MergeMaps(merged, envOverrides(opts.Env))
	}

	explicitTemps := collectExplicitTemperatures(merged)

	cfg, err := decode(merged)
	if err != nil {
		return nil, err
	}
	cfg.rawModelTemperature = explicitTemps
	if base != "" {
		cfg.Root = filepath.Dir(base)
	} else {
		cfg.Root, _ = os.Getwd()
	}

	// API keys come from the environment, never from the file.
	for id, p := range cfg.Providers {
		cfg.Providers[id] = ResolveAPIKey(p, opts.Env)
	}

	if opts.ResolvePromptFiles {
		if err := inlinePromptFiles(cfg); err != nil {
			return nil, err
		}
	}
	if err := Validate(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadFile is a convenience wrapper with every option at its default.
func LoadFile(path string) (*Config, error) {
	return Load(LoadOptions{Path: path, ApplyEnvOverrides: true, ResolvePromptFiles: true})
}

func parseDocument(raw, file string) (map[string]any, error) {
	out := map[string]any{}
	ext := strings.ToLower(filepath.Ext(file))
	decode := func(data []byte) error { return json.Unmarshal(data, &out) }

	switch ext {
	case ".json":
		if err := decode([]byte(raw)); err != nil {
			return nil, core.Wrap(core.CodeConfigInvalid, err, "parse JSON config %s", file)
		}
		return out, nil
	case ".yaml", ".yml":
		if err := yaml.Unmarshal([]byte(raw), &out); err != nil {
			return nil, core.Wrap(core.CodeConfigInvalid, err, "parse YAML config %s", file)
		}
		return out, nil
	}
	// Unknown extension: try JSON then YAML.
	if err := decode([]byte(raw)); err == nil {
		return out, nil
	}
	if err := yaml.Unmarshal([]byte(raw), &out); err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "parse config %s", file)
	}
	return out, nil
}

// MergeMaps deep-merges patch over base. Arrays are replaced, except arrays of
// objects carrying an "id", which merge element-wise by id.
func MergeMaps(base, patch map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		if existing, ok := out[k]; ok {
			out[k] = mergeValue(existing, v)
			continue
		}
		out[k] = v
	}
	return out
}

func mergeValue(base, patch any) any {
	baseMap, baseIsMap := base.(map[string]any)
	patchMap, patchIsMap := patch.(map[string]any)
	if baseIsMap && patchIsMap {
		return MergeMaps(baseMap, patchMap)
	}

	baseList, baseIsList := base.([]any)
	patchList, patchIsList := patch.([]any)
	if baseIsList && patchIsList {
		return mergeSlices(baseList, patchList)
	}
	return patch
}

// mergeSlices merges element-wise when every patch element has an "id";
// otherwise the patch replaces the slice wholesale.
func mergeSlices(base, patch []any) []any {
	if len(patch) == 0 {
		return patch
	}
	for _, item := range patch {
		m, ok := item.(map[string]any)
		if !ok {
			return patch
		}
		if _, hasID := m["id"]; !hasID {
			return patch
		}
	}

	out := append([]any{}, base...)
	index := map[string]int{}
	for i, item := range out {
		if m, ok := item.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				index[id] = i
			}
		}
	}
	for _, item := range patch {
		m := item.(map[string]any)
		id := m["id"].(string)
		if i, ok := index[id]; ok {
			if merged, ok := mergeValue(out[i], m).(map[string]any); ok {
				out[i] = merged
				continue
			}
		}
		index[id] = len(out)
		out = append(out, m)
	}
	return out
}

func decode(raw map[string]any) (*Config, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "normalise config")
	}
	cfg := NewDefaults()

	// Decode into the defaults so unspecified fields keep their default value.
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "invalid configuration: %s", friendlyDecodeError(err))
	}
	if cfg.Version == 0 {
		cfg.Version = Version
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]Provider{}
	}
	if cfg.Custom == nil {
		cfg.Custom = map[string]any{}
	}
	applyModelDefaults(&cfg)
	for id, p := range cfg.Providers {
		if p.Kind == "" {
			p.Kind = ProviderOpenAI
			cfg.Providers[id] = p
		}
		if p.Timeout.Duration == 0 {
			p.Timeout = Duration{2 * time.Minute}
			cfg.Providers[id] = p
		}
	}
	return &cfg, nil
}

// collectExplicitTemperatures records which models set temperature explicitly.
func collectExplicitTemperatures(raw map[string]any) map[string]bool {
	out := map[string]bool{}
	list, ok := raw["models"].([]any)
	if !ok {
		return out
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		if id == "" {
			continue
		}
		if _, set := m["temperature"]; set {
			out[id] = true
		}
	}
	return out
}

// applyModelDefaults fills scalar defaults that struct decoding cannot express,
// because decoding over a zero-valued slice element leaves them at zero.
func applyModelDefaults(cfg *Config) {
	for i := range cfg.Models {
		m := &cfg.Models[i]
		if m.ContextWindow == 0 {
			m.ContextWindow = 128_000
		}
		if m.MaxOutputTokens == 0 {
			m.MaxOutputTokens = 4_096
		}
		if m.Temperature == 0 && !hasExplicitTemperature(cfg, m.ID) {
			m.Temperature = 0.2
		}
	}
}

// hasExplicitTemperature reports whether the raw file set a temperature for the
// model, so an explicit 0 (deterministic sampling) is not overwritten by 0.2.
func hasExplicitTemperature(cfg *Config, modelID string) bool {
	if cfg.rawModelTemperature == nil {
		return false
	}
	return cfg.rawModelTemperature[modelID]
}

// friendlyDecodeError turns a Go JSON type error into an actionable message.
func friendlyDecodeError(err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		field := typeErr.Field
		if field == "" {
			field = "<root>"
		}
		return fmt.Sprintf("%s: expected %s, received %s", field, typeErr.Type, typeErr.Value)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return fmt.Sprintf("syntax error at offset %d: %v", syntaxErr.Offset, syntaxErr)
	}
	msg := err.Error()
	if strings.Contains(msg, "unknown field") {
		return msg + " (check for typos — unknown fields are rejected on purpose)"
	}
	return msg
}

func inlinePromptFiles(cfg *Config) error {
	for i := range cfg.Agents {
		a := &cfg.Agents[i]
		if a.SystemPromptFile == "" {
			continue
		}
		path := a.SystemPromptFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(cfg.Root, path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return core.Wrap(core.CodeConfigInvalid, err,
				"systemPromptFile not found for agent %q: %s", a.ID, path)
		}
		a.SystemPrompt = string(data)
	}
	return nil
}

// envOverrides maps AGENT_LOOP_* variables onto config paths.
func envOverrides(lookup func(string) (string, bool)) map[string]any {
	out := map[string]any{}
	get := func(key string) string {
		v, _ := lookup(key)
		return strings.TrimSpace(v)
	}

	if v := get("AGENT_LOOP_MODEL"); v != "" {
		collect(out, "defaults")["model"] = v
	}
	if v := get("AGENT_LOOP_LOG_LEVEL"); v != "" {
		collect(out, "observability")["logLevel"] = v
	}
	if v := get("AGENT_LOOP_SERVER_PORT"); v != "" {
		if n, err := parseInt(v); err == nil {
			collect(out, "server")["port"] = n
		}
	}
	if v := get("AGENT_LOOP_SERVER_HOST"); v != "" {
		collect(out, "server")["host"] = v
	}
	if v := get("AGENT_LOOP_API_KEY"); v != "" {
		collect(out, "server")["apiKey"] = v
	}
	if v := get("AGENT_LOOP_MAX_TURNS"); v != "" {
		if n, err := parseInt(v); err == nil {
			budget := collect(collect(out, "defaults"), "budget")
			budget["maxTurns"] = n
		}
	}
	if v := get("AGENT_LOOP_MAX_COST_USD"); v != "" {
		if f, err := parseFloat(v); err == nil {
			budget := collect(collect(out, "defaults"), "budget")
			budget["maxCostUsd"] = f
		}
	}
	if v := get("AGENT_LOOP_PROVIDER_API_KEY"); v != "" {
		providers := collect(out, "providers")
		providers["default"] = map[string]any{"kind": "openai", "apiKey": v}
	}
	return out
}

func collect(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[k] = next
		}
		cur = next
	}
	return cur
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func parseFloat(s string) (float64, error) {
	var f float64
	_, err := fmt.Sscanf(s, "%g", &f)
	return f, err
}

// sortedKeys is a small helper for deterministic error messages.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
