# internal/server — gateway, proxy, and supervision

## Gateway / Portal (`door`)

- Default: persistent home gateway; existing registry/node/runtime/ownership keeps mode.
- Private HTTP/file apps: stable routes, own nodes/URLs; PortalOnly opt-in.
- Tier 1 `serve`: empty `AuthKey`, no `AdvertiseTags`, interactive `AuthURL` from `LocalClient.Status()`; `--json` returns `needs_login`.
- Tier 2 credentialed `serve`: per-service auth, tagged nodes, hot-reload on registry changes.

## Service flow (runtime)

1. `add`: write registry, verify/install supervision, wait for URL or enrollment.
2. Untagged nodes without credential; browser URL per fresh node until `Running`.
3. Optional `login` → Keychain; ACL mutation default-off (`--manage-acl`).
4. Credentialed `serve --daemon`: tagged nodes, registry watch restarts, ownership-safe stale cleanup.
5. `remove` + proved ownership for remote cleanup.

## HTTP health probes

- Default success: **200–399**, no redirect follow unless configured.
- `health.disabled: true` skips daemon/`doctor` probing (`health.state: "disabled"`, `target_probe_skipped_disabled`); key expiry checks still run.
- **499** `client_canceled` on caller abort; **`route_closed` / `node_closed`** on teardown.
- Access logs and supervision metrics reflect probe outcomes without leaking secrets.

## HTTP request limits & proxy gzip

- Limits: **32 MiB** upload cap, **10s** header timeout, **30s** upload read **inactivity** (no total duration cap; backend backpressure excluded), **60s** keep-alive idle; per-service `request_limits`/flags override (`unlimited` needs ack); response streams/downloads **uncapped** (`docs/sharing.md`).
- Transparent proxy gzip (`proxy_gzip.go`): on-demand gzip for `>= 512B` compressible MIME (excl. `text/event-stream` & binary/pre-compressed) when `Accept-Encoding` allows `gzip`/`x-gzip` (`q=0`/malformed fail closed), no upstream `Content-Encoding`/`Content-Range`/`Trailer`/`no-transform`, not `1xx`/`204`/`206`/`304`, not `HEAD`/`CONNECT`/`Range`/Upgrade. Buffers `<= 512B` (early flush commits passthrough); sets `Content-Encoding: gzip` + deduped `Vary: Accept-Encoding`, strips `Content-Length`/`Accept-Ranges`, weakens strong `ETag` (`W/`), preserves `Flusher`/`Hijacker`/`Unwrap`, preserves buffered status and never forges trailer on abort.

## Hot-reload and nodes

- Tag/ephemeral/control-URL changes restart affected nodes with fresh per-service auth.
- Credential mode swaps and legacy `authkey` changes require full `serve` restart.

## Supervision invariants

- `daemon_supervision_unverified`: config may remain; inspect `doctor`, `install`, retry.
- Linux user unit may remain installed and retrying after setup failure.
- Windows: task scheduler sign-in autostart + crash backoff vs Startup fallback (no crash restart).
- `supervision.autostart_scope`: launchd/login vs systemd **boot** only with lingering (reported, never auto-enabled).

## Clock seam discipline (`serverNowFn`)

Normative: [CONTRACT-clock.md](CONTRACT-clock.md) (capture rule, 2030 test clocks, sync reads, pinned behaviour).

## Caller policy

- Rules, blocks, route pools: [../callerpolicy/CONTRACT.md](../callerpolicy/CONTRACT.md).
- `runtime.json` `capabilities`: `callers`, `blocks`, `upstream_deny` (only initialized enforcement).
- Rules-mode services pass `caller_gate.go` on app node and gateway alike; rule edits never restart nodes/routes (mode toggle does). Admitted requests (HTTP/1, HTTP/2, SSE, upgrade) stay tracked (`conn_track.go`) and end on revoke/expiry. `X-TSLink-*` headers go only to local upstreams.

## SSE / MCP events stream

- Named events only (`snapshot`, `update`, `keepalive`), no `retry:`, no `Last-Event-ID` replay (reconnect sends full snapshot).
- `id:` is instance-global **`event_id`** (not `sequence`); dedupe on `event_id`; drop cache on `instance` change.
- `mcpLogsTailscaleURLPattern`: delimiter-separated capability tokens from host are not redacted (`SECURITY.md`).

## Dependencies

- `tailscale.com` tsnet + LocalClient; REST v2 for ACL/devices/auth keys; fsnotify registry watch.
