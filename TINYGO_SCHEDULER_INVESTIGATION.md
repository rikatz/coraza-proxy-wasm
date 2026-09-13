# TinyGo scheduler compilation investigation

Date: 2026-09-13

This investigation covers the build failure:

```text
/usr/lib/golang/src/time/sleep.go:182:2: attempted to start a goroutine without a scheduler
```

The target is Envoy Proxy-Wasm, so `scheduler=none` remains the required
target configuration. TinyGo 0.42.0 and Go 1.27.1 were used.

## Reproduction

The project was built with the current flags:

```sh
GOWORK=off "$HOME/bin/tinygo/bin/tinygo" build \
  -gc=custom -opt=2 -scheduler=none -target=wasip1 \
  '-tags=custommalloc nottinygc_envoy no_fs_access memoize_builders coraza.rule.multiphase_evaluation' \
  .
```

Result: failure in `time/sleep.go:182`.

The same project also fails with `-gc=precise` and without the custom GC
tags. Therefore `nottinygc` and the custom allocator are not sufficient
explanations for this compilation error.

## Tests performed

Each isolated probe used TinyGo 0.42.0, `target=wasip1`,
`scheduler=none`, and `gc=precise`, with a fresh TinyGo cache.

| Probe or change | Result | Meaning |
| --- | --- | --- |
| `context.Background()` | Pass | Context package import alone is safe. |
| `context.WithCancel()` | Fail at `context/context.go:523` | This API starts a goroutine. |
| `context.WithTimeout()` | Fail at context and `time/sleep.go:182` | Timeout contexts require the scheduler. |
| `time.AfterFunc()` | Fail at `time/sleep.go:182` | Direct timer trigger confirmed. |
| `mime/multipart` import | Pass | Import alone is safe. |
| `multipart.NewReader()` | Pass | Reader construction is safe. |
| `multipart.Reader.NextPart()` | Fail at `time/sleep.go:182` | Confirmed independent trigger. |
| `multipart.Reader.NextRawPart()` | Fail at `time/sleep.go:182` | Same trigger family. |
| `Part.Read()` after `NextPart()` | Fail at `time/sleep.go:182` | Part processing remains unsafe. |
| `crypto/md5`, `crypto/sha1`, `crypto/rand` isolated probes | Pass | These packages are not independently sufficient causes. |
| Coraza MD5/SHA1 diagnostic replacements | Still fails | Removing those transformations does not fix the project. |
| Coraza multipart source excluded | Still fails | Multipart is a cause, but not the only reachable cause. |
| Plugin `net/http` removal | Still fails | `net/http` is not the remaining cause. |
| `net/textproto`, `net.ParseIP` | Pass | These small networking paths are safe. |
| `net.SplitHostPort`, `net.JoinHostPort` | Pass | The plugin’s host parsing is not independently sufficient. |
| `os.Open`, direct `os.File.Read`, `ReadAt`, `Write` | Pass | Basic file calls are safe in isolation. |
| `fmt.Fprintln(os.Stdout, ...)` | Fail | Some formatted stdout paths reach the timer-bearing file/poll path. |
| `log.Print(...)` | Fail | Default logging has the same reachability problem. |
| `debuglog.Default()` | Fail | Its default `log.New(os.Stderr, ...)` path is unsafe. |
| `debuglog.DefaultWithPrinterFactory(...)` with the plugin-style custom factory | Pass | The plugin’s custom debug-log factory is not independently sufficient. |
| Coraza serial audit writer replaced with a no-op | Still fails | Coraza’s serial writer is not the sole remaining cause. |
| `sync.Once`, `sync.Pool`, `sync.WaitGroup` | Pass | These are not independently sufficient causes. |
| Full build with `gc=precise` | Fail | Not specific to custom GC/nottinygc. |
| `scheduler=tasks` | Fail in TinyGo internals (`state.pause`/`calleeSavedRegs`) | Not compatible with this TinyGo/Envoy build. |
| Full build with `scheduler=asyncify` | No result after about two minutes; interrupted | Not a demonstrated solution and unsuitable for the current Envoy target without a separate compatibility/performance evaluation. |

