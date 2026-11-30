# internal/server — gateway, proxy, and supervision

## Gateway / Portal (`door`)

- Default install: persistent home gateway; existing registry/node/runtime/ownership state keeps its mode.
- Private HTTP/file apps: stable routes, own nodes/URLs; PortalOnly opt-in.
- Tier 1 `serve` (no stored credential): empty `AuthKey`, no `AdvertiseTags`, interactive `AuthURL` from `LocalClient.Status()`; `--json` returns `needs_login` immediately.
- Tier 2 credentialed serve: per-service auth material, tagged nodes, hot-reload on registry changes.

## Service flow (runtime)

1. `add` writes registry, verifies/installs supervision, waits for URL or enrollment.
2. Untagged nodes per service when no credential; browser URL per fresh node until `Running`.
3. Optional `login` → Keychain; ACL mutation default-off (`--manage-acl`).
4. Credentialed `serve --daemon`: tagged nodes, registry watch restarts; ownership-safe stale cleanup when permitted.
5. `remove` + proved ownership for remote cleanup.

## HTTP health probes

- Default success: **200–399**, no redirect follow unless configured.
- Per-service `health.disabled: true` skips active daemon and `doctor` backend probing (reporting `health.state: "disabled"` and `target_probe_skipped_disabled` info); node key expiry checks still run.
- **499** `client_canceled` when caller aborts.
- **`route_closed` / `node_closed`**: route or node torn down (documented stable semantics).
- Access logs and supervision metrics must reflect probe outcome without leaking secrets.

## HTTP request limits (defaults)

- **32 MiB** upload cap, **10s** header timeout, **30s** upload read **inactivity** (no total body duration cap; backend backpressure excluded), **60s** keep-alive idle.
- Per-service `request_limits` and add/share flags override; `unlimited` requires explicit acknowledgement.
- Response streams and download sizes are **uncapped** (`docs/sharing.md`).

## Hot-reload and nodes

- Tag/ephemeral/control-URL changes restart affected nodes with fresh per-service auth.
- Credential mode swaps and legacy `authkey` file changes require full `serve` restart.

## Supervision invariants

- `daemon_supervision_unverified`: config may remain; inspect `doctor`, `install`, retry.
- Linux user unit may remain installed and retrying after setup failure.
- Windows: task scheduler sign-in autostart + crash backoff vs Startup fallback (no crash restart).
- `supervision.autostart_scope`: launchd/login vs systemd **boot** only with lingering (reported, never auto-enabled).

## Clock seam discipline (`serverNowFn`)

Normative: [CONTRACT-clock.md](CONTRACT-clock.md) (capture rule, 2030 test clocks, sync reads, pinned behaviour).

## Caller policy

- Machine-caller authorization, blocks, route pools and their invariants: [../callerpolicy/CONTRACT.md](../callerpolicy/CONTRACT.md) (normative here).
- `runtime.json` `capabilities` lists only enforcement this daemon has fully initialized: `callers` in this build.
- Rules-mode services pass the caller gate on the app node and the gateway route alike (`caller_gate.go`); rule edits never restart a node or rebuild a route; entering or leaving rules mode does both. Every admitted request (HTTP/1, HTTP/2, SSE, upgrade) is tracked until it ends (`conn_track.go`); a rule change or deadline reclassifies and ends the ones no longer admitted. `X-TSLink-*` caller headers go only to local upstreams.

## SSE / MCP events stream

- Named events only: `snapshot`, `update`, `keepalive` — never default `message` / `onmessage`.
- No `retry:` field; no `Last-Event-ID` replay (reconnect gets full snapshot).
- `id:` is instance-global **`event_id`** (distinct from per-stream `sequence`); dedupe on `event_id`; drop cached state when `instance` changes.
- `mcpLogsTailscaleURLPattern`: delimiter-separated capability tokens from host are not redacted (`SECURITY.md`).

## Dependencies (pinned intent)

- `tailscale.com` tsnet + LocalClient; REST v2 for ACL/devices/auth keys; fsnotify registry watch.
