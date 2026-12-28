module github.com/descoped/agent-loops

go 1.26

require github.com/descoped/llm-client/go v0.4.1

retract v0.1.0 // Prompt injection vulnerability: untrusted text could close the <untrusted> delimiter. Fixed in v0.1.1.
