# Memory-retention fix plan

## Decision

Fix the two proven strong-reference roots, in dependency order:

1. Coraza's TinyGo transaction pool must not retain completed transactions.
2. `coraza-wasilibs` must use Coraza's WAF-owned memoizer instead of its
   process-global `memoize_builders` cache.
3. Coraza Proxy WASM must retire replaced WAFs only after their active
   transactions finish, then call `experimental.WAFCloser.Close`.

Do not combine this work with a TinyGo upgrade, a Proxy-WASM SDK migration,
metric changes, or response-interruption changes. They are separate
performance/compatibility investigations, not fixes for the reference roots.

## Non-negotiable behaviour

- A completed TinyGo transaction is not reachable through `WAF.txPool`.
- A compiled WASI regex or `@pm` matcher is released when the last WAF that
  owns it is retired.
- A WAF selected by an already-started HTTP stream stays usable until that
  stream calls `OnHttpStreamDone`.
- Native-Go Coraza retains the existing `sync.Pool` behaviour.
- The shipped recommended Proxy-WASM configuration remains bounded at its configured
  128 KiB request-memory and 512 KiB response limits; no body-limit increase
  is part of this work.

## Phase 1 — Coraza: remove the TinyGo pool root

Repository: `coraza`

1. Add TinyGo-specific tests in `internal/sync` that prove a value passed to
   `Pool.Put` is not returned by a subsequent `Pool.Get`.

2. Change only `internal/sync/pool_tinygo.go`:

   - remove the `pool []interface{}` field;
   - make `Get` always call `new`;
   - make `Put` a no-op.

   Keep the `Pool` interface unchanged. The standard build continues to use
   `pool_std.go` and `sync.Pool`.

3. Add a Coraza transaction test under the `tinygo` tag: close a transaction,
   retain no application reference to it, then create a second transaction and
   verify it is a fresh transaction. Exercise request and response body
   buffers before close so this guards the actual retention path.

4. Run the Coraza unit suite for both normal Go and TinyGo. Benchmark the
   standard Coraza workload before/after, but do not reintroduce a pool merely
   to recover a small allocation benchmark win.

Completion criterion: in a TinyGo build, `Transaction.Close` cannot leave a
strong path from `WAF` to the completed transaction or either body buffer.

Rationale: a pool-size cap still retains the largest body seen by each pooled
transaction. A non-retaining TinyGo pool is the smallest complete repair.

## Phase 2 — coraza-wasilibs: make compiled matchers WAF-owned

Repository: `coraza-wasilibs`

1. Raise the minimum Coraza dependency to the release from Phase 1 (at least
   v3.7.0 is required for `plugintypes.OperatorOptions.Memoizer`). Align the
   Go version with that Coraza release.

2. Replace the two uses of the package-global cache:

   - `rx.go:newRX`
   - `pm.go:newPM`

   Both factories receive `options.Memoizer`; use it when non-nil and compile
   directly when nil. Add one small unexported helper for that fallback.

3. Use type-and-option-safe keys in the shared Coraza memoizer, for example:

   - `wasilibs:rx:re2:<pattern>`
   - `wasilibs:rx:latin1:<pattern>`
   - `wasilibs:pm:dfa:<lowercase dictionary>`

   This prevents collision with Coraza's own operators and between matcher
   implementations.

4. Delete `internal/memoize/` and remove the `memoize_builders` build-tag
   behaviour from `coraza-wasilibs`; it is replaced by Coraza's owner-aware
   memoizer. Do not add another global cache.

5. Add unit tests with a counting `plugintypes.Memoizer` that prove `newRX`
   and `newPM` delegate to the supplied memoizer, use distinct keys, and
   compile successfully with a nil memoizer. Add an integration test using
   two WAFs with a shared matcher: closing one owner preserves the other;
   closing the final owner releases the entry.

Completion criterion: no `coraza-wasilibs` process-global map retains a
compiled matcher after its owning WAF is closed.

## Phase 3 — Coraza Proxy WASM: WAF retirement and safe reloads

Repository: `coraza-proxy-wasm`

1. Update `go.mod` and `go.sum` to the Phase 1 Coraza release and Phase 2
   `coraza-wasilibs` release. Preserve the existing networking-incubator
   replacements if those releases use the same module paths.

