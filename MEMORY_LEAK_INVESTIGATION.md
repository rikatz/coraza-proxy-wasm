# Memory Leak Investigation

## Current theory: pooled transaction retention

The primary memory-retention path is Coraza's transaction pool, used by the
TinyGo/WASM build. The retained object is larger than the request body alone:
it includes transaction buffers, maps, slices, and matched-rule state.

1. [`wasmplugin/plugin.go`](wasmplugin/plugin.go) creates one Coraza transaction
   per HTTP stream in `OnHttpRequestHeaders`.
2. `OnHttpStreamDone` calls `tx.Close()`.
3. Coraza's `Transaction.Close` returns the transaction to `WAF.txPool`.
4. `BodyBuffer.Reset` clears a `bytes.Buffer` but keeps its backing allocation.
5. The `tinygo` build tag selects Coraza's own `internal/sync/pool_tinygo.go`,
   which stores pooled transactions in a slice and has no purge operation.

The resulting retention chain is:

```text
WAF -> txPool.items -> Transaction -> BodyBuffer -> bytes.Buffer backing array
```

This means a large request can keep its request-body allocation reachable after
the request finishes. Sequential traffic retains the largest transaction seen;
concurrent traffic can retain one transaction per peak concurrency. The same
mechanism can retain capacity for response buffers, transformation caches,
variable collections, and other transaction-owned state.

## Evidence

- The plugin enables `no_fs_access`, so Coraza cannot spill request bodies to
  temporary files: [`magefiles/magefile.go`](magefiles/magefile.go).
- The plugin leaves Coraza's body limits at their defaults and explicitly notes
  that memory and body limits are equal for TinyGo:
  [`wasmplugin/plugin.go:125-134`](wasmplugin/plugin.go:125).
- Coraza's default request-body limit is 128 MiB:
  [`../coraza/internal/corazawaf/waf.go:327-334`](../coraza/internal/corazawaf/waf.go:327).
- `Transaction.Close` puts the transaction back into the pool:
  [`../coraza/internal/corazawaf/transaction.go:1663-1668`](../coraza/internal/corazawaf/transaction.go:1663).
- `BodyBuffer.Reset` calls `bytes.Buffer.Reset`, which preserves capacity:
  [`../coraza/internal/corazawaf/body_buffer.go:149-152`](../coraza/internal/corazawaf/body_buffer.go:149).
- Coraza's TinyGo-specific pool stores values in a slice and has no purge path:
  [`../coraza/internal/sync/pool_tinygo.go`](../coraza/internal/sync/pool_tinygo.go).
- `Transaction.Close` resets buffers and variables but returns the whole
  transaction to the pool; it does not discard every large slice/map before
  pooling it: [`../coraza/internal/corazawaf/transaction.go:1663-1695`](../coraza/internal/corazawaf/transaction.go:1663).
- `WAF.NewTransaction` reuses the pooled buffers and transaction maps, so their
  capacities survive until reuse or WAF destruction:
  [`../coraza/internal/corazawaf/waf.go:198-255`](../coraza/internal/corazawaf/waf.go:198).
- `matchedRules` is reset on checkout rather than on close, so an idle pooled
  transaction can retain its previous matched-rule data:
  [`../coraza/internal/corazawaf/waf.go:198-205`](../coraza/internal/corazawaf/waf.go:198).

## Additional investigated theories

### 1. Pooled transaction state beyond body buffers — confirmed adjacent mechanism

This is part of the primary theory, not a separate unbounded leak. Coraza's
pool retains the transaction object after `Close`, and `Close` only resets some
of its contents. A request with unusually large rule matches, maps, response
data, or transformation state can therefore raise the retained high-water mark
even when the request body is small.

Implementation candidates to test later:

- discard or bound pooled transactions whose buffers/maps exceed a size
  threshold;
- clear large slices and maps before putting a transaction into the pool; or
- disable transaction pooling for the TinyGo build and measure the trade-off.

The smallest useful proof is a heap profile after separate large-request,
large-response, and large-rule-match workloads. Do not implement all three
options without measuring; they have different CPU and allocation costs.

### 2. WAF memoization across reloads — conditional theory

