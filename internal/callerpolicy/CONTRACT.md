# internal/callerpolicy — machine-caller policy

Single source of rule types, validation, path canonicalization, reason and capability names (`names.go`) and every bound (`defaults.go`; docs cite, never copy numbers).

## Identity and rules

- **N1** Authorization uses a fresh per-request WhoIs; failure denies. Headers, audit, limiter keys and connection tracking reuse that attestation; the identity cache only enriches.
- **N2** Inbound `x-tailscale-*`, `tailscale-*`, `x-tslink-*` headers are stripped in every spelling. Loopback is not an authentication boundary.
- Machine path: a node in `machine_nodes` or named `node:` by a rule (even untagged, overriding owner/admin), else any tagged node. Funnel visitors excluded.
- **N3** A machine caller passes only when one unexpired rule matches principal, method, upgrade and path prefix together; rules never combine. No match, or any rule, latch or validation failure, denies.
- Mode persists: `caller_mode: "rules"` is written with the first rule; `machine_nodes` records every `node:` principal and only grows. Clearing or expiring rules never widens; returning to legacy or dropping a machine node takes an owner `--ack-widen`, audited.
- Rules mode refuses legacy `allowed_users` `tag:` entries (`caller_rules_legacy_tag_conflict`).

## Paths and limits

- With any rule, `CheckPath` refuses an ambiguous escaped path (400 `path_noncanonical`); an accepted path is forwarded byte for byte; prefixes match whole segments; backends own further rewriting.
- Limiter key is (service or pool, node StableID), not the rule; strictest matching limits apply; in memory, reset on restart; a full table refuses new keys.

## Expiry and clock

- Expiry latches are durable. A failed latch write enforces in memory at once and retries.
- A deadline timer closes connections admitted only by an expiring rule or lease.
- Wall-clock highwater side-file: after the clock moves back, deadlines at or before it have passed.

## Revision, applier, confirmation

- `policy.policy_revision` rises under the registry lock on every write of callers, blocks, pools or deny ports: the one sequence CLI and daemon share.
- One serial applier, in revision order: install under the policy write lock, close what is no longer allowed, wait up to `ConnCloseWait`. Publish `policy_applied_revision` only when all closed; otherwise `policy_close_pending`.
- CLI confirmation: complete snapshot; `daemon_instance_id` equals the live verified daemon before and after waiting; applied revision ≥ R; the block still present, else `block_superseded`. Timeout: `block_pending_apply`.

## Capability gate

- A running daemon is handed a schema 4 field only when its `runtime.json`, matching its instance, lists the capability: else `daemon_upgrade_required`, no force; unverifiable: `daemon_capability_unverified`.
- Writes to a proven-stopped daemon hold the PID lock a starting daemon takes before reading the registry.
- Only the change completing a capability's enforcement advertises it, once initialized.

## Blocks, pools, deny list

- **N4** isolate/freeze: owner, or app-operator within its apps; `all` and pool scopes owner-only; unblock owner-only. Unblock needs audit intent first; narrowing never rolls back on audit failure. Reduced MCP roles never write Funnel, tags, people, others' apps or pools.
- **N5** A lease never widens: rules, targets and publicity come only from its pool; lease parameters naming them are refused. Every request rechecks leases against the current pool. Lock order: registry, then lease. Pool generations never repeat; pool changes go through the applier.
- Remote targets resolve to one peer StableID, re-authorized on every request including reused upstream connections; tag loss closes its streams and idle connections.
- **N6** `policy.upstream_deny_ports` covers every dial path; a write conflicting with a registered target is refused. No wake, knock or probe workflow.

## Downgrade

- Any schema 4 field writes `schema_version: 4`, which older binaries refuse; clearing them all returns to 3/2/1.
