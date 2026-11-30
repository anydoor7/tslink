# People sharing files

- `install_startup_budget_darwin_test.go`: shared post-bootstrap deadline regressions for GUI installation, user fallback and canceled-call restoration with slow or blocked kickstart.

- `command_context_test.go`: direct Cobra handler context initialization and exact cleanup isolation controls.

This index records the people sharing lifecycle implementation and regression tests in this directory. Other package files are described by the repository architecture guide.

- [people.go](people.go)
- [people_invites.go](people_invites.go)
- [mcp_people.go](mcp_people.go)
- [people_identity_test.go](people_identity_test.go)
- [people_invites_test.go](people_invites_test.go)
- [people_review_regression_test.go](people_review_regression_test.go)
- [rereview_adversarial_test.go](rereview_adversarial_test.go): ported independent re-review fixtures.
- [review3_boundary_test.go](review3_boundary_test.go): complete-list or UTF-8 boundary regression evidence.
- [review3_input_test.go](review3_input_test.go): complete-list or UTF-8 boundary regression evidence.
- `people_guest_gate_test.go`: Member/guest add and people-add preservation across ordinary and guest-gated Funnel.

# Health CLI entry points

- `health.go`: health formatting, configuration flags and durable alert journal reads.
- `status.go`: runtime observations and durable event projection; see repository `AGENTS.md` for the other CLI commands.
- `health_test.go`: CLI, MCP, event stream and doctor health projections.
- `callers.go`: `tslink callers list|set|add|clear|mode|forget-node` and the callers_list/set/clear MCP tools; every write through the capability gate, audited.
- `callers_test.go`: round trip, clear never widens, `--ack-widen` refusals, legacy tag migration, capability gate, MCP role scoping, access explain caller what-if.
- `limits_set.go`: `tslink limits set` and the limits_set MCP tool: in-place request-limit change under the portal-owner authority, works on guest-gated apps.
- `limits_set_test.go`: limits set keeps every other byte (gated app with health and preserve-host, remote portal-only app), unlimited acknowledgement, reset to defaults, TCP and unknown-app refusals.
- `status_registry_read_test.go`: deterministic registry removal, reorder and replacement health regressions for command and read-only status.
- `regression_stale_alerts_test.go`: newer durable events and journal errors survive stale runtime snapshots.
- `regression_doctor_journal_test.go`: doctor journal authority and monitor-warning projections.

# Application recipe additions

This index records the app recipe additions; the CLI manifest describes the complete command tree.

- `apps.go`: `apps list/detect/share`, recipe plans, safe registry writes and the `add --recipe` adapter.
- `apps_mcp.go`: app discovery and recipe MCP schemas, annotations and handlers.
- `apps_test.go`: recipe CLI/MCP and registry/safety contract tests.
- `apps_adoption_test.go`: tentative registration adoption, creator rollback, compare failures and read-only preview regressions.
- `add.go`, `mcp.go`, `manifest.go`: thin integration with existing command, tool and manifest registries.

- `preserve_host_test.go`: CLI/MCP overrides, Host policy conflict reuse, registry-backed status/list/access projections.

# Wave-1 integration

- `wave1_integration_test.go`: recipe health/limits overrides, people scope and reuse, combined conflict diagnostics, CLI/MCP projections and doctor canonical Host business probes.

# Windows supervision additions

- [builtin_supervisor_windows.go](builtin_supervisor_windows.go): supervisor state reads via `atomicfile.OpenSharedRead`; writes replace one prepared temp via `atomicfile.ReplaceFile` (POSIX semantics) with a one-second sharing-error retry.
- [builtin_supervisor_windows_test.go](builtin_supervisor_windows_test.go): fail-closed records, concurrent readers, held-snapshot replacement without retry, bounded stall and real process lifecycle.
- [serve_shutdown_other.go](serve_shutdown_other.go)
- [serve_shutdown_windows.go](serve_shutdown_windows.go)
- [service_manager_guard_windows_test.go](service_manager_guard_windows_test.go)
- [windows_scheduler_native_test.go](windows_scheduler_native_test.go)
- [windows_supervision_regression_test.go](windows_supervision_regression_test.go)
- [windows_task.go](windows_task.go)
- [windows_task_com_test.go](windows_task_com_test.go)
- [windows_task_test.go](windows_task_test.go)

- `wave1_round2_test.go`: scheduler installation schemas with recipe, Host and request-limit contracts.

- `json_test.go`: concurrently drains captured CLI output; `wave1_round2_test.go` covers output larger than the OS pipe buffer.

