# Dependency Migration Plan

## Purpose

This plan evaluates dependency and toolchain migration separately from the
memory-leak investigation. It does not assume that an upgrade fixes the leak.
Every candidate must be compared using the same request mix, rules, host, and
memory measurements.

## Platform constraint

The production artifact must remain a TinyGo-compiled Proxy-Wasm module for
Envoy. The native Go/WASI path is therefore a deferred reference path, not a
production migration target: it may be useful for comparison, but its binary
size and runtime characteristics do not satisfy the current Envoy constraint.

## Current baseline

The repository currently declares:

- Coraza `v3.3.3` resolved from the module cache;
- TinyGo `0.34.0`, `-gc=custom`, `custommalloc`, and `nottinygc_envoy`;
- TetrateLabs `proxy-wasm-go-sdk v0.24.0`;
- `coraza-wasilibs v0.2.0`, registered only from the TinyGo operator path;
- `nottinygc v0.7.1`, imported only by `init_tinygo.go`;
- Coraza's `memoize_builders` build tag.

The current build therefore combines the TinyGo compiler/runtime, the custom
allocator/GC, WASI operator libraries, and the TinyGo-specific Coraza
transaction pool. These are separate variables and must not be changed in one
undifferentiated upgrade.

## Replacement assessment

### `coraza-wasilibs`

`coraza-wasilibs v0.2.0` is the latest published release. No maintained,
drop-in successor was found.

It is technically removable in the TinyGo artifact: Coraza already registers
built-in `@rx`, `@pm`, `@detectSQLi`, and `@detectXSS`; this repository's
TinyGo-only `operators.Register` call overwrites those factories with wasilibs
versions. Envoy does not require the dependency.

It must not be removed as mechanical cleanup. The dependency links C, C++, and
Rust-derived matcher implementations into the outer TinyGo module, whereas
Coraza uses pure-Go `regexp`, Aho-Corasick, and libinjection implementations.
The historical reason for the replacement was out-of-bounds failures compiling
some CRS regexes in the 2022 WASM path. The current wasilibs performance claims
are useful motivation, but their benchmark is host-Go/wazero rather than this
TinyGo/WASI module in Envoy V8.

The operator removal order is:

1. **`@detectSQLi`:** first candidate. wasilibs' aggregate `Register` omits it
   because it did not demonstrate an advantage, although this repository calls
   `RegisterSQLi` explicitly.
2. **`@pm`:** second candidate. Compare the linked matcher with Coraza's
   pure-Go Aho-Corasick implementation.
3. **`@detectXSS`:** isolate after `@pm`; preserve the existing behavior until
   the Envoy measurement establishes its value.
4. **`@rx`:** final and highest-risk candidate. It changes from linked C++ RE2
   to Go `regexp` plus Coraza's arbitrary-byte fallback; run all CRS/FTW and
   invalid-UTF-8/capture tests.

Keep the WASI implementations for every operator that has not individually
passed the functional, Envoy, binary-size, memory, and performance gates.

