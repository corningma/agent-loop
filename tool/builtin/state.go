package builtin

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/enterprise/agentloop/tool"
)

// StateSetArgs is the argument struct for state_set.
type StateSetArgs struct {
	Key   string `json:"key" desc:"Scratchpad key" minlen:"1" maxlen:"128"`
	Value any    `json:"value" desc:"JSON value to store"`
}

// StateSet returns the state_set tool.
//
// The scratchpad lets the model carry intermediate results without repeating
// them in the (expensive) context window.
func StateSet() *tool.Registered {
	return tool.Define(tool.Definition[StateSetArgs]{
		Name:        "state_set",
		Description: "Store a JSON value under a key in the run scratchpad, readable by later steps and flow nodes.",
		SideEffect:  tool.SideEffectNone,
		Tags:        []string{"state"},
		Execute: func(ctx *tool.Context, args StateSetArgs) (tool.Result, error) {
			ctx.StateSet(args.Key, args.Value)
			return tool.Result{
				Content: fmt.Sprintf("stored %q", args.Key),
				Data:    map[string]any{"key": args.Key},
			}, nil
		},
	})
}

// StateGetArgs is the argument struct for state_get.
type StateGetArgs struct {
	Key string `json:"key" desc:"Scratchpad key" minlen:"1"`
}

// StateGet returns the state_get tool.
func StateGet() *tool.Registered {
	return tool.Define(tool.Definition[StateGetArgs]{
		Name:        "state_get",
		Description: "Read a value previously stored with state_set.",
		SideEffect:  tool.SideEffectRead,
		Tags:        []string{"state"},
		Execute: func(ctx *tool.Context, args StateGetArgs) (tool.Result, error) {
			v, ok := ctx.StateGet(args.Key)
			if !ok {
				return tool.Result{Content: fmt.Sprintf("%q is not set", args.Key), IsError: true}, nil
			}
			b, err := json.MarshalIndent(v, "", "  ")
			if err != nil {
				return tool.Result{Content: fmt.Sprint(v)}, nil
			}
			return tool.Result{Content: string(b)}, nil
		},
	})
}

// StateList returns the state_list tool.
func StateList() *tool.Registered {
	return tool.Define(tool.Definition[struct{}]{
		Name:        "state_list",
		Description: "List all scratchpad keys with their value types.",
		SideEffect:  tool.SideEffectRead,
		Tags:        []string{"state"},
		Execute: func(ctx *tool.Context, _ struct{}) (tool.Result, error) {
			if len(ctx.State) == 0 {
				return tool.Result{Content: "(empty)"}, nil
			}
			keys := make([]string, 0, len(ctx.State))
			for k := range ctx.State {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			out := ""
			for _, k := range keys {
				out += fmt.Sprintf("%s: %s\n", k, kindOf(ctx.State[k]))
			}
			return tool.Result{Content: out}, nil
		},
	})
}

func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case string:
		return "string"
	case float64, int, int64:
		return "number"
	case bool:
		return "boolean"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// StateTools returns the scratchpad bundle.
func StateTools() []*tool.Registered {
	return []*tool.Registered{StateSet(), StateGet(), StateList()}
}