# Unified lifetime additions

- `extend.go`: JSON-only per-app person/Funnel deadline changes and synchronous post-save event hook.
- `mcp_durations.go`: lifetime suggestions and extend tool registry/schema.
- `durations_test.go`: CLI/MCP, policy configuration and captured clock evidence.

- `duration_public_default_test.go`: compiled CLI private-to-public default and legacy controls.
- `duration_guest_atomic_test.go`: deterministic first-invitation interleaving through hermetic REST.
- `duration_entrypaths_test.go`: compiled dry-run, MCP add and share/recipe/extend posture controls.
# Help output

- `help_nested_test.go`: compiled-binary help for every command in three spellings (`--help`, `-h`, `help <cmd>`), and `tslink mcp --help` tool list equal to the `mcpToolDefinitions` registry.

# Access history commands

- `access_log.go`: access log/path CLI, read-only access_log/access_summary MCP tools and schemas, health formatting.
- `access_log_config.go`: validated global CLI option set/get.
- `access_log_test.go`: CLI/envelope, MCP read-only protocol, shared traffic golden/schema/scope checks, direct-app reasons, filters, strict configuration and doctor health.

- `access_runtime_test.go`: current-instance status/doctor health, stale-state refusal and path mode commands.
# Home portal commands

- `portal.go`: enable/disable CLI and shared MCP actions; exact status view.
- `mcp_portal.go`: tool schemas, annotations and registry entries.
- `portal_test.go`: CLI/MCP, status, doctor and people-guide contract tests.

- `f5_review_test.go`: independent enrollment regressions, production readiness/handoff cleanup, portal-only status and real-file failure cases.
- `auth_handoff_read_unix.go`, `auth_handoff_read_windows.go`: bounded regular-file handoff reads; Unix nonblocking/no-follow open.
- `portal_handoff_unix_test.go`: real pending-offer cancellation after FIFO/symlink replacement.
- `pending_enrollment_test.go`: reviewer-derived HTTP polling and multi-node pending/terminal controls (`enrollmenttest` tag).
- `auth_handoff_multi_test.go`: legacy migration, per-node replacement, concurrent files, exact retirement, write failures and complete status projections.
# Scoped MCP permissions

- `mcp_scopes.go`: shared tool authorization, output filtering, reduced stdio launch and owner audit CLI.
- `mcp_scoped_results.go`: reduced-role doctor/status/health/list result types, derived `withheld` lists and the output schemas advertised to reduced roles.
- `mcp_scopes_test.go`: complete role/tool/app matrix, real HTTP and stdio sessions, audit and expiry probes.
- `mcp_scoped_doctor_withheld_test.go`: reduced `doctor`/`status`/`health`/`list` never report a hidden value as zero; hidden fields are absent and named in `withheld`.
- `mcp_scoped_doctor_daemon_states_test.go`: reduced doctor daemon fields against the real owner doctor in every daemon state (running, absent, supervisor-held, foreign PID, zero services).
- `mcp_scoped_reads_parity_test.go`: reduced status authorization equals the owner status reader's decision (portal-only route, registry global failure).
- `mcp_scoped_results_test.go`: pinned `withheld` lists and reused owner type paths; per-role output schemas in `tools/list`.

- `mcp_scopes_boundary_test.go`: MCP transaction, identity and app attribution correctness tests.

- `mcp_install_darwin_test.go`, `mcp_install_linux_test.go`, `mcp_install_windows_test.go`: real MCP/bootstrap/definition paths with fake manager boundaries and active/expired/cancelled controls.
- `mcp_manager_context_test.go`: real bounded subprocess cancellation and expiry probes.
- `service_manager_context_test.go`: context seam adapter retaining the service-manager guard restoration check.
- `supervision_unix.go`: checked Unix manager query adapter and caller-context command adapter.
- `bootstrap_queries_unix_test.go`, `bootstrap_queries_windows_test.go`: caller session checks at query boundaries with active, expired and cancelled controls.
- `bootstrap_query_process_test.go`: cancellation after a real query subprocess reports readiness.
- `bootstrap_inspection_test.go`: existing definitions, installer inspection and supervision context propagation.
- `bootstrap_install_context_darwin_test.go`, `bootstrap_install_context_linux_test.go`: isolated prior-definition inspection adapters.

- `read_manager_context_test.go`: ported shared-read session, subprocess cancellation and setup error-code fixtures; bounded compensation provenance; additional list, URL, share and event snapshot callers.
- `manager_inventory_test.go`: all-platform AST inventory and transitive MCP manager context checks, with explicit compensation and CLI classifications.