Coraza's TinyGo memoizer is process-global and keeps compiled-pattern entries
until the owning WAF releases them. The plugin creates WAFs in `OnPluginStart`,
stores them in the plugin context, and never type-asserts Coraza's experimental
`WAFCloser` to call `WAF.Close()`.

This is bounded during one stable plugin lifetime because the loaded rules are
finite. It becomes a real leak if plugin/config contexts are recreated in the
same process while old WAFs remain registered with the memoizer. Investigate
this only if the deployment performs live reloads or creates many plugin
contexts.

Implementation candidate: close each WAF during the matching plugin teardown
or replacement path, using Coraza's `experimental.WAFCloser`. Verify that the
old plugin context is no longer serving transactions before releasing it.

### 3. Response interruption replacement — allocation/fragmentation theory

[`replaceResponseBodyWhenInterrupted`](wasmplugin/plugin.go:818) allocates a
new zero-filled slice with `bytes.Repeat` for the entire response-body size.
The response-body callback can invoke this repeatedly while an interrupted
response continues to produce callbacks. This can create large transient
allocations and allocator fragmentation, especially when response bodies are
large. It is not by itself proof of retained memory after the callback.

Validation: count calls and replacement sizes for interrupted responses, then
compare live heap and allocator high-water marks with the same responses that
complete normally.

Implementation candidate: avoid allocating a full replacement on every
callback, or reuse a bounded zero buffer if the Proxy-WASM API permits the
replacement semantics required here. Keep this separate from the confirmed
transaction-pool retention until profiling shows post-callback retention.

### 4. Stream teardown not reached — host-lifecycle theory

The plugin releases the transaction only in `OnHttpStreamDone`. There is no
secondary cleanup path in the plugin for an HTTP context that disappears
without that callback. The normal proxy test harness completes contexts through
the expected log/delete lifecycle, so the current tests do not prove that
aborted streams in the real host always reach `OnHttpStreamDone`.

Validation: exercise Envoy resets, local replies, upstream disconnects,
timeouts, and filter-chain removal while tracking active transactions and
memory. If any path skips stream completion, add cleanup at the lifecycle hook
that is guaranteed for that host rather than adding another periodic cleanup
mechanism.

### 5. Metrics map growth — low-priority theory

`wafMetrics.counters` is process-lifetime state, but the current keys are based
on configured rules, phases, labels, and configured authorities. The default
WAF does not use an arbitrary request host as a key. This can still be checked
under dynamic configuration, but the code does not support it as the leading
per-request leak explanation.

## Ruled down

`wafMetrics.counters` is process-lifetime state, but its keys are bounded by
configured rule IDs, phases, labels, and authorities. It can cause metric
cardinality growth during initialization/use, but it is not the likely
per-request leak.

`OnHttpStreamDone` does call `tx.Close`; the issue is that `Close` pools the
transaction rather than allowing its large buffers to become unreachable.

The additional code review did not prove an independent always-growing leak.
It found one confirmed expansion of the same pool-retention mechanism and three
conditional theories that require runtime/deployment evidence.

## Dependency upgrade assessment

The current `go.mod` declares Coraza v3.3.3, proxy-wasm-go-sdk v0.24.0,
coraza-wasilibs v0.2.0, and nottinygc v0.7.1. The local `replace` directive
currently makes builds use the neighboring Coraza checkout instead; that
checkout is newer than the declared version. Dependency changes should be
benchmarked as differential builds against the same traffic workload.

