package builtin

import (
	"github.com/enterprise/agentloop/tool"
)

// Options selects which built-in bundles to register. Everything is opt-in so a
// deployment can keep the model's capability surface minimal.
type Options struct {
	WorkspaceRoot string
	FS            FSOptions
	// HTTP configures the generic HTTP tool. Nil disables it.
	HTTP *HTTPOptions
	// Control registers finish / ask_human.
	Control bool
	// Scratchpad registers state_set / state_get / state_list.
	Scratchpad bool
}

// Register installs the selected bundles into a registry.
func Register(reg *tool.Registry, opts Options) *tool.Registry {
	fsOpts := opts.FS
	if fsOpts.Root == "" {
		fsOpts.Root = opts.WorkspaceRoot
	}
	if fsOpts.Root != "" || opts.WorkspaceRoot != "" {
		reg.RegisterAll(FSTools(fsOpts)...)
	}
	if opts.Scratchpad {
		reg.RegisterAll(StateTools()...)
	}
	if opts.Control {
		reg.RegisterAll(ControlTools()...)
	}
	if opts.HTTP != nil {
		reg.Register(HTTPRequest(*opts.HTTP))
	}
	return reg
}