# Browser guest links

- guest.go: owner guest CRUD, explicit bearer disclosure and stdin PIN.
- guest_status.go: active grant views and Funnel/expiry diagnosis.
- mcp_guests.go: owner-only tool registry and schemas.
- guest_test.go: CLI/MCP masking, policy and diagnosis controls.

- `guest_human_test.go`: human summaries and readable recipient expiry.
- `guest_gateway_route_test.go`: first guest link on a fresh gateway install removes the default route only with a running own node (human, JSON, MCP), refusals for routes others depend on (gateway-only admins included), no route removal without node evidence, bounded URL wait, nothing re-routes a gated app (add refused, names limits set), compiled-binary sequence with isolated HOME, hints never repeat a credentialed target, people refusal on a gated app, recipe request-limit default.
- `guest_second_link_test.go`: second, replacement and concurrent `--print-link` while the guest Funnel gate is up (runtime-built `public_https` snapshots), unready and stale-snapshot refusals with the rerun hint, people list URL of a grant on a later-gated app, and the open-Funnel conflict.

# Access requests and phone onboarding

- `people_qr.go`: phone guides, safe terminal/PNG QR output and explicit bearer consent.
- `people_qr_test.go, people_qr_unix_test.go`: independent decoding, command and file failure evidence.
- `requests.go`: owner CLI/actions, terminal filtering and F4 post-decision hook.
- `requests_test.go`: compiled CLI, MCP listener owner checks and durable decisions.
- `mcp_requests.go`: owner-only request tool schemas and annotations.

- `portal_authority_test.go`: remote authority denial, local recovery and retryable request-inbox controls.

- `requests_authority_test.go`: ported reviewer authority restoration and in-flight owner replacement probes.
- `people_authority_test.go`: real HTTP MCP owner/admin/ordinary mutation matrix and compiled local recovery.

- `wave2_integration_test.go`: real MCP role/app boundaries, owner approval, shared lifetimes and lifecycle audit integration.
- `share_registered_name_test.go`: real registry collisions and reuse through CLI JSON and MCP wire output, including both enrollment paths and the required name schema.

- Auth handoff readers preserve regular-file/size checks while using shared Windows reads and common replacement settling.

- `windows_scheduler_native_test.go`: migration/install readiness uses synctest so filesystem latency cannot consume the fixture's 20 ms settle budget.

# Human console output

- `human_output.go`: Windows ASCII status markers and help rendering without changing JSON metadata.
- `human_output_test.go`: platform decisions, unchanged format arguments and help metadata/writer controls.

# macOS LaunchAgent startup

- `install_kickstart_darwin_test.go`: pending-job startup, GUI/user-domain ordering, previous-job restoration and kickstart failure diagnostics with fake launchctl calls.

# MCP display metadata

- [mcp_titles.go](mcp_titles.go): shared human-readable titles for every registered tool.
- [mcp_tool_annotations_test.go](mcp_tool_annotations_test.go): wire-level title and safety-hint coverage and behavior checks.

- `grant_access_test.go`: unified authorization matrix and explicit member/runtime command fixtures.
- `add_allow_lifetime_test.go`: `add --allow` and MCP add/share allow recipients are permanent unless `--for`/`--until` limits them, re-adds never move an existing grant, `people add` keeps 24h, and a binding that expires never mints a permanent grant; the first guest invitation after a membership change keeps a permanent grant for an unrestricted owner, refuses an expiring binding, and still enforces the guest maximum.
- `add_without_allow_test.go`: the access `add NAME --proxy P` leaves without `--allow` with the gateway on, turned off, and on a registry without a portal.
- `invite_device_lifetime_test.go`: `invite device` and MCP `invite_device` give a grant they create no expiry, keep an allow-listed person permanent, never move or revive an existing grant, and never mint a permanent grant under a binding that expires; after a member becomes an outsider the first invitation keeps a permanent grant for an unrestricted owner, refuses an expiring binding, and still enforces the guest maximum.

- `startup.go`: `tslink startup list` / `tslink startup set <service> <priority>`; `startup_test.go` drives both through the root command.

# Caller-policy capability gate

- `capability_gate.go`: refuses schema 4 writes a running daemon cannot enforce; holds the daemon PID lock across check and write.
- `capability_gate_test.go`: decision table, missing-capability naming, and daemon startup ordered after the gated write.
