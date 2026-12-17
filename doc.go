// Package agentloops provides a cloud-agnostic, local-first, serverless agent loop
// orchestrator built directly on github.com/descoped/llm-client/go.
//
// Core invariants:
//   - Zero cloud or SaaS SDKs in the root module (only github.com/descoped/llm-client/go and stdlib).
//   - Bounded execution with hard turn, token, and wall-clock budgets plus fail-closed kill switches.
//   - Append-only conversations within a single ProviderKind; cross-vendor switches only at clean
//     conversation boundaries (Maker -> Checker and Maker -> fresh Revision).
//   - Independent Maker != Checker verification with read-only tool enforcement on Checkers.
package agentloops
