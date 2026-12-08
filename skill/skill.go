// Package skill loads SKILL.md documents and renders them into a system prompt.
//
// A skill is documentation for the model, not a capability: it changes *how* an
// agent reasons, not what it can call. That is why skills are injected into the
// prompt while MCP servers are registered as tools — conflating the two leads to
// "skills" that secretly execute code, which is a trust problem.
package skill

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/enterprise/agentloop/core"
)

// Skill is one loaded SKILL.md.
type Skill struct {
	// Name is the identifier used in agent.skills.
	Name string
	// Path is where it was loaded from (for error messages and tracing).
	Path string
	// Description comes from the YAML frontmatter when present.
	Description string
	// Body is the markdown after the frontmatter.
	Body string
}

// Load reads one SKILL.md file.
func Load(name, path string) (*Skill, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "read skill %q", path)
	}
	front, body := splitFrontmatter(string(raw))
	desc := ""
	if n, ok := front["name"]; ok && name == "" {
		name = n
	}
	if d, ok := front["description"]; ok {
		desc = d
	}
	if name == "" {
		return nil, core.NewError(core.CodeConfigInvalid,
			"skill %s has no name and none was configured", path)
	}
	if strings.TrimSpace(body) == "" {
		return nil, core.NewError(core.CodeConfigInvalid,
			"skill %s has an empty body", path)
	}
	return &Skill{Name: name, Path: path, Description: desc, Body: strings.TrimSpace(body)}, nil
}

// LoadDir loads every */SKILL.md under dir, skipping dot-directories.
func LoadDir(dir string) ([]*Skill, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "read skill dir %q", dir)
	}
	var out []*Skill
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, e.Name(), "SKILL.md")
		if _, statErr := os.Stat(path); statErr != nil {
			continue // not a skill directory
		}
		s, loadErr := Load(e.Name(), path)
		if loadErr != nil {
			return nil, loadErr
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// splitFrontmatter separates a leading YAML frontmatter block from the body.
//
// Only flat "key: value" pairs are parsed. Skills in this repo use frontmatter
// for name/description/intent; pulling in a YAML dependency for nested metadata
// would be overkill, and multi-line values are kept as-is rather than folded.
func splitFrontmatter(src string) (map[string]string, string) {
	front := map[string]string{}
	trimmed := strings.TrimLeft(src, "\r\n")
	if !strings.HasPrefix(trimmed, "---") {
		return front, src
	}
	rest := trimmed[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return front, src
	}
	block := rest[:end]
	body := rest[end+4:]

	var lastKey string
	for _, line := range strings.Split(block, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		// Continuation of a previous key (indented or starting with '>').
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if lastKey != "" {
				front[lastKey] = strings.TrimSpace(front[lastKey] + " " + strings.TrimSpace(line))
			}
			continue
		}
		i := strings.Index(line, ":")
		if i < 0 {
			continue
		}
		key := strings.TrimSpace(line[:i])
		val := strings.TrimSpace(line[i+1:])
		val = strings.TrimPrefix(val, ">")
		val = strings.TrimPrefix(val, "|")
		front[key] = strings.TrimSpace(val)
		lastKey = key
	}
	return front, body
}

// Render composes the prompt section for a set of skills.
//
// Skills are wrapped in an explicit block so the model can tell instruction text
// apart from the agent's own system prompt, and so the block can be filtered out
// of traces without guesswork.
func Render(skills []*Skill) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<skills>\n")
	for i, s := range skills {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "## Skill: %s\n", s.Name)
		if s.Description != "" {
			fmt.Fprintf(&b, "_%s_\n\n", s.Description)
		}
		b.WriteString(s.Body)
		b.WriteString("\n")
	}
	b.WriteString("</skills>\n")
	return b.String()
}
