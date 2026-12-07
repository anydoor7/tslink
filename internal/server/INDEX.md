# People sharing files

This index records the people sharing lifecycle implementation and regression tests in this directory. Other package files are described by the repository architecture guide.

- `guest_test.go`, `guest_timing_test.go`: composable healthy GET ownership, real held-flush refusal/recovery and unchanged 100ms writer budget. Stream and mutation fixtures release read ownership before actual writes and shutdown.

- [people.go](people.go)
- [people_review_regression_test.go](people_review_regression_test.go)
- [rereview_identity_test.go](rereview_identity_test.go): ported independent re-review fixtures.
- [review3_utf8_test.go](review3_utf8_test.go): complete-list or UTF-8 boundary regression evidence.
- `people_guest_gate_test.go`: Guest-gate private listener preserves unrelated-person access and still denies revoked people.

# Server health entry points

- `server.go`: node lifecycle and runtime snapshot publication; see repository `AGENTS.md` for the other server modules.
- `health.go`: backend scheduling, independent node-expiry refresh and monitor shutdown.
- `health_test.go`, `health_isolation_test.go`: monitor, event stream, worker isolation and causal published-observation progress during blocked notifier delivery.
- `regression_refused_target_test.go`, `regression_node_replacement_test.go`: reviewer target-safety and node-incarnation regressions.
- `regression_scheduler_test.go`, `regression_refresh_cost_test.go`, `regression_pool_test.go`, `health_pool_test.go`: scheduler budgets, retained reads, saturation/recovery, completed reads freeing their slot before delivery, and write-count regressions.
- `regression_snapshot_retry_test.go`, `regression_stream_aging_test.go`: failed snapshot retry and connected event-stream health aging regressions.

# Recipe proxy configuration checks

> **Purpose**: Recipe integration tests against the real reverse proxy.
> **Next**: `recipe_proxy_test.go` and `proxy_preserve_host_test.go`.
> **Boundary**: Server architecture is described in the repository `AGENTS.md`.

- `proxy_gzip.go`, `proxy_gzip_test.go`: transparent on-demand reverse-proxy gzip (`>=512B` probe, RFC 9110 `Accept-Encoding` `q=0`, SSE/WS/Range/204/304/binary bypass, `Vary`/`Content-Length`/weak `ETag`, `Flusher`/`Hijacker`/`Unwrap`, abort-safe pooled writers).
- `recipe_proxy_test.go`: real `NewProxyHandler` headers and Host/Origin-sensitive catalog settings; optional receipts for disposable upstream consumer validation.

This index covers the recipe integration tests. The repository AGENTS.md describes the server architecture.
- `proxy_preserve_host_test.go`: real HTTP/TLS Host forwarding, regenerated forwarded headers and hot-reload policy changes.

- `host_authority_test.go`: reviewer-derived real TLS, HTTP/1 absolute-form and HTTP/2 cross-node virtual-host regressions.
- `canonical_host_test.go`: trusted runtime name selection, normalization, missing-name refusal and recovery.

- `wave1_integration_test.go`: real proxy and health Host agreement, rename/refusal/recovery, snapshot health, request limits and immediate people revocation.

# Registry watcher reconciliation

- `server.go`, `server_test.go`: initial-sync in-flight target coalescing, newer-state supersession, failure/retry cleanup, and inner startup deadline assertions using virtual time.

- `registry_watcher_test.go`: periodic and overflow reconciliation with real registry files.
- `registry_watcher_active_removal_test.go`: active removal while another node enrolls.
- `registry_watcher_long_sync_test.go`: cancellation and callback joins during blocked startup.
- `registry_watcher_decision_test.go`: generation ordering and lossless pending rechecks.

- `wave1_round2_test.go`: lost-event recovery across health, Host, limits and people configuration.

- `request_limits_read_timer_test.go`: HTTP/2 upload timers, backend backpressure and stale callback isolation.

- Watcher fixtures stop and join their workers, then close file nodes before temporary directory cleanup on Windows.

- `duration_guest_policy_test.go`: first guest grant enforced by real HTTP proxy before invite history; restart/rollback latch.
# Access history