2. Remove `memoize_builders` from `magefiles/magefile.go`. It is no longer
   needed once WASI operators use `OperatorOptions.Memoizer`.

3. Replace value-copying WAF selection with a small internal WAF handle in
   `wasmplugin/plugin.go`:

   - `wafMap` stores `*managedWAF` values and protects selection/replacement
     with a mutex;
   - `managedWAF` contains the `coraza.WAF`, an active-transaction count, and
     a retired flag;
   - `OnHttpRequestHeaders` acquires the selected handle before creating its
     transaction and stores that handle on `httpContext`;
   - `OnHttpStreamDone` closes the transaction, clears `ctx.tx`, then releases
     the handle exactly once;
   - a released retired handle with zero active transactions is closed through
     `experimental.WAFCloser` outside the mutex.

4. Make `NewHttpContext` hold a pointer to the plugin's `wafMap`, not a copy.
   A ruleset reload then affects only streams that have not yet selected a WAF;
   an already-selected transaction keeps its handle.

5. Change the ruleset-cache replacement path to atomically install a new
   default handle and retire the old one. Never call `WAF.Close` immediately
   after swapping: an existing HTTP context may still hold the old handle.

6. Implement `corazaPlugin.OnPluginDone` to retire every distinct configured
   handle and close each quiescent handle. The SDK calls this before deleting
   the plugin context. Deduplicate WAFs shared by multiple authority keys.

7. Keep `OnHttpStreamDone` idempotent by setting `ctx.tx` and its handle to
   nil after release. This prevents a duplicate lifecycle callback from
   returning one transaction to Coraza twice.

Completion criterion: a reload with active streams keeps the old WAF alive
only until its final stream completes; every retired WAF then gets exactly one
`Close` call.

## Phase 4 — regression coverage and release gates

1. Fix the profiling benchmark in `wasmplugin/plugin_test.go` so every loop
   calls `CompleteHttpContext(contextID)`. Keep a separate, explicitly named
   test only if it intentionally models an unclosed stream.

2. Add WASM-plugin tests for:

   - normal stream completion closes and releases exactly once;
   - reload while a stream is active defers old-WAF close until stream done;
   - reload with no active stream closes the old WAF immediately;
   - plugin shutdown retires all unique WAF handles once;
   - static per-authority WAF selection remains unchanged.

   Use a private close callback on `managedWAF` only if necessary to observe
   close calls in unit tests; do not expose a new public connector API.

3. Build the actual artifact with TinyGo 0.34 and the normal tags plus
   `MEMSTATS=true`. A native `wasmplugin.test` profile is not evidence for the
   TinyGo pool because it selects `pool_std.go`.

4. Run these completed-stream workloads against the same artifact:

   - small request/response baseline;
   - request bodies up to the configured in-memory limit;
   - response bodies up to the response limit;
   - peak-concurrency sweep;
   - repeated unique-ruleset reloads containing unique `@rx` and `@pm` values.

   Judge the fix by stable live allocation/reuse after the workload reaches a
   steady state, not by expecting WebAssembly linear memory (`Sys`) to shrink.

5. Required gates before merging the Proxy-WASM update:

   - `go test ./...` with the repository's supported Go toolchain;
   - TinyGo build with the normal build tags;
   - Coraza and coraza-wasilibs release tests from Phases 1 and 2;
   - existing Envoy/FTW integration suite;
   - before/after latency and allocation comparison under the same workload.

## Landing order

1. Land and release Coraza's non-retaining TinyGo pool.
2. Land and release the coraza-wasilibs migration to `OperatorOptions.Memoizer`.
3. Update Proxy WASM dependencies, remove `memoize_builders`, and land the
   ref-counted WAF retirement lifecycle.
4. Roll out behind the existing deployment configuration; monitor memory by
   completed-stream count, reload count, and allocator/live-heap trend.

## Explicitly deferred

- Reworking `replaceResponseBodyWhenInterrupted`: it creates transient large
  allocations but is not a demonstrated retained-reference root.
- TinyGo, `nottinygc`, or Proxy-WASM SDK upgrades: benchmark separately after
  this repair; none removes the two current roots by itself.
- New body-limit configuration: the shipped recommended configuration already
  bounds request buffering to 128 KiB without filesystem access.