| Dependency or change | Leak-reduction potential | Finding |
| --- | --- | --- |
| Coraza v3.3.3 -> v3.7+ | Medium | Worth updating for later allocation/performance fixes, but current v3.7 still uses the TinyGo slice pool. It does not remove the primary retention mechanism. |
| TinyGo 0.34 -> newer | Low for the primary leak; possible allocator benefit | The compiler/runtime cannot remove Coraza's custom TinyGo pool. Newer TinyGo versions must also be validated with the custom GC, `nottinygc_envoy`, and the Envoy ABI. |
| TetrateLabs SDK -> official `proxy-wasm-go-sdk` | Highest potential, but a migration | The official SDK targets Go 1.24+ and native `GOOS=wasip1` builds, not TinyGo, and requires a compatible host such as Envoy 1.33+. This would remove the TinyGo/nottinygc runtime path and use Coraza's non-TinyGo pool, but it is not a drop-in dependency update. |
| nottinygc v0.7.1 -> newer | None currently available | v0.7.1 is the latest release and the repository is archived. It can improve allocator behavior/fragmentation, but it cannot release objects still reachable from Coraza's pool. |
| coraza-wasilibs v0.2.0 -> newer | None currently available; configuration matters | v0.2.0 is the latest release. With `memoize_builders`, its regex and Aho-Corasick builders use a process-global cache without an owner-release API. That is a conditional reload leak, not a per-request leak. |
| Disable `memoize_builders` | Medium for reload scenarios | This is a build-tag experiment, not a dependency update. It trades repeated rule compilation for bounded process memory and should be tested when WAFs/configurations are recreated. |

### Coraza upgrade

Upgrade Coraza independently of the runtime migration and rerun the retention
workload. The newer release contains allocation/performance improvements, but
the transaction pool remains. Also, `WAF.Close()` releases compiled-pattern
memoization only; it does not empty the transaction pool. The plugin still needs
an explicit WAF teardown path if plugin contexts are reloaded.

### TinyGo and nottinygc

Treat a TinyGo upgrade as a compatibility and allocator benchmark, not as the
primary fix. The project currently documents TinyGo 0.34.0 as required, while
the newer TinyGo releases include GC/runtime changes. Those changes may affect
fragmentation or collection cost, but they do not change Coraza's
`pool_tinygo.go` retention behavior. `nottinygc` is already at its final
published release and is archived, so there is no maintained upgrade path to
test there.

### Official Proxy-Wasm SDK

This is the strongest dependency-level experiment. The official SDK explicitly
targets the upstream Go compiler and Go 1.24+ WASI reactors, while the current
TetrateLabs SDK is archived and TinyGo-oriented. A native-Go build would select
Coraza's standard `sync.Pool` implementation rather than its TinyGo slice pool,
so garbage-collection cycles could make idle transactions unreachable. It
still may not return WebAssembly linear memory to Envoy, and it requires a
separate host-compatibility and binary-size/performance validation.

This should be treated as a migration branch with these gates:

1. Envoy/host supports the official SDK's required ABI and version.
2. The plugin and test imports/build commands are ported.
3. Coraza, coraza-wasilibs, and all rule/operator behavior pass the existing
   tests and Envoy integration tests.
4. The same memory workload shows lower live retained heap and acceptable
   request latency.

## Recommended dependency order

1. Remove the local `replace` only after pinning and testing a current Coraza
   release; compare it with the existing local checkout.
2. Test a build without `memoize_builders` if reloads are part of the scenario.
3. Prototype the official SDK/native-Go build if the deployment can require
   Envoy 1.33+; this has the highest chance of changing the pool behavior.
4. Test newer TinyGo versions only as a supporting allocator/runtime comparison.
5. Do not spend time looking for a nottinygc or coraza-wasilibs version bump as
   the fix; no maintained newer release exists for either path.

## Investigation order

1. Confirm pooled transaction retention with request-body, response-body, and
   rule-match size sweeps.
2. Repeat the test with multiple concurrent streams to measure retained pool
   cardinality.
3. If the deployment reloads plugins, inspect WAF memoizer ownership and WAF
   teardown.
4. If memory rises only on interrupted responses, measure replacement calls and
   transient allocation size.
5. If active transactions remain after resets or disconnects, investigate the
   host lifecycle before changing Coraza pooling.

## Validation experiment

Build with `MEMSTATS=true`, then compare these cases:

1. Send normal small requests and record `Sys`/`HeapSys`.
2. Send one large request with request-body inspection enabled.
3. Finish the stream and send many small requests.
4. Compare memory after the large request with a run that never sends it.

Expected result: memory remains near the post-large-request high-water mark,
because the pooled transaction retains its body-buffer capacity.

No implementation changes have been made as part of this investigation. The
items above are candidate implementations to evaluate after the measurements,
not changes already applied.
