package config

import (
	"os"
	"regexp"
	"strings"

	"github.com/corningma/agent-loop/core"
)

var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// InterpolateEnv expands ${VAR} and ${VAR:-fallback}. A missing variable with no
// fallback is a hard error: silently substituting "" produces auth failures that
// are hard to trace back to configuration.
func InterpolateEnv(input string, lookup func(string) (string, bool), source string) (string, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	var firstErr error

	out := envPattern.ReplaceAllStringFunc(input, func(match string) string {
		if firstErr != nil {
			return match
		}
		groups := envPattern.FindStringSubmatch(match)
		name := groups[1]
		fallback := groups[2]
		hasFallback := strings.Contains(match, ":-")

		if v, ok := lookup(name); ok && v != "" {
			return v
		}
		if hasFallback {
			return fallback
		}
		firstErr = core.NewError(core.CodeConfigInvalid,
			"missing environment variable %q referenced by %s", name, source).
			WithDetails(map[string]any{"variable": name, "source": source})
		return match
	})
	if firstErr != nil {
		return "", firstErr
	}
	return out, nil
}

// ResolveAPIKey fills APIKey from APIKeyEnv. A missing variable leaves APIKey
// empty so the provider returns a clear 401 instead of failing at boot.
func ResolveAPIKey(p Provider, lookup func(string) (string, bool)) Provider {
	if p.APIKey != "" || p.APIKeyEnv == "" {
		return p
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if v, ok := lookup(p.APIKeyEnv); ok {
		p.APIKey = v
	}
	return p
}
