package flow

import (
	"sort"
	"sync"

	"github.com/enterprise/agentloop/core"
)

// ---------------------------------------------------------------------------
// Action registry：kind=go 节点的扩展点
//
// 声明式管线覆盖了编排决策（表达式）与声明式动作（agent/tool/compute），但
// 有些业务逻辑无法用表达式表达：调外部 API、读写数据库、复杂状态机。
//
// 对这些情况，与其把图灵完备的逻辑塞进自研 DSL（那会得到最难维护的东西），
// 不如让它们留在 Go 里，但**不改编排文件**：业务侧注册一个有名字的函数，
// YAML 里只写 `kind: go` + `action: <名字>`。
//
// 注册发生在进程启动时（装配阶段），查找发生在编译管线时，所以一个拼错的
// action 名会在加载配置时就报错，而不是等到运行到那个节点。
// ---------------------------------------------------------------------------

// Action is the signature of a declarative "go" node body.
//
// It receives the live flow context (so it can read input/outputs/state) and
// returns the node output, which is stored under the node's id.
type Action func(ctx *Context) (any, error)

var (
	actionMu    sync.RWMutex
	actionTable = map[string]Action{}
)

// RegisterAction adds a named action. It is intended to be called during
// application setup, before any pipeline is compiled.
//
// Registering the same name twice panics: a duplicate means two parts of the
// codebase believe they own that node behaviour, and silently keeping the last
// one would make the pipeline depend on init order.
func RegisterAction(name string, fn Action) {
	if name == "" {
		panic(core.NewError(core.CodeConfigInvalid, "action name must not be empty"))
	}
	if fn == nil {
		panic(core.NewError(core.CodeConfigInvalid, "action %q must not be nil", name))
	}
	actionMu.Lock()
	defer actionMu.Unlock()
	if _, exists := actionTable[name]; exists {
		panic(core.NewError(core.CodeConfigInvalid, "duplicate action %q", name))
	}
	actionTable[name] = fn
}

// LookupAction finds a registered action.
func LookupAction(name string) (Action, bool) {
	actionMu.RLock()
	defer actionMu.RUnlock()
	fn, ok := actionTable[name]
	return fn, ok
}

// ActionNames lists registered actions (sorted, for diagnostics).
func ActionNames() []string {
	actionMu.RLock()
	defer actionMu.RUnlock()
	names := make([]string, 0, len(actionTable))
	for n := range actionTable {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// UnregisterAction removes an action. Tests use it to keep the global registry
// clean between cases; production code should not need it.
func UnregisterAction(name string) {
	actionMu.Lock()
	defer actionMu.Unlock()
	delete(actionTable, name)
}
