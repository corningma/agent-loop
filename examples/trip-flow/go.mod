// Separate module on purpose: this directory models a BUSINESS repository that
// depends on the engine as a library, not a package inside it.
//
//	cd examples/trip-flow && go run . -mock -dry-run
//
// The engine path below is wired by `replace` for local development. In a real
// business repo you drop the replace and pin a released tag instead.
module trip-flow

go 1.21

require github.com/enterprise/agentloop v0.0.0

require gopkg.in/yaml.v3 v3.0.1 // indirect

replace github.com/enterprise/agentloop => ../..