The diagnostic replacements and exclusions were made only in temporary
copies under `/tmp`; no Coraza dependency source was changed by them.

## Current interpretation

The error is a compile-time reachability failure, not evidence that a timer
has already fired at runtime. TinyGo rejects a reachable `go` statement when
the selected scheduler is `none`.

The strongest confirmed trigger is `multipart.Reader.NextPart()` and its
related part-reading path. However, excluding Coraza multipart processing
still leaves the full project failing. The investigation therefore requires
at least one additional trigger.

The relevant TinyGo WASI implementation contains this path:

```text
internal/poll/fd_wasip1.go:542 -> time.AfterFunc(...)
```

The same TinyGo source also contains timer/goroutine paths in `context`,
`net/pipe`, and `crypto/internal/sysrand`. The selected dependency graph
contains `os`, `net`, `time`, and `context`, but the current evidence does not
prove which application call makes the remaining `internal/poll` path
reachable.

The following have therefore been ruled out as the only explanation:

- `net/http` imports;
- Coraza MD5/SHA1 transformations;
- Coraza multipart processing alone;
- Coraza’s serial audit writer alone;
- `nottinygc`/custom GC alone;
- `net.SplitHostPort` and the small tested synchronization primitives;
- the plugin’s custom debug logger factory alone.

The next highest-value hypothesis is an application or dependency path that
uses an `os.File` through an interface or formatted/logging helper and reaches
TinyGo’s WASI poll implementation. The direct `fmt`/`log` probes make this a
more likely direction than further changes to Coraza transformations.

## Implementation plan

### Phase 1: finish isolation without changing production code

1. Keep `scheduler=none` and bisect the selected call graph with temporary
   build-tag replacements.
2. Trace `internal/poll/fd_wasip1.go` callers from selected `os`/WASI paths.
   Prioritize Coraza `resolveLogPath`, `BodyBuffer` file handling, audit-log
   initialization, and any SDK path that exposes `os.File` as `io.Writer`.
3. Build the project with each suspect path replaced by a no-op or a
   proxy-wasm logger, one change at a time. Record the first change that
   removes the error.
4. Only after the non-multipart trigger is identified, decide whether
   `multipart.NextPart` needs a TinyGo-specific parser replacement.

### Phase 2: smallest Envoy-compatible implementation

1. Retain TinyGo and `scheduler=none`; do not make `tasks` the production
   scheduler.
2. Remove or build-tag any unreachable timer/goroutine implementation from
   the Envoy variant.
3. Route diagnostics and audit output through the existing Proxy-Wasm logger
   rather than `os.Stdout`, `os.Stderr`, `log.Logger`, or file-backed writers.
4. If multipart remains a required trigger, replace only the required
   boundary/part iteration path with a bounded, allocation-conscious parser
   and preserve Coraza multipart semantics with focused tests.
5. Do not introduce a scheduler merely to make compilation pass: that would
   change Envoy execution semantics and may increase binary size and memory
   usage.

### Phase 3: acceptance gates

- exact TinyGo build with the production flags;
- Envoy Proxy-Wasm functional tests;
- multipart boundary, headers, repeated fields, file parts, limits, and
  malformed-input tests;
- binary size comparison;
- request throughput and latency comparison;
- repeated-request memory measurements and leak regression tests;
- verification that no reachable `time.AfterFunc`, `context.WithCancel`, or
  scheduler-dependent goroutine remains in the Envoy build.

## Status

The compilation issue is not yet fixed. Multipart is a confirmed trigger but
not the complete cause. The immediate implementation target is the remaining
WASI poll/file or logging reachability path; the production dependency and
allocator migration should remain separate from this diagnosis.