- `access_events.go`: HTTP completion events, connection-level Funnel identity, fresh authorization decisions/grants, async identity enrichment.
- `access_tcp.go`: connection open/close events and stream-byte counting.
- `access_events_test.go`: real tsnet-fake listeners for HTTP/file/Funnel/TCP, expiry, limits, privacy, health exclusion and saturation.

- `access_privacy_regression_test.go`: real listener encoded capability replay and path-mode controls.
- `access_lifecycle_regression_test.go`: active daemon init failure and existing-listener recovery.
# Home portal

- `app_access.go`: shared private app/portal authorization decision; F1 deadlines and tombstones, legacy rules and explicit owner/admin identities.
- `portal.go`: read-only HTML/JSON, trusted Host/Origin and CSP/cache headers; reserved access-request route.
- `portal_node.go`: independent tsnet lifecycle, bounded startup, retry and runtime observations.
- `portal_test.go`, `portal_node_test.go`: real HTTP/TLS listener, identity, expiry, isolation, headers and failure-path tests.
- `testdata/INDEX.md`: rendered HTML golden snapshots.

- `f5_review_test.go`: ported reviewer lifecycle/auth-error/TCP probes and real-handler browser artifacts.
- `portal_access_model_test.go`: service-type enforcement/disclosure, tagged/admin/tombstone and cancelled-generation checks.
- `enrollment_testbridge.go`: build-tagged bridge to the production enrollment loop; excluded from normal builds.
# Scoped MCP control plane

- `mcp_scopes_test.go`: WhoIs-bound expiry and real gateway reconciliation without changing other nodes.

- `mcp_scopes_boundary_test.go`: MCP transaction, identity and app attribution correctness tests.

# Browser guest links

- guest.go: trusted Funnel guest gate, bounded sessions/challenges, CSRF and source rate limits.
- guest_test.go: real HTTP/1 and HTTP/2 listener, revocation, expiry, PIN, isolation and privacy; healthy login owns its read-only window without spanning registry mutations.
- `guest_timing_test.go`: read budgets, real monitor counter-flush ownership, fixture shared-lock barriers and original-session recovery.

- `guest_unix_test.go`: owned FIFO, valid-target symlink and directory refusal windows with original-session TLS recovery.
- `guest_timing_test.go`: real TLS restore-event counter monitor ownership, bearer/session refusals and joined recovery.

- `guest_regression_test.go`: listener regressions for concurrency, stream lifecycle, credential routes and cookie parsing.
- `guest_lifecycle.go`: grant-scoped request and connection cancellation, counter flush and shutdown.
- `guest_pages.go`: generic recipient pages and language selection.

- `guest_ux_test.go`: generic pages, retry recovery, periodic and shutdown counters.
- `guest_idle_test.go`: idle SSE/HTTP2/WebSocket termination, including a separate revoke process.

- `guest_cleanup_test.go`: HTTP/1.1 and HTTP/2 aborted-stream, panic, timer and shutdown cleanup controls.
- `guest_proxy_cancel_test.go`: real backend admission before revocation, canceled pre-header response classification and post-revoke denial controls.
- `guest_counter_status.go`: counter persistence warnings for runtime status, with generic public messages.
- `guest_counter_status_test.go`: real registry publication failures, logs, status refresh and recovery.

# Access requests and phone onboarding

- `portal_requests.go`: WhoIs member gate, stateless CSRF, POST, F2 notification and F4 hook.
- `portal_requests_test.go`: real listener, command, webhook, SSE, partial body and lifecycle evidence.

- `portal_requests_regression_test.go`: labelled duration POSTs, app access during maintenance failure and browser fixtures.

