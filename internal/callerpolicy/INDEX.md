# Caller policy

> **Purpose**: machine-caller rules, blocks and pools vocabulary shared by registry, server and CLI.
> **Contract**: [CONTRACT.md](CONTRACT.md)

- `defaults.go`: the single source of every default and bound.
- `names.go`: denial reasons, the control event kind, capability names and caller modes.
- `rule.go`: `Rule`, its validation, deadline and expiry, rate grammar.
- `service.go`: persistent per-service enforcement mode and legacy tag conflict.
- `evaluate.go`: classification (`IsMachine`), single-rule `Evaluate` with strictest limits, `NextDeadline`.
- `limiter.go`: per-(scope, node) token buckets and concurrency slots, bounded table.
- `path.go`: request path canonicalization and segment-boundary prefix matching.
- `principal.go`: `tag:`/`node:` principals and bounded free text.
- `evaluate_test.go`: negative matrix, cross-rule refusal, limits, limiter table bounds.
- `path_test.go`, `rule_test.go`: table-driven positive and negative cases, path fuzzing.
- `contract_test.go`: the contract cites defaults instead of copying them.
