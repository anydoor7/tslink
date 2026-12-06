# internal/registry — services, access, and errors

## Human access (`grantAccess`)

- Human access adapters share `grantAccess` with **locked registry mutation**, then exact runtime and durable invitation completion.
- Do not restore: allow-only success, `--invite` gating, blind unknown-POST retries, member-only permanent grants.
- Device guests may use **`never`** with acknowledgment.
- Browser/Funnel exposure and scoped binding limits remain **finite**.

## HTTP `request_limits`

- Defaults (overridable per service and via add/share flags): 32 MiB upload, 10s header, 30s upload read inactivity, 60s keep-alive idle; `unlimited` needs acknowledgement.
- Uploads stream without total-duration timeout; inactivity timeout excludes backend backpressure.
- Does not cap response streams or downloads (`docs/sharing.md`).

## CLI manifest vs runtime errors

- `docs/cli-manifest.json` field **`next[]`** is **always empty** (`tools/gen-manifest` does not populate it).
- Per-error follow-up guidance lives at runtime in **`registry.CodedError.Next`** (`registry.go`), not in the generated manifest.

## Registry discipline

- `registry.json` is source of truth; mutations via CLI/MCP only.
- Public/funnel mutations respect acknowledgement flags and scoped limits from registry layer.

## Schema 4 (caller policy)

- Fields: `services[].callers|caller_mode|machine_nodes`, `blocks`, `portal.gateway.pools`, `policy`. Any present writes `schema_version: 4`; clearing all returns to the minimal 3/2/1. Older binaries refuse 4; schema 4 fields under an older declared version → `invalid_policy`.
- Strict decoding reaches every nested rule, block, pool and policy key. Invalid caller fields isolate one service (`invalid_caller_rule`, `caller_rules_legacy_tag_conflict`), as does a target on a denied port (`upstream_port_denied`); invalid blocks, pools or policy fail the file (`invalid_policy`). The write boundary rechecks all of it.
- Every registry write bumps `policy.policy_revision` under the registry lock when callers, blocks, pools or deny ports change (`stampPolicyRevision`): the side-file `policy-revision.json` records it first, so a revision is never reissued, even after a fallback dropped the `policy` section. `AppliedPolicyRevision` reports a revision only while the stored policy is the one the daemon applied.
- The runtime fingerprint covers callers, pools, blocks and policy and is unchanged for a registry without them.
- Semantics: [../callerpolicy/CONTRACT.md](../callerpolicy/CONTRACT.md). Before reinstalling an older release, clear every schema 4 field until `registry check --json` shows schema ≤3.
