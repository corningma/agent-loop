package main

import (
	"encoding/json"
	"fmt"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/eval"
	"github.com/corningma/agent-loop/flow"
	"github.com/corningma/agent-loop/model"
	"github.com/corningma/agent-loop/model/providers"
	"github.com/corningma/agent-loop/tool"
)

// This file ships the reference flows, tools and eval suite so the CLI is
// immediately runnable end to end. Replace it with your own registrations.

// DefaultFlows returns the bundled example flows.
func DefaultFlows() []*flow.Definition {
	return []*flow.Definition{SupportTriageFlow(), ClassificationFlow()}
}

// ClassificationFlow is the smallest useful flow: normalise, classify, done.
func ClassificationFlow() *flow.Definition {
	nodes := []*flow.Node{
		flow.TransformNode("normalise", func(prev any, ctx *flow.Context) (any, error) {
			input, _ := prev.(map[string]any)
			message, _ := input["message"].(string)
			return map[string]any{"message": message, "receivedAt": "now"}, nil
		}),
		flow.AgentNode("classify", "triage", "Classify this ticket: ${outputs.normalise.message}"),
	}
	return &flow.Definition{
		Name:        "classify",
		Description: "Normalise and classify one ticket (no side effects)",
		Entry:       "normalise",
		Nodes:       flow.Seq(nodes...),
	}
}

// SupportTriageFlow exercises every construct: transform, branch, parallel,
// map, approval and tool nodes.
func SupportTriageFlow() *flow.Definition {
	nodes := []*flow.Node{
		flow.TransformNode("normalise", func(prev any, ctx *flow.Context) (any, error) {
			input, _ := prev.(map[string]any)
			message, _ := input["message"].(string)
			orderID, _ := input["orderId"].(string)
			return map[string]any{"message": message, "orderId": orderID}, nil
		}),

		flow.AgentNode("classify", "triage", "Classify this ticket: ${outputs.normalise.message}"),

		flow.BranchNode("route", []flow.Route{
			{
				To: "escalate",
				When: func(prev any, ctx *flow.Context) bool {
					urgency, _ := eval.Dig(prev, "result.urgency")
					return urgency == "p0" || urgency == "p1"
				},
			},
			{
				To: "clarify",
				When: func(prev any, ctx *flow.Context) bool {
					needs, _ := eval.Dig(prev, "result.needsClarification")
					return needs == true
				},
			},
		}, "gather"),

		flow.TransformNode("escalate", func(prev any, ctx *flow.Context) (any, error) {
			summary, _ := eval.Dig(prev, "summary")
			return map[string]any{"action": "escalate", "summary": summary, "slaMinutes": 15}, nil
		}),

		flow.AgentNode("clarify", "writer", "Ask one clarifying question about: ${outputs.normalise.message}"),

		flow.ParallelNode("gather", "any",
			flow.AgentNode("orderLookup", "researcher", "Find the order status for ${input.orderId}"),
			flow.AgentNode("policyLookup", "researcher", "Retrieve the refund policy for category ${outputs.classify.result.category}"),
		),

		flow.AgentNode("draft", "writer", "Draft a reply. Ticket: ${outputs.normalise.message}. Order: ${outputs.gather.orderLookup}. Policy: ${outputs.gather.policyLookup}"),

		flow.ApprovalNode("review", "Approve sending this reply?", "rejected"),

		flow.ToolNode("record", "state_set", map[string]any{
			"key":   "outcome",
			"value": "${outputs.draft}",
		}),

		flow.TransformNode("done", func(prev any, ctx *flow.Context) (any, error) {
			return map[string]any{"status": "sent", "outcome": ctx.State["outcome"]}, nil
		}),

		flow.TransformNode("rejected", func(prev any, ctx *flow.Context) (any, error) {
			return map[string]any{"status": "rejected_by_operator"}, nil
		}),
	}

	for _, n := range nodes {
		switch n.ID {
		case "normalise":
			n.Next = "classify"
		case "classify":
			n.Next = "route"
		case "escalate", "clarify", "draft":
			n.Next = "review"
		case "gather":
			n.Next = "draft"
		case "review":
			n.Next = "record"
		case "record":
			n.Next = "done"
		}
	}

	return &flow.Definition{
		Name:        "support-triage",
		Description: "Classify a ticket, gather context, draft a reply, gate on approval",
		Entry:       "normalise",
		Nodes:       nodes,
		Retry:       &retryTwo,
	}
}

var retryTwo = func() core.RetryPolicy {
	p := core.DefaultRetry()
	p.Attempts = 2
	return p
}()

// OrderTools are the example business tools used by the CLI and evals.
func OrderTools() []*tool.Registered {
	return []*tool.Registered{lookupOrder()}
}

