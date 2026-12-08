package server

import (
	"context"
	"strings"
	"testing"

	"github.com/corningma/agent-loop/flow"
)

// ---------------------------------------------------------------------------
// chooserFromInput is the bridge that lets an HTTP caller drive choose nodes.
//
// These cases pin the behaviours an operator relies on: answers are consumed in
// order, running out is not a failure, and a refusal can be expressed so the
// error path is testable through the same interface.
// ---------------------------------------------------------------------------

func TestChooserFromInputAnswersInOrder(t *testing.T) {
	choose := chooserFromInput(map[string]any{
		"__choices": []any{"train", "hotel-a"},
	}, nil)
	if choose == nil {
		t.Fatal("chooser not built from __choices")
	}

	opts := []flow.Choice{{Value: "bus"}, {Value: "train"}}
	first, err := choose(context.Background(), "q1", opts)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if first != "train" {
		t.Fatalf("first = %q, want train", first)
	}

	second, err := choose(context.Background(), "q2", []flow.Choice{{Value: "hotel-a"}})
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second != "hotel-a" {
		t.Fatalf("second = %q, want hotel-a", second)
	}
}

func TestChooserAcceptsCommaSeparatedString(t *testing.T) {
	// A browser that sends one text field should not have to build an array.
	choose := chooserFromInput(map[string]any{"__choices": "train, hotel-b"}, nil)
	if choose == nil {
		t.Fatal("chooser not built")
	}
	got, err := choose(context.Background(), "q", []flow.Choice{{Value: "train"}, {Value: "hotel-b"}})
	if err != nil {
		t.Fatalf("choose: %v", err)
	}
	if got != "train" {
		t.Fatalf("got %q, want train", got)
	}
	got2, _ := choose(context.Background(), "q", []flow.Choice{{Value: "hotel-b"}})
	if got2 != "hotel-b" {
		t.Fatalf("got %q, want hotel-b", got2)
	}
}

// TestChooserExhaustedTakesFirstOption: a headless run must complete rather than
// hang or fail when the caller queued fewer answers than there are choose nodes.
func TestChooserExhaustedTakesFirstOption(t *testing.T) {
	choose := chooserFromInput(map[string]any{"__choices": []any{"train"}}, nil)
	opts := []flow.Choice{{Value: "only"}, {Value: "other"}}

	if _, err := choose(context.Background(), "q", opts); err != nil {
		t.Fatalf("first: %v", err)
	}
	got, err := choose(context.Background(), "q", opts)
	if err != nil {
		t.Fatalf("exhausted: %v", err)
	}
	if got != "only" {
		t.Fatalf("got %q, want the first option", got)
	}
}

// TestChooserBangPrefixRefuses makes the cancellation path reachable from the
// same queue, so a test can assert the flow reports a refusal.
func TestChooserBangPrefixRefuses(t *testing.T) {
	choose := chooserFromInput(map[string]any{"__choices": []any{"!operator cancelled"}}, nil)
	_, err := choose(context.Background(), "q", []flow.Choice{{Value: "x"}})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	if !strings.Contains(err.Error(), "operator cancelled") {
		t.Fatalf("reason lost: %v", err)
	}
}

// TestChooserFailsOnEmptyOptions: a choose node with no candidates is a config
// bug; the chooser must say so instead of returning an empty answer.
func TestChooserFailsOnEmptyOptions(t *testing.T) {
	choose := chooserFromInput(map[string]any{"__choices": []any{"x"}}, nil)
	if _, err := choose(context.Background(), "q", nil); err == nil {
		t.Fatal("expected an error for an empty option list")
	}
}

// TestNoChoicesKeyMeansNoChooser keeps a missing queue visible: the flow then
// behaves as it would without an HTTP bridge (fail if it needs a chooser).
func TestNoChoicesKeyMeansNoChooser(t *testing.T) {
	for _, input := range []map[string]any{{}, {"__choices": []any{}}, {"__choices": ""}} {
		if got := chooserFromInput(input, nil); got != nil {
			t.Fatalf("input %v should yield no chooser", input)
		}
	}
}
