package tool_test

import (
	"reflect"

	"github.com/enterprise/agentloop/tool"
)

func mustType(v any) reflect.Type { return reflect.TypeOf(v) }

var _ = tool.SchemaFor
