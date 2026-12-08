package memory_test

import (
	"strings"
	"testing"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/memory"
	"github.com/enterprise/agentloop/model"
)

func history(turns int) []model.Message {
	var out []model.Message
	for i := 0; i < turns; i++ {
		out = append(out,
			model.Message{Role: model.RoleUser, Content: strings.Repeat("q", 40)},
			model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "c1", Name: "echo"}}},
			model.Message{Role: model.RoleTool, ToolCallID: "c1", Name: "echo", Content: "result"},
		)
	}
	return out
}

func TestSegmentsKeepToolCallsWithResults(t *testing.T) {
	segments := memory.ToSegments(history(1))
	if len(segments) != 1 {
		t.Fatalf("segments = %d", len(segments))
	}
	roles := []string{}
	for _, m := range segments[0].Messages {
		roles = append(roles, string(m.Role))
	}
	want := "user,assistant,tool"
	if strings.Join(roles, ",") != want {
		t.Errorf("roles = %s, want %s", strings.Join(roles, ","), want)
	}
}

func TestSegmentsStartAtEachUserMessage(t *testing.T) {
	if got := len(memory.ToSegments(history(3))); got != 3 {
		t.Errorf("segments = %d, want 3", got)
	}
}

func TestCompactionDropsWholeSegmentsOnly(t *testing.T) {
	messages := append([]model.Message{{Role: model.RoleSystem, Content: "sys"}}, history(6)...)
	result, err := memory.Compact(messages, memory.CompactOptions{
		Strategy: config.StrategyTokenBudget, KeepLastTurns: 2, MaxTokens: 120,
	})
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if result.Messages[0].Role != model.RoleSystem {
		t.Error("system prompt must be preserved first")
	}
	if result.DroppedSegments == 0 {
		t.Fatal("expected segments to be dropped")
	}
	// The verbatim window must never start with an orphaned tool message.
	for _, m := range result.Messages {
		if m.Role == model.RoleSystem {
			continue
		}
		if m.Role == model.RoleTool {
			t.Errorf("history starts with an orphan tool message")
		}
		break
	}
}

func TestSummaryStrategyUsesSummariser(t *testing.T) {
	result, err := memory.Compact(history(6), memory.CompactOptions{
		Strategy:      config.StrategySummary,
		KeepLastTurns: 1,
		MaxTokens:     100,
		Summarize: func(dropped []model.Message) (string, error) {
			return "summary of earlier turns", nil
		},
	})
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if !strings.Contains(result.Messages[0].Content, "summarised") {
		t.Errorf("first message = %q", result.Messages[0].Content)
	}
	if result.Summary == "" {
		t.Error("summary not recorded")
	}
}

func TestSlidingWindowKeepsExactlyN(t *testing.T) {
	result, err := memory.Compact(history(5), memory.CompactOptions{
		Strategy: config.StrategySlidingWindow, KeepLastTurns: 2, MaxTokens: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.DroppedSegments != 3 {
		t.Errorf("dropped = %d", result.DroppedSegments)
	}
	users := 0
	for _, m := range result.Messages {
		if m.Role == model.RoleUser {
			users++
		}
	}
	if users != 2 {
		t.Errorf("kept %d user messages, want 2", users)
	}
}

func TestConversationTracksUsage(t *testing.T) {
	conv := memory.NewConversation(memory.ConversationOptions{
		SystemPrompt: "sys",
		Compaction:   memory.CompactOptions{Strategy: config.StrategyTokenBudget, KeepLastTurns: 2, MaxTokens: 1000},
	})
	conv.RecordUsage(model.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}, 0.01)
	conv.RecordUsage(model.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30}, 0.02)
	if conv.Usage().InputTokens != 30 {
		t.Errorf("input tokens = %d", conv.Usage().InputTokens)
	}
	if diff := conv.CostUSD() - 0.03; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("cost = %v", conv.CostUSD())
	}
}

func TestConversationAutoCompacts(t *testing.T) {
	conv := memory.NewConversation(memory.ConversationOptions{
		SystemPrompt: "s",
		Compaction:   memory.CompactOptions{Strategy: config.StrategyTokenBudget, KeepLastTurns: 1, MaxTokens: 60},
	})
	for i := 0; i < 8; i++ {
		conv.AddUser(strings.Repeat("y", 80))
		conv.AddAssistant(strings.Repeat("a", 40), nil)
	}
	result, err := conv.MaybeCompact(false)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if result == nil {
		t.Fatal("expected compaction to trigger")
	}
	if conv.CompactionCount() != 1 {
		t.Errorf("compaction count = %d", conv.CompactionCount())
	}
}

func TestFileStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := memory.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	snap := &memory.Snapshot{
		Version:  1,
		RunID:    "run_abc",
		AgentID:  "a",
		Status:   "completed",
		Messages: []model.Message{{Role: model.RoleUser, Content: "hi"}},
		State:    map[string]any{"k": "v"},
	}
	if err := store.Save(snap); err != nil {
		t.Fatalf("save: %v", err)
	}

	loaded, err := store.Load("run_abc")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded == nil || loaded.RunID != snap.RunID {
		t.Fatalf("loaded = %+v", loaded)
	}
	if loaded.State["k"] != "v" {
		t.Errorf("state lost: %v", loaded.State)
	}

	ids, err := store.List()
	if err != nil || len(ids) != 1 || ids[0] != "run_abc" {
		t.Errorf("list = %v err = %v", ids, err)
	}

	if err := store.Delete("run_abc"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if again, _ := store.Load("run_abc"); again != nil {
		t.Error("snapshot should be gone")
	}
}

func TestFileStoreRejectsUnsafeIDs(t *testing.T) {
	store, err := memory.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&memory.Snapshot{RunID: "../evil"}); err == nil {
		t.Fatal("path traversal in run id must be rejected")
	}
}

func TestLongTermSearchScoresTags(t *testing.T) {
	dir := t.TempDir()
	store, err := memory.NewFileLongTerm(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(memory.LongTermEntry{Text: "ACME refund limit is $500", Tags: []string{"acme", "refund"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(memory.LongTermEntry{Text: "unrelated note about shipping", Tags: []string{"logistics"}}); err != nil {
		t.Fatal(err)
	}

	hits, err := store.Search("acme refund", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || !strings.Contains(hits[0].Text, "ACME") {
		t.Fatalf("hits = %+v", hits)
	}
}

func TestLongTermPersistsAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	first, err := memory.NewFileLongTerm(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Add(memory.LongTermEntry{Text: "durable fact", Tags: []string{"x"}}); err != nil {
		t.Fatal(err)
	}

	second, err := memory.NewFileLongTerm(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	all, err := second.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Text != "durable fact" {
		t.Fatalf("entries = %+v", all)
	}
}
