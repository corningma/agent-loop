package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func mustNode(t *testing.T, value string) *yaml.Node {
	t.Helper()
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(value), &node); err != nil {
		t.Fatalf("parse node: %v", err)
	}
	return node.Content[0]
}
