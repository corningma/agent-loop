package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSkill(t *testing.T, dir, name, body string) string {
	t.Helper()
	sub := filepath.Join(dir, name)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sub, "SKILL.md")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadParsesFrontmatter: the frontmatter carries name/description, and the
// body must survive byte-for-byte after it.
func TestLoadParsesFrontmatter(t *testing.T) {
	dir := t.TempDir()
	path := writeSkill(t, dir, "analyst", `---
name: analyst
description: requirement analysis method
intent: 需求分析
---

# Meth   od

1. Clarify the goal.
2. List constraints.
`)
	s, err := Load("", path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s.Name != "analyst" {
		t.Fatalf("name = %q", s.Name)
	}
	if s.Description != "requirement analysis method" {
		t.Fatalf("description = %q", s.Description)
	}
	if !strings.Contains(s.Body, "Clarify the goal") {
		t.Fatalf("body lost: %q", s.Body)
	}
	if strings.Contains(s.Body, "intent:") {
		t.Fatalf("frontmatter leaked into body: %q", s.Body)
	}
}

// TestLoadWithoutFrontmatter: a plain markdown file is valid, name comes from
// config instead.
func TestLoadWithoutFrontmatter(t *testing.T) {
	dir := t.TempDir()
	path := writeSkill(t, dir, "plain", "# Just markdown\n\nDo the thing.\n")
	s, err := Load("plain-skill", path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s.Name != "plain-skill" {
		t.Fatalf("name = %q", s.Name)
	}
	if !strings.Contains(s.Body, "Do the thing") {
		t.Fatalf("body = %q", s.Body)
	}
}

// TestEmptyBodyIsRejected: a skill with no instructions silently does nothing,
// which is worse than failing at boot.
func TestEmptyBodyIsRejected(t *testing.T) {
	dir := t.TempDir()
	path := writeSkill(t, dir, "empty", "---\nname: empty\n---\n\n  \n")
	if _, err := Load("", path); err == nil {
		t.Fatal("expected an error for an empty body")
	}
}

// TestLoadDirCollectsSkills: a directory of skills loads in name order and skips
// dot-directories.
func TestLoadDirCollectsSkills(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "b-skill", "# b\n")
	writeSkill(t, dir, "a-skill", "# a\n")
	if err := os.MkdirAll(filepath.Join(dir, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden", "SKILL.md"), []byte("# h\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	skills, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if len(skills) != 2 {
		t.Fatalf("loaded %d skills, want 2 (dot-dir skipped)", len(skills))
	}
	if skills[0].Name != "a-skill" || skills[1].Name != "b-skill" {
		t.Fatalf("not sorted by name: %s, %s", skills[0].Name, skills[1].Name)
	}
}

// TestRenderWrapsInBlock: the model needs an unambiguous boundary between its
// own system prompt and mounted skill text.
func TestRenderWrapsInBlock(t *testing.T) {
	out := Render([]*Skill{
		{Name: "one", Description: "first", Body: "# One\nbody one"},
		{Name: "two", Body: "body two"},
	})
	for _, want := range []string{"<skills>", "</skills>", "## Skill: one", "_first_", "body one", "## Skill: two"} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}
}

// TestRenderEmptyIsEmpty: no skills means no block, not an empty wrapper that
// would confuse the model.
func TestRenderEmptyIsEmpty(t *testing.T) {
	if got := Render(nil); got != "" {
		t.Fatalf("Render(nil) = %q, want empty", got)
	}
}

// TestFrontmatterFoldedValue: a "key: >" block value folds into one line.
func TestFrontmatterFoldedValue(t *testing.T) {
	front, _ := splitFrontmatter(`---
name: x
description: >
  first part
  second part
---
body`)
	if !strings.Contains(front["description"], "first part") || !strings.Contains(front["description"], "second part") {
		t.Fatalf("folded value lost: %q", front["description"])
	}
	if strings.Contains(front["description"], "\n") {
		t.Fatalf("value should be folded to one line: %q", front["description"])
	}
}
