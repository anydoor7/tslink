# internal/callerpolicy — machine-caller policy

Single source of rules, evaluation, limiter, paths, names (`names.go`) and bounds (`defaults.go`; docs cite, never copy). A daemon enforces only what it advertises and refuses a registry needing more.

## Identity and rules

- **N1** Authorization uses a fresh per-request WhoIs; failure denies. Headers, audit, limits and conn tracking reuse it. The identity cache only enriches; an entry it attested is matched by `node:` isolates, ended by any tag isolate on its app.
- **N2** Inbound `x-tailscale-*`, `tailscale-*`, `x-tslink-*` headers are stripped in every spelling. Loopback is not an authentication boundary.
- Machine path: a node in `machine_nodes` or named `node:` by a rule (even untagged, overriding owner/admin), else any tagged node. Funnel visitors excluded.
- Order: attestation, block, classification, rule, concurrency, rate.
- **N3** A machine caller passes only when one unexpired rule matches principal, method, upgrade and path prefix together; rules never combine. No match, or any rule, latch or validation failure, denies.
- Mode persists: `caller_mode: "rules"` comes with the first rule; `machine_nodes` records every `node:` principal, only growing. Clearing or expiring rules never widens; returning to legacy or dropping a machine node takes an owner `--ack-widen`, audited.
- Rules mode refuses legacy `allowed_users` `tag:` entries (`caller_rules_legacy_tag_conflict`).

## Paths and limits

- In rules mode `CheckPath` refuses an ambiguous escaped path, a segment of only dots/spaces included (400 `path_noncanonical`); accepted paths are forwarded byte for byte; prefixes match whole segments; backends own rewriting.
- Limiter key: (service or pool, node StableID), not the rule; strictest matching limits; in memory; a full table refuses new keys.

## Expiry and clock

- Expiry latches are durable; a request needing an unwritable latch is refused.
- A deadline timer closes connections admitted only by an expiring rule or lease.
- Wall-clock highwater side-file: after the clock moves back, deadlines at or before it have passed; it loads before the first registry applies.

## Revision, applier, confirmation

- `policy.policy_revision` rises in `save` (one helper) on every write changing callers, blocks, pools or deny ports; side-file `policy-revision.json` keeps the highwater so it never repeats, even across fallback.
- Every admission point checks policy and registers its connection under the policy read lock. One serial applier, in revision order: install under the policy write lock, close what is no longer allowed, wait up to `ConnCloseWait`. Publish `policy_applied_revision` only when all closed; otherwise `policy_close_pending`.
- CLI confirmation: complete snapshot; `daemon_instance_id` equals the live verified daemon before and after waiting; applied revision ≥ R; the block still present, else `block_superseded`. Timeout, close pending ≥ R or unverifiable liveness: `block_pending_apply`.

## Capability gate and downgrade

- Schema 4 writes need the running daemon's capability (`cmd/CONTRACT.md`); only the change completing an enforcement advertises it.

## Blocks, pools, deny list

- **N4** isolate/freeze: owner, or app-operator within its apps; `all` and pool scopes owner-only; unblock owner-only. Unblock and deny-port removal need audit intent first; narrowing never rolls back on audit failure. Reduced MCP roles never write Funnel, tags, people, others' apps, pools.
- **N5** A lease never widens: rules, targets and publicity come only from its pool; lease parameters naming them are refused. A failed recheck stops the listener and denies. Lock order: registry, then lease. Pool generations never repeat; pool changes go through the applier.
- Remote targets resolve to one peer StableID, re-authorized on every request including reused upstream connections; tag loss closes its streams and idle connections.
- **N6** `policy.upstream_deny_ports` covers every dial path; a write conflicting with a registered target is refused. No wake, knock or probe workflow.
