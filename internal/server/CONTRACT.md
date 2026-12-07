# internal/server — gateway, proxy, and supervision

## Gateway / Portal (`door`)

- Default: persistent home gateway; existing registry/node/runtime/ownership keeps mode.
- Private HTTP/file apps: stable routes, own nodes/URLs; PortalOnly opt-in.
- Tier 1 `serve`: empty `AuthKey`, no `AdvertiseTags`, `AuthURL` from `LocalClient.Status()`; `--json` returns `needs_login`.
- Tier 2 credentialed `serve`: per-service auth, tagged nodes, hot-reload on registry edits.

## Service flow (runtime)

1. `add`: write registry, verify/install supervision, wait for URL/enrollment.
2. Untagged nodes without credential; browser URL per fresh node until `Running`.
3. Optional `login` → Keychain; ACL mutation default-off (`--manage-acl`).
4. Credentialed `serve --daemon`: tagged nodes, watch restarts, ownership-safe cleanup.
5. `remove` + proved ownership for remote cleanup.

## HTTP health probes

- Default success: **200–399**, no redirect follow unless configured.
- `health.disabled: true` skips probing (`health.state: "disabled"`, `target_probe_skipped_disabled`); key expiry still runs.
- **499** `client_canceled` on caller abort; **`route_closed` / `node_closed`** on teardown.
- Access logs/metrics reflect probe outcomes without leaking secrets.

## HTTP transport, request limits & proxy gzip

- Outer TLS (`helloTrackingServer.ListenTLS`): ALPN `NextProtos: ["h2", "http/1.1"]` enables `net/http` `Serve` HTTP/2 multiplexing on app/gateway/portal/MCP listeners with HTTP/1.1 fallback/upgrades; Funnel keeps `tsnet`'s path; no h2c.
- Limits: **32 MiB** upload, **10s** header, **30s** upload read **inactivity** (no total duration cap; backend backpressure excluded), **60s** idle; per-service overrides (`unlimited` needs ack); response streams **uncapped** (`docs/sharing.md`).
- Proxy gzip (`proxy_gzip.go`): `>=512B` compressible MIME (excl. `text/event-stream`/binary) when `Accept-Encoding` allows `gzip`/`x-gzip` (`q=0`/malformed fail closed), no `Content-Encoding`/`Content-Range`/`Trailer`/`no-transform`, not `1xx`/`204`/`206`/`304`/`HEAD`/`CONNECT`/`Range`/Upgrade. Buffers `<=512B` (early flush→passthrough); sets `Content-Encoding: gzip` + deduped `Vary`, strips `Content-Length`/`Accept-Ranges`, weakens `ETag` (`W/`), keeps `Flusher`/`Hijacker`/`Unwrap` & status, no forged trailer on abort.

## Hot-reload and nodes

- Tag/ephemeral/control-URL edits restart affected nodes with fresh auth.
- Credential mode swaps and legacy `authkey` edits require full `serve` restart.

## Supervision invariants

- `daemon_supervision_unverified`: config may remain; inspect `doctor`, `install`, retry.
- Linux user unit may remain installed/retrying after setup failure.
- Windows: Task Scheduler sign-in autostart + crash backoff vs Startup fallback (no crash restart).
- `supervision.autostart_scope`: launchd/login vs systemd **boot** only with lingering (reported, never auto-enabled).

## Clock seam discipline (`serverNowFn`)

Normative: [CONTRACT-clock.md](CONTRACT-clock.md) (capture rule, 2030 clocks, sync reads, pinned behaviour).

## Caller policy

- Rules, blocks, route pools: [../callerpolicy/CONTRACT.md](../callerpolicy/CONTRACT.md).
- `runtime.json` `capabilities`: `callers`, `blocks`, `upstream_deny` (only initialized enforcement).
- Rules-mode passes `caller_gate.go` on app node/gateway; rule edits never restart nodes/routes (mode toggle does). Admitted requests (HTTP/1, HTTP/2, SSE, upgrade) stay tracked (`conn_track.go`) and end on revoke/expiry. `X-TSLink-*` goes only to local upstreams.

## SSE / MCP events stream

- Named events (`snapshot`, `update`, `keepalive`), no `retry:`, no `Last-Event-ID` replay (reconnect sends snapshot).
- `id:` is instance-global **`event_id`** (not `sequence`); dedupe on `event_id`; drop cache on `instance` change.
- `mcpLogsTailscaleURLPattern`: delimiter-separated host capability tokens are not redacted (`SECURITY.md`).

## Dependencies

- `tailscale.com` tsnet + LocalClient; REST v2 for ACL/devices/auth keys; fsnotify watch.
