// Package runtime wires configuration into a runnable loop and provides the
// observability plumbing (JSONL tracing).
package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/corningma/agent-loop/core"
)

// Tracer writes one JSONL file per run: <dir>/<runId>.jsonl.
//
// Append-only, one event per line: trivially ingestable by Loki/jq/Athena.
type Tracer struct {
	mu     sync.Mutex
	dir    string
	redact []string
	files  map[string]*os.File
	tee    bool
}

// NewTracer creates the directory and returns the tracer.
func NewTracer(dir string, redactKeys []string, tee bool) (*Tracer, error) {
	if dir == "" {
		dir = ".agent-loop/traces"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "create trace dir %s", dir)
	}
	return &Tracer{dir: dir, redact: redactKeys, files: map[string]*os.File{}, tee: tee}, nil
}

// Listener is the event bus callback.
func (t *Tracer) Listener(ev core.Event) {
	payload := redactValue(ev, t.redact)
	line, err := json.Marshal(payload)
	if err != nil {
		return
	}

	if t.tee {
		os.Stdout.Write(append(line, '\n'))
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	f, ok := t.files[ev.RunID]
	if !ok {
		name := sanitise(ev.RunID) + ".jsonl"
		opened, openErr := os.OpenFile(filepath.Join(t.dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if openErr != nil {
			return
		}
		t.files[ev.RunID] = opened
		f = opened
	}
	f.Write(append(line, '\n'))

	if ev.Type == core.EventRunFinish || ev.Type == core.EventRunError {
		f.Close()
		delete(t.files, ev.RunID)
	}
}

// Close flushes and closes every open trace file.
func (t *Tracer) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var firstErr error
	for id, f := range t.files {
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(t.files, id)
	}
	return firstErr
}

func sanitise(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	return b.String()
}

// redactValue deep-copies a payload with secret-looking keys masked.
func redactValue(v any, keys []string) any {
	if len(keys) == 0 {
		return v
	}
	lowered := make([]string, len(keys))
	for i, k := range keys {
		lowered[i] = strings.ToLower(k)
	}
	return redactWalk(v, lowered, map[uintptr]struct{}{})
}

func redactWalk(v any, keys []string, seen map[uintptr]struct{}) any {
	switch node := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(node))
		for k, item := range node {
			if isRedacted(k, keys) {
				out[k] = "[redacted]"
				continue
			}
			out[k] = redactWalk(item, keys, seen)
		}
		return out
	case []any:
		out := make([]any, len(node))
		for i, item := range node {
			out[i] = redactWalk(item, keys, seen)
		}
		return out
	case core.Event:
		data := redactWalk(node.Data, keys, seen)
		if m, ok := data.(map[string]any); ok {
			node.Data = m
		}
		return node
	default:
		return v
	}
}

func isRedacted(key string, keys []string) bool {
	lower := strings.ToLower(key)
	for _, k := range keys {
		if lower == k {
			return true
		}
	}
	return false
}

// RedactDeep is the exported helper for places that need the same masking
// outside the tracer (HTTP payloads, logs).
func RedactDeep(v any, keys []string) any { return redactValue(v, keys) }
