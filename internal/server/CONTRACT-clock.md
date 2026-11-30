# internal/server — clock seam discipline

Moved verbatim from [CONTRACT.md](CONTRACT.md); normative for `internal/server`.

## Clock seam discipline (`serverNowFn`)

Package-level test seam in `internal/server`.

- **Capture rule**: read `serverNowFn` on the goroutine that spawns work and pass the value down; goroutines that can outlive their caller must **never** read the package seam directly (`t.Cleanup` restores it → data race). Applies to accept loop in `startNodeLocked`, lifecycle ticker, and event stream (`eventStateCache.nowFn`, `mcpEventStream.nowFn` captured once in `newMCPEventsHandler`).
- **Far-from-wall-time rule**: tests inject clocks in **2030** so passes cannot coincide with `time.Now()`.
- **Sync reads**: `Run`, `syncNodes`, `recordOwnedNodeWithBackoff`, `startNodeLocked` read within `Run`'s call tree; tests that start `Run` on a goroutine join it without stubbing the seam.
- **Pinned behaviour**: `TestMCPEventsHandlerCapturesTheClockAtConstruction` swaps seam after construction; frames still use pre-swap clock.
