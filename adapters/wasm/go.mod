module github.com/descoped/agent-loops/adapters/wasm

go 1.26

require (
	github.com/descoped/agent-loops v0.0.0
	github.com/descoped/llm-client/go v0.1.2-0.20261220005658-c93d13ec2903
	github.com/tetratelabs/wazero v1.12.0
)

require golang.org/x/sys v0.44.0 // indirect

replace github.com/descoped/agent-loops => ../..