Source: [`coraza-wasilibs releases`](https://github.com/corazawaf/coraza-wasilibs/releases),
[`wasilibs README`](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/README.md),
[`wasilibs benchmark workflow`](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/.github/workflows/bench.yaml),
[`TinyGo operator registration`](internal/operators/operators.go), and
[`Coraza v3.3.3 operators`](https://github.com/corazawaf/coraza/tree/v3.3.3/internal/operators).

The detailed source comparison and Envoy measurement procedure is in
[`WASILIBS_OPERATOR_COMPARISON.md`](WASILIBS_OPERATOR_COMPARISON.md).

Memory note: with the current `memoize_builders` tag, both wasilibs and Coraza
v3.3.3 use a process-global cache of compiled regexes and Aho-Corasick
matchers. Removing wasilibs changes the retained objects but does not eliminate
reload retention. Measure memoization independently. A current Coraza upgrade
can improve this because its built-in memoizer supports owner release through
`WAF.Close`; wasilibs does not participate in that lifecycle.

The underlying libraries are not an aggregate replacement for
`coraza-wasilibs`. They should be considered only after the runtime path is
chosen:

- `wasilibs/go-re2` has newer native-Go releases but explicitly retired TinyGo
  support; do not upgrade it independently in the current TinyGo artifact
  ([releases](https://github.com/wasilibs/go-re2/releases)).
- `wasilibs/go-aho-corasick` and `wasilibs/go-libinjection` remain possible
  direct components, but replacing the aggregate package would require owning
  the operator registration and compatibility surface.
- Prefer Coraza's built-in operators over creating a new aggregate package when
  an individual TinyGo comparison passes; do not replace wasilibs with a new
  operator bundle.

### `nottinygc`

`nottinygc v0.7.1` is the latest release and the repository is archived. There
is no maintained drop-in replacement in the same role.

The candidates are:

1. **First TinyGo candidate:** test TinyGo `-gc=precise` with its default
   allocator. TinyGo 0.42's `wasip1` target defaults to `precise`, making this
   the cleanest TinyGo baseline after removing `nottinygc`.
2. **Second TinyGo candidate:** test TinyGo `-gc=boehm` with its default
   allocator. This is an integrated, maintained TinyGo option and the closest
   replacement for the current `nottinygc`/BDWGC setup. It must be built as a
   separate artifact and validated against Envoy's WASI ABI.
3. **Secondary TinyGo comparison:** test `-gc=conservative` only if precise and
   Boehm are unsuitable. It is a comparison point, not the default choice.
4. **Do not use:** TinyGo `-gc=leaking`; it never frees memory and is intended
   only for short-lived programs.

Source: [`nottinygc archive and README`](https://github.com/wasilibs/nottinygc),
[`nottinygc releases`](https://github.com/wasilibs/nottinygc/releases),
[`TinyGo 0.42 release`](https://github.com/tinygo-org/tinygo/releases/tag/v0.42.0),
[`TinyGo 0.42 wasip1 target`](https://github.com/tinygo-org/tinygo/blob/v0.42.0/targets/wasip1.json),
[`TinyGo Boehm support`](https://github.com/tinygo-org/tinygo/releases/tag/v0.38.0),
[`TinyGo GC options`](https://tinygo.org/docs/reference/usage/important-options/).

Local verification with TinyGo 0.42 confirms that both `gc=precise` and
`gc=boehm` are accepted for `wasip1` with `scheduler=none`. A full plugin and
minimal compile probe was blocked before application code by an import cycle
in the installed TinyGo/Go standard-library toolchain, so Envoy loading remains
an acceptance gate rather than a claim made from this probe alone.

## Migration tracks

### Track A — stabilize the existing TinyGo artifact

This track preserves the current host and SDK integration. It is the quickest
way to reduce dependency age and establish a clean comparison point.

#### A1. Establish a reproducible baseline

- Record the resolved Coraza version and pin any candidate upgrade to an exact
  release or commit.
- Record WASM size, build flags, Envoy version, rule-set revision, startup
  memory, steady-state memory, request latency, and throughput.
- Run unit, WASM, Envoy, and FTW tests before changing dependencies.

#### A2. Update Coraza independently

- Test a current Coraza v3 release against the existing TinyGo build.
- Keep `coraza-wasilibs`, `nottinygc`, SDK, and build flags unchanged for this
  comparison.
- Verify transaction-pool behavior, rule semantics, and all operator tests.
- Do not use an unpinned local `replace` while comparing artifacts.

Coraza releases contain allocation/performance improvements, but current
Coraza still has a TinyGo-specific transaction pool. This step is valuable for
maintenance and performance, not a confirmed leak fix.

#### A3. Test memoization as a separate build variant

- Build once with `memoize_builders` and once without it.
- Exercise repeated WAF/plugin configuration creation if reloads are part of
  production.
- Measure compiled-rule memory, startup time, and request latency.
- In the current Coraza and wasilibs versions, treat memoization as
  process-global and non-evicting. Keep it only when a stable configuration
  demonstrably plateaus; disable it for the reload experiment if retained
  memory is the dominant constraint.
- Re-evaluate the build tag after upgrading Coraza: current releases use the
  owner-aware memoizer and `coraza.no_memoize` opt-out instead.

#### A4. Test replacement candidates independently

Create six isolated variants, each based on the exact baseline artifact:

- **SQLi operator variant:** omit only `RegisterSQLi`; use Coraza's built-in
  `@detectSQLi`.
- **PM operator variant:** omit only `RegisterPM`; use Coraza's built-in
  `@pm` and `@pmFromFile`.
- **XSS operator variant:** omit only `RegisterXSS`; use Coraza's built-in
  `@detectXSS`.
- **RX operator variant:** omit only `RegisterRX`; use Coraza's built-in
  `@rx` and arbitrary-byte fallback.
- **Precise runtime variant:** remove `-gc=custom`, `custommalloc`,
  `nottinygc_envoy`, and the blank `nottinygc` import; build with TinyGo
  `-gc=precise`.
- **Boehm runtime variant:** use the same removal, but build with TinyGo
  `-gc=boehm`.

Do not combine these variants until each passes the baseline tests. The first
four isolate operator behavior; the final two isolate allocator and GC behavior.
For each operator variant, run Envoy FTW plus the deployment rules, sustained
large-body traffic, and reloads. Record module size, module-load/startup time,
latency/throughput, linear-memory pages, and Envoy RSS. Inspect WASM imports,
linear-memory growth, and Envoy startup for each runtime variant because
`nottinygc_envoy` previously supplied host-specific ABI workarounds.

#### A5. Decide whether to keep Track A

Keep Track A only if it meets the memory and performance targets without
introducing operator incompatibilities or unacceptable WASM growth. Use its
measurements to choose between the precise and Boehm TinyGo artifacts; keep the
native-Go track deferred unless the platform constraint changes.

### Track B — deferred native-Go reference path

This is a platform comparison only, not an Envoy production migration under the
current constraints. The official SDK targets Go `1.24+`, native `GOOS=wasip1`
builds, and a host such as Envoy `1.33+`; it is not a drop-in replacement for
the archived TetrateLabs TinyGo SDK. Keep this track separate from the TinyGo
artifact and do not use it to justify removing the Envoy-compatible path.

Source: [`official Proxy-Wasm Go SDK`](https://github.com/proxy-wasm/proxy-wasm-go-sdk),
[`archived TetrateLabs SDK`](https://github.com/tetratelabs/proxy-wasm-go-sdk).

#### B1. Create a migration branch and compatibility matrix

Record supported combinations for:

- Go version;
- official SDK commit/version;
- Envoy version and runtime;
- Coraza version;
- rule-set version; and
- host configuration.

The existing TinyGo artifact remains the rollback artifact throughout this
track.

#### B2. Port the SDK boundary first

- Replace TetrateLabs imports in production code, tests, lifecycle tests, and
  audit/logging helpers.
- Port `proxytest` usage or replace it with the official SDK's test harness.
- Preserve the existing HTTP callbacks and transaction-close lifecycle before
  changing application logic.
- Build with the official SDK's native WASI command (`GOOS=wasip1`,
  `GOARCH=wasm`, `-buildmode=c-shared`) and validate the generated ABI with the
  target Envoy.

#### B3. Remove TinyGo-only dependencies from the native artifact

The native artifact should remove:

- TinyGo version checks and TinyGo build flags;
- `init_tinygo.go` and its `nottinygc` import;
- `custommalloc` and `nottinygc_envoy` tags;
- the TinyGo-only `coraza-wasilibs` registration; and
- the `coraza-wasilibs` and `nottinygc` module requirements if no other target
  uses them.

Coraza's native operator implementations should provide the operator behavior
in this artifact. Confirm that all rules used by the project, especially CRS
rules using `@rx`, `@pm`, `@detectSQLi`, and `@detectXSS`, behave identically.

#### B4. Validate host and lifecycle behavior

- Run the full unit and integration suite.
- Run Envoy end-to-end tests on every supported host version.
- Exercise resets, local replies, timeouts, upstream failures, trailers, and
  plugin reloads.
- Verify that `OnHttpStreamDone` and WAF teardown remain reachable on every
  supported lifecycle path.

#### B5. Compare memory correctly

Compare both live allocation and host-visible memory. A native runtime may make
idle objects collectible while the WebAssembly linear-memory high-water mark
still remains reserved. Treat lower live heap, lower retained transaction state,
and acceptable host RSS as separate acceptance signals.

## Acceptance gates

No migration candidate is accepted unless it passes all applicable gates:

1. Existing functional, WASM, Envoy, and FTW tests pass.
2. Operator behavior matches the baseline for the project's rules and CRS.
3. The artifact loads on every supported Envoy/host combination.
4. No increase in active transactions or missed teardown callbacks appears in
   lifecycle tests.
5. Memory is measured after small traffic, large request bodies, large response
   bodies, concurrent streams, interrupted responses, and reloads.
6. Build size, startup time, latency, and throughput remain within agreed
   limits.
7. The old TinyGo artifact can be restored without reverting application-rule
   changes.

## Recommended order

1. Freeze a baseline using the resolved Coraza version and current build flags.
2. Test a current Coraza release alone.
3. Test `memoize_builders` enabled/disabled for reload scenarios.
4. Return only `@detectSQLi` to Coraza's built-in implementation.
5. Return only `@pm` and `@pmFromFile` to Coraza's built-in implementation.
6. Return only `@detectXSS` to Coraza's built-in implementation.
7. Return only `@rx` to Coraza's built-in implementation.
8. Remove `coraza-wasilibs` only if every individual operator experiment
   passes the Envoy acceptance gates.
9. Test TinyGo `gc=precise` without `nottinygc`.
10. Test TinyGo `gc=boehm` without `nottinygc`.
11. Use the official SDK/native-Go artifact only as a deferred reference
   comparison, if its larger artifact and runtime remain useful to measure.
12. Choose the long-term TinyGo artifact only after the same workload and Envoy
   host matrix produces comparable measurements.

This plan intentionally leaves the leak investigation unchanged. Any fix to
Coraza transaction pooling, WAF teardown, response replacement, or stream
cleanup should be tracked and validated separately from these dependency
migrations.