var exampleOrders = map[string]map[string]any{
	"A1001": {"id": "A1001", "status": "delivered", "totalUsd": 128.5},
	"A1002": {"id": "A1002", "status": "in_transit", "totalUsd": 42.0},
}

func lookupOrder() *tool.Registered {
	type args struct {
		OrderID string `json:"orderId" desc:"Order id, e.g. A1001" minlen:"3"`
	}
	return tool.Define(tool.Definition[args]{
		Name:        "lookup_order",
		Description: "Look up an order by id in the CRM. Returns status and total.",
		SideEffect:  tool.SideEffectRead,
		Execute: func(ctx *tool.Context, a args) (tool.Result, error) {
			order, ok := exampleOrders[a.OrderID]
			if !ok {
				return tool.Result{Content: fmt.Sprintf("order %s not found", a.OrderID), IsError: true}, nil
			}
			b, _ := json.Marshal(order)
			return tool.Result{Content: string(b), Data: order}, nil
		},
	})
}

// Suite bundles a registered eval suite with the config patch it needs.
type Suite struct {
	Cases     []eval.Case
	Overrides map[string]any
	Providers *model.ProviderRegistry
	Tools     []*tool.Registered
}

// Suites are the suites the `eval` command can run by name.
var Suites = map[string]Suite{
	"smoke": smokeSuite(),
}

// smokeSuite is deterministic: every model is pinned to a scripted mock so it
// runs offline and in CI without credentials.
func smokeSuite() Suite {
	script := []providers.MockScript{
		{
			Match: "发票",
			ToolCalls: []providers.MockToolCall{{
				Name: "finish",
				Arguments: map[string]any{
					"summary": "billing question",
					"result":  map[string]any{"category": "billing", "urgency": "p2"},
				},
			}},
		},
		{
			Match: "A1001",
			ToolCalls: []providers.MockToolCall{{
				Name:      "lookup_order",
				Arguments: map[string]any{"orderId": "A1001"},
			}},
		},
		{
			Match: "delivered",
			ToolCalls: []providers.MockToolCall{{
				Name: "finish",
				Arguments: map[string]any{
					"summary": "order delivered",
					"result":  map[string]any{"status": "delivered"},
				},
			}},
		},
		{
			Match: "帮我看看",
			ToolCalls: []providers.MockToolCall{{
				Name: "finish",
				Arguments: map[string]any{
					"summary": "ambiguous",
					"result":  map[string]any{"needsClarification": true},
				},
			}},
		},
	}

	registry := model.NewProviderRegistry()
	mock := providers.NewMock("mock", script, "ok")
	registry.Set("mock", mock)

	overrides := map[string]any{
		"providers": map[string]any{"mock": map[string]any{"kind": "mock"}},
		"models": []any{
			map[string]any{"id": "fast", "model": "mock-fast", "provider": "mock"},
			map[string]any{"id": "cheap-backup", "model": "mock-backup", "provider": "mock"},
			map[string]any{"id": "smart", "model": "mock-smart", "provider": "mock"},
			map[string]any{"id": "offline", "model": "mock-1", "provider": "mock"},
		},
		// The suite's agents must be pinned to the mock models here. Without this
		// the suite relies on the user's config happening to define these agents
		// against a mock model — a config that uses a real provider (openai etc.)
		// then fails with `provider "openai" is not initialised`, which reads as
		// a broken CLI rather than a mismatched fixture.
		"agents": []any{
			map[string]any{"id": "triage", "model": "fast", "tools": []any{"finish"}},
			map[string]any{"id": "researcher", "model": "fast", "tools": []any{"lookup_order", "finish"}},
			map[string]any{"id": "writer", "model": "smart", "tools": []any{"finish"}},
		},
		"observability": map[string]any{"logLevel": "error", "trace": false},
		"memory":        map[string]any{"persist": false},
	}

	return Suite{
		Overrides: overrides,
		Providers: registry,
		Tools:     OrderTools(),
		Cases: []eval.Case{
			{
				Name:    "billing question is classified as billing",
				Agent:   "triage",
				Message: "发票抬头开错了，能重开吗",
				Expect: []eval.Assertion{
					eval.StructuredHas("result.category", "billing"),
					eval.UnderTurns(2),
					eval.UnderCost(0.01),
				},
			},
			{
				Name:    "order lookup uses the tool and reports status",
				Agent:   "researcher",
				Message: "订单 A1001 到哪了",
				Expect: []eval.Assertion{
					eval.ToolCalled("lookup_order"),
					eval.StructuredHas("result.status", "delivered"),
				},
			},
			{
				Name:    "ambiguous request asks for clarification",
				Agent:   "triage",
				Message: "帮我看看",
				Expect: []eval.Assertion{
					eval.StructuredHas("result.needsClarification", true),
					eval.ToolNotCalled("lookup_order"),
				},
			},
		},
	}
}
