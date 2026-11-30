# Local access history

- `event.go`: typed event/writer schema (incremental v0.5 fields, schema 1), validated options, identity/address/path sanitization; reason/kind allowlist reuses `internal/callerpolicy/names.go`.
- `eventid.go`: worker-assigned monotonic ULID `event_id`, seeded from disk across restarts and clock rollback.
- `follow.go`: read-only best-effort tail across rotation; resume after `event_id`; `rotated`/`dropped` gap markers.
- `store.go`: bounded asynchronous queue, daily rotating JSONL, writer lock, crash recovery, eviction and health snapshots.
- `query.go`: read-only filters, compatible mixed-event summaries and all-match HTTP/subject-app/TCP traffic; `after_event_id` cursor pages after the authority filter and reports gaps.
- `query_traffic_test.go`, `testdata/`: shared consumer golden contract, filter/limit/authority isolation, raw-history preservation and empty/error controls.
- `sync_unix.go`, `sync_windows.go`: platform directory-sync boundary.
- `store_test.go`, `failure_test.go`, `special_unix_test.go`, `testmain_test.go`: privacy, filters, clock, retention/cap, queue/lifecycle, process crash and filesystem failures.

- `audit.go`: typed MCP and guest identifier/code sanitization.
- `lifecycle.go`: daemon-owned stable writer, initialization retry and missing-history windows.
- `audit_roundtrip_test.go`, `path_policy_test.go`, `lifecycle_test.go`: audit round-trips, mode/escape regression, failure/recovery and single-writer controls.

- `query_identity_test.go`: MCP nested identity and case-sensitive tag query regression.

- `query_receipt_test.go`: legacy MCP journal projection, scoped metadata and read-only history preservation.

- Health reads settle the metadata/open sequence and remain size-bounded; segment queries use shared-delete snapshot handles.

- `eventid_test.go`, `cursor_test.go`, `follow_test.go`, `testdata/mixed-*`: ID vectors/monotonicity, allowlist and no-request-content schema guard, v0.4/v0.5 mixed golden, cursor gaps, tail rotation/resume/replacement/drops.
