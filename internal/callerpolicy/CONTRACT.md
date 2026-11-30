# internal/callerpolicy — machine-caller policy

Single source of rule types, validation, path canonicalization, reason and capability names (`names.go`) and every bound (`defaults.go`; docs cite, never copy numbers). A daemon enforces only what it advertises and refuses a registry needing more.

## Identity and rules

- **N1** Authorization uses a fresh per-request WhoIs; failure denies. Headers, audit, limits and connection tracking reuse it; the identity cache only enriches.
- **N2** Inbound `x-tailscale-*`, `tailscale-*`, `x-tslink-*` headers are stripped in every spelling. Loopback is not an authentication boundary.
- Machine path: a node in `machine_nodes` or named `node:` by a rule (even untagged, overriding owner/admin), else any tagged node. Funnel visitors excluded.
- Order: attestation, block, classification, rule, concurrency, rate.
- **N3** A machine caller passes only when one unexpired rule matches principal, method, upgrade and path prefix together; rules never combine. No match, or any rule, latch or validation failure, denies.
- Mode persists: `caller_mode: "rules"` is written with the first rule; `machine_nodes` records every `node:` principal and only grows. Clearing or expiring rules never widens; returning to legacy or dropping a machine node takes an owner `--ack-widen`, audited.
- Rules mode refuses legacy `allowed_users` `tag:` entries (`caller_rules_legacy_tag_conflict`).

## Paths and limits

- With any rule, `CheckPath` refuses an ambiguous escaped path (400 `path_noncanonical`); an accepted path is forwarded byte for byte; prefixes match whole segments; backends own further rewriting.
- Limiter key: (service or pool, node StableID), not the rule; strictest matching limits; in memory; a full table refuses new keys.

## Expiry and clock

- Expiry latches are durable; a failed latch write enforces in memory first, then retries.
- A deadline timer closes connections admitted only by an expiring rule or lease.
- Wall-clock highwater side-file: after the clock moves back, deadlines at or before it have passed. After sleep, recheck everything before accepting connections.

## Revision, applier, confirmation

- `policy.policy_revision` rises under the registry lock on every write of callers, blocks, pools or deny ports: shared by CLI and daemon; never repeats, even across fallback.
- Every admission point checks policy and registers its connection under the policy read lock. One serial applier, in revision order: install under the policy write lock, close what is no longer allowed, wait up to `ConnCloseWait`. Publish `policy_applied_revision` only when all closed; otherwise `policy_close_pending`.
- CLI confirmation: complete snapshot; `daemon_instance_id` equals the live verified daemon before and after waiting; applied revision ≥ R; the block still present, else `block_superseded`. Timeout or close pending ≥ R: `block_pending_apply`.

## Capability gate and downgrade

- Schema 4 writes need the running daemon's capability (see `cmd/CONTRACT.md`); only the change completing an enforcement advertises it.
- Any schema 4 field writes `schema_version: 4` (older binaries refuse); clearing all returns to 3/2/1.

## Blocks, pools, deny list

- **N4** isolate/freeze: owner, or app-operator within its apps; `all` and pool scopes owner-only; unblock owner-only. Unblock needs audit intent first; narrowing never rolls back on audit failure. Reduced MCP roles never write Funnel, tags, people, others' apps, pools.
- **N5** A lease never widens: rules, targets and publicity come only from its pool; lease parameters naming them are refused. A failed recheck stops the listener and denies. Lock order: registry, then lease. Pool generations never repeat; pool changes go through the applier.
- Remote targets resolve to one peer StableID, re-authorized on every request including reused upstream connections; tag loss closes its streams and idle connections.
- **N6** `policy.upstream_deny_ports` covers every dial path; a write conflicting with a registered target is refused. No wake, knock or probe workflow.
