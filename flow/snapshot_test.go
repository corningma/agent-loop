package flow_test

import (
	"strings"
	"testing"

	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/flow"
)

// ---------------------------------------------------------------------------
// node.finish 的 output 快照
//
// 为什么需要：outputs[nodeID] 在每次执行时被覆盖，所以循环跑完后
// 只有最后一轮的输出可见。把每轮快照带进事件，才可能「看清每次执行」。
//
// 这些用例钉住三件事：快照真的带上了、大负载被截断而不是拖垮流、
// 不可序列化的值不会让节点失败。
// ---------------------------------------------------------------------------

// runFlowCapture runs a flow and returns the node.finish payloads keyed by node.
func runFlowCapture(t *testing.T, nodes []*flow.Node) map[string][]map[string]any {
	t.Helper()

	def := &flow.Definition{Name: "snap", Entry: nodes[0].ID, Nodes: nodes}
	registry := flow.NewRegistry()
	if err := registry.Register(def); err != nil {
		t.Fatalf("register: %v", err)
	}

	bus := core.NewEventBus("r1", core.SystemClock{}, 512)
	got := map[string][]map[string]any{}
	bus.Subscribe(func(ev core.Event) {
		if ev.Type != core.EventNodeFinish {
			return
		}
		if name, ok := ev.Data["node"].(string); ok {
			got[name] = append(got[name], ev.Data)
		}
	})

	ctx := newCtx(t)
	ctx.Events = bus
	ctx.RunID = "r1"

	if _, err := flow.NewExecutor(registry).Run(ctx, def.Name, flow.RunInput{RunID: "r1", Input: map[string]any{}}); err != nil {
		t.Fatalf("run: %v", err)
	}
	return got
}

// TestNodeFinishCarriesOutputSnapshot: the whole point of the change.
func TestNodeFinishCarriesOutputSnapshot(t *testing.T) {
	got := runFlowCapture(t, []*flow.Node{
		flow.TransformNode("only", func(any, *flow.Context) (any, error) {
			return map[string]any{"value": "train", "source": "human"}, nil
		}),
	})

	if len(got["only"]) == 0 {
		t.Fatal("no flow.node.finish event captured")
	}
	ev := got["only"][0]
	out, ok := ev["output"].(map[string]any)
	if !ok {
		t.Fatalf("output snapshot missing or wrong type: %#v", ev["output"])
	}
	if out["value"] != "train" {
		t.Fatalf("snapshot value = %v, want train", out["value"])
	}
}

// TestRepeatedVisitsEachCarryTheirOwnSnapshot is the case the viewer depends on:
// a node reached more than once (the re-choose back-edge in trip-planner) must
// expose every round's output, because Outputs[nodeID] keeps only the last.
func TestRepeatedVisitsEachCarryTheirOwnSnapshot(t *testing.T) {
	var payloads []map[string]any

	n := flow.TransformNode("tick", func(any, *flow.Context) (any, error) {
		i := len(payloads)
		payloads = append(payloads, map[string]any{"i": i})
		return map[string]any{"i": i}, nil
	})
	// Visit tick three times, then stop by returning "".
	n.NextFunc = func(output any, ctx *flow.Context) string {
		if len(payloads) >= 3 {
			return ""
		}
		return "tick"
	}

	got := runFlowCapture(t, []*flow.Node{n})

	evs := got["tick"]
	if len(evs) != 3 {
		t.Fatalf("expected 3 finish events for the revisited node, got %d", len(evs))
	}
	// Every round must carry ITS OWN output, not the final overwritten value.
	for i, ev := range evs {
		out, ok := ev["output"].(map[string]any)
		if !ok {
			t.Fatalf("visit %d has no output snapshot: %#v", i+1, ev)
		}
		if out["i"] != float64(i) {
			t.Fatalf("visit %d snapshot i = %v, want %d", i+1, out["i"], i)
		}
		if v, ok := ev["visits"].(int); !ok || v != i+1 {
			t.Fatalf("visit %d reported visits = %v, want %d", i+1, ev["visits"], i+1)
		}
	}
}

// TestLargeOutputIsTruncatedNotDropped: an event must not carry megabytes over
// SSE, but the viewer still needs to know something was there.
func TestLargeOutputIsTruncatedNotDropped(t *testing.T) {
	big := strings.Repeat("x", 8192)
	got := runFlowCapture(t, []*flow.Node{
		flow.TransformNode("big", func(any, *flow.Context) (any, error) {
			return map[string]any{"blob": big}, nil
		}),
	})

	if len(got["big"]) == 0 {
		t.Fatal("no finish event for big node")
	}
	out, ok := got["big"][0]["output"].(map[string]any)
	if !ok {
		t.Fatalf("output missing: %#v", got["big"][0]["output"])
	}
	if out["_truncated"] != true {
		t.Fatalf("expected a truncation marker for an 8KB output, got %#v", out)
	}
	if out["_bytes"] == nil {
		t.Fatal("truncated snapshot must report the original size")
	}
}

// TestUnserializableOutputDoesNotFailTheNode: the trace is diagnostics, not
// control flow, so a value JSON cannot encode must not kill the run.
func TestUnserializableOutputDoesNotFailTheNode(t *testing.T) {
	got := runFlowCapture(t, []*flow.Node{
		flow.TransformNode("chan", func(any, *flow.Context) (any, error) {
			return make(chan int), nil
		}),
	})

	if len(got["chan"]) == 0 {
		t.Fatal("node with unserializable output must still finish")
	}
	ev := got["chan"][0]
	out, ok := ev["output"].(map[string]any)
	if !ok {
		t.Fatalf("expected a type marker, got %#v", ev["output"])
	}
	if _, has := out["_unserializable"]; !has {
		t.Fatalf("expected _unserializable marker, got %#v", out)
	}
}