- `wave2_integration_test.go`: portal guest request eligibility, private people enforcement, guest use/revoke audit.
- `people_test.go`: lifecycle durability waits for post-expiry reconciliation and joins the ticker before reading its registry file.
- `access_drain_timing_test.go`: synctest regression for joining a delayed writer before inspecting persisted events.
- `access_traffic_parity_test.go`: real gateway/app handler chains into one isolated writer; HTTP, denial, file, WebSocket and backend-error aggregation parity.
- `guest_timing_test.go`: real-file corruption and writer contention with virtual response bounds, original-session recovery, and bounded 503-only recovery probes.
- `app_node_owner_access_test.go`: the portal owner and admins reach a people-scoped app on its own node without a grant, with the gateway on or off; strangers and a tagged node carrying the owner login are refused.

# TLS handshake evidence

- `handshake_monitor.go`: per-listener handshake timing, error classification and per-app 10 s aggregated `tls.handshake.failed` / `tls.handshake.slow` records; counters are cumulative. The handshake is timed in `limitedTLSConn.HandshakeContext`, which `headerBudgetListener.prepare` calls for production TLS connections.
- Timeout split: `newHelloTrackingTLSListener` (used by `helloTrackingServer.ListenTLS`, which mirrors tsnet `ListenTLS`; `TestListenTLSMirrorMatchesTailscaleVersion` fails when go.mod moves off `tsnetMirrorVersion`) wraps each raw conn in a `helloConn` whose flag a `GetConfigForClient` hook sets when a ClientHello is parsed; no global state. `timeout_before_hello` = no ClientHello parsed within the budget (client/network did not deliver it, or TSLink was too starved to read it; not proof the server is innocent); `timeout_after_hello` = hello parsed, handshake unfinished; plain `timeout` = every connection to a Funnel-enabled app (untracked).
- `handshake_monitor_test.go`: classification table, fake-timer aggregation, teardown exclusion, and a real listener-chain test that failed handshakes yield exactly one record.
- `tls_http2_test.go`: outer TLS HTTP/2 ALPN (`NextProtos: ["h2", "http/1.1"]`) wiring guard, single-connection stream multiplexing, HTTP/1.1 fallback, proxy gzip, SSE streaming, WebSocket upgrade fallback, request limits, gateway/MCP listener chains, and MCP `/events` SSE idle survival across per-frame write deadlines.
- `conn_guard.go`: `remoteAddrString`, the nil-safe peer address every accepted-connection site uses (gonet returns a nil `RemoteAddr` once the endpoint is gone), and `recoverConnPanic`, deferred on each per-connection goroutine (header-budget prepare, gateway admission worker, TCP proxy handler and copy goroutines) so a panic drops one connection, logs `connection.panic_recovered` with the stack and running total, and frees the slot.
- `conn_panic_test.go`: injected panics in each per-connection goroutine; the process survives, the connection is closed, slots and WaitGroups are released and the listener keeps serving.
- `startup_priority_test.go`: a real reconciliation starts nodes by startup priority, keeps registry order without one, and still starts every service when the hint file is unreadable.
- `handshake_nil_remote_test.go`: W0072 regressions: a connection that dies during its TLS handshake (peer reset, expired budget) through the real capped and header-budget chain, the gateway admission path and the TCP access record, over a connection whose `RemoteAddr` turns nil like gonet's.

# Caller policy foundation

- `capabilities.go`: the capabilities this daemon advertises in runtime.json (`callers`) and its published instance ID.
- `caller_gate.go`: per-request attestation, the caller gate shared by app nodes and gateway routes, deadline timer and tick.
- `conn_track.go`: tracked admitted requests (HTTP/1, HTTP/2, SSE, upgrades), revocation, limiter slot release.
- `clock_highwater.go`: wall-clock highwater side-file.
- `caller_gate_test.go`, `caller_gateway_test.go`: negative matrix, headers, limits, expiry, revocation, upgrades on both entry paths.
- `caller_backend_diff_test.go`: escape paths through the real proxy to Go, Express, Starlette, a decoding forwarder and the file server.
- `caller_gate_bench_test.go`: worst-case rule benchmark and the `-caller-bench` 1k rps p99 budget.
- `capabilities_test.go`: no undefined or premature capability; snapshot instance; a newer registry schema closes only Funnel.
- [CONTRACT-clock.md](CONTRACT-clock.md): clock seam discipline, moved verbatim from CONTRACT.md.
