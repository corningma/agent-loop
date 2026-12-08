// Package memory owns conversation history: segmentation, compaction,
// snapshots and long-term notes.
package memory

import (
	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/model"
)

// Segment is the atomic unit of history: it starts at a user message and
// includes the assistant reply plus every tool result that follows.
//
// Compaction only ever drops whole segments. Dropping individual messages would
// separate an assistant `tool_calls` message from its `tool` results, which every
// provider rejects as an invalid request.
type Segment struct {
	Messages []model.Message
	Tokens   int
}

// ToSegments groups a history into segments.
func ToSegments(messages []model.Message) []Segment {
	var segments []Segment
	var current []model.Message

	flush := func() {
		if len(current) == 0 {
			return
		}
		segments = append(segments, Segment{
			Messages: append([]model.Message{}, current...),
			Tokens:   model.EstimateMessagesTokens(current),
		})
		current = nil
	}

	for _, m := range messages {
		if m.Role == model.RoleUser || len(current) == 0 {
			flush()
			current = []model.Message{m}
			continue
		}
		current = append(current, m)
	}
	flush()
	return segments
}

// CompactOptions configures one compaction pass.
type CompactOptions struct {
	Strategy      config.MemoryStrategy
	KeepLastTurns int
	MaxTokens     int
	// Summarize is required for the summary strategy. It receives the messages
	// being dropped and must return a compact recap.
	Summarize func(dropped []model.Message) (string, error)
}

// CompactResult reports what a compaction pass did.
type CompactResult struct {
	Messages        []model.Message
	DroppedSegments int
	SavedTokens     int
	Summary         string
}

// Compact applies the configured strategy to the non-system history. System
// messages are always preserved.
func Compact(messages []model.Message, opts CompactOptions) (CompactResult, error) {
	var system []model.Message
	var rest []model.Message
	for _, m := range messages {
		if m.Role == model.RoleSystem {
			system = append(system, m)
			continue
		}
		rest = append(rest, m)
	}

	keep := opts.KeepLastTurns
	if keep <= 0 {
		keep = 8
	}
	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 24_000
	}

	segments := ToSegments(rest)
	beforeTokens := 0
	for _, s := range segments {
		beforeTokens += s.Tokens
	}

	if opts.Strategy == config.StrategySlidingWindow {
		kept := segments
		if len(kept) > keep {
			kept = kept[len(kept)-keep:]
		}
		out := append([]model.Message{}, system...)
		keptTokens := 0
		for _, s := range kept {
			out = append(out, s.Messages...)
			keptTokens += s.Tokens
		}
		return CompactResult{
			Messages:        out,
			DroppedSegments: len(segments) - len(kept),
			SavedTokens:     beforeTokens - keptTokens,
		}, nil
	}

	// token-budget and summary share the "how many segments fit" logic.
	var kept []Segment
	total := 0
	for i := len(segments) - 1; i >= 0; i-- {
		seg := segments[i]
		mustKeep := len(kept) < keep
		if !mustKeep && total+seg.Tokens > maxTokens {
			break
		}
		kept = append([]Segment{seg}, kept...)
		total += seg.Tokens
	}

	droppedCount := len(segments) - len(kept)
	if droppedCount == 0 {
		out := append([]model.Message{}, system...)
		for _, s := range segments {
			out = append(out, s.Messages...)
		}
		return CompactResult{Messages: out}, nil
	}

	var dropped []model.Message
	for _, s := range segments[:droppedCount] {
		dropped = append(dropped, s.Messages...)
	}
	var tail []model.Message
	for _, s := range kept {
		tail = append(tail, s.Messages...)
	}

	if opts.Strategy == config.StrategySummary && opts.Summarize != nil {
		summary, err := opts.Summarize(dropped)
		if err != nil {
			return CompactResult{}, err
		}
		summaryMsg := model.Message{
			Role:    model.RoleUser,
			Content: "[Context compacted — earlier conversation summarised]\n" + summary,
		}
		out := append([]model.Message{}, system...)
		out = append(out, summaryMsg)
		out = append(out, tail...)
		return CompactResult{
			Messages:        out,
			DroppedSegments: droppedCount,
			SavedTokens:     beforeTokens - model.EstimateMessagesTokens(out),
			Summary:         summary,
		}, nil
	}

	breadcrumb := model.Message{
		Role:    model.RoleUser,
		Content: "[" + itoa(droppedCount) + " earlier exchanges omitted to stay within the context budget]",
	}
	out := append([]model.Message{}, system...)
	out = append(out, breadcrumb)
	out = append(out, tail...)
	return CompactResult{
		Messages:        out,
		DroppedSegments: droppedCount,
		SavedTokens:     beforeTokens - model.EstimateMessagesTokens(out),
	}, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	pos := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		pos--
		b[pos] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}
