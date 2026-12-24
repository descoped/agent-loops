module github.com/descoped/agent-loops/adapters/otel

go 1.26.0

require (
	github.com/descoped/agent-loops v0.0.0-20261224211437-f26f3d68f22c
	github.com/descoped/llm-client/go v0.4.1
	github.com/descoped/llm-client/otel/go v0.4.0
	go.opentelemetry.io/otel v1.48.0
	go.opentelemetry.io/otel/metric v1.48.0
	go.opentelemetry.io/otel/sdk v1.48.0
	go.opentelemetry.io/otel/sdk/metric v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace github.com/descoped/agent-loops => ../..
