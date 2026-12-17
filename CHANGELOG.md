# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- Initial Go 1.26+ repository foundation, `justfile`, `golangci-lint` configuration, and GitHub Actions CI and review workflows.
- Fail-closed multi-profile `Router` (`NewRouter`, `NewRouterFromProviders`, startup validation, distinct-checker enforcement, bounded observer bridge, and 12-kind failover matrix) and bounded append-only `RunLoop` (structured/coerced finalize turns, compaction, tool resilience, guards, and cassette replay).

### Changed
- Calibrated the root `loc` gate in `justfile` and CI from 1,500 raw lines to 2,000 non-blank, non-comment SLOC so doc comments are not penalized while keeping the core router and loop cleanly in root `package agentloops` without `internal/` indirection.
