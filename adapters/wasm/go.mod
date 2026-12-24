module github.com/descoped/agent-loops/adapters/wasm

go 1.26

require (
	github.com/descoped/agent-loops v0.0.0-20261224211437-f26f3d68f22c
	github.com/descoped/llm-client/go v0.4.1
	github.com/tetratelabs/wazero v1.12.0
)

require golang.org/x/sys v0.44.0 // indirect

replace github.com/descoped/agent-loops => ../..
