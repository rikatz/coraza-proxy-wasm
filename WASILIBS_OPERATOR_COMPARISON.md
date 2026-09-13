# `coraza-wasilibs` vs. Coraza built-in operators in TinyGo/WASI Envoy

## Recommendation

Do **not** remove `github.com/corazawaf/coraza-wasilibs` in production as a
mechanical dependency cleanup. It is technically removable: Coraza v3 already
registers built-in `@rx`, `@pm`, `@detectSQLi`, and `@detectXSS`; this plugin
overwrites those factories only when its TinyGo-only `operators.Register()`
runs. But a removal must be validated by an A/B build and Envoy workload test.

The strongest reason to retain wasilibs is likely TinyGo throughput for complex
regexes and libinjection. The strongest reason to remove it is its added
native-code footprint and allocation domain. Upstream supplies no benchmark of
the exact combination used here: TinyGo-compiled WASI module, Envoy's V8
runtime, this allocation setup, and this ruleset.

`@detectSQLi` is the first operator worth testing without wasilibs. The
wasilibs aggregate `Register()` deliberately does not enable that replacement
because it was not found to outperform Coraza's default, although the
underlying library separately claims a TinyGo/WASM benefit. That conflict is
precisely why the result must be measured in this plugin.

## What this repository selects

The production build uses `tinygo build -target=wasip1 -scheduler=none
-gc=custom` and the `custommalloc`, `nottinygc_envoy`, `no_fs_access`, and
`memoize_builders` tags ([build definition](magefiles/magefile.go)). Envoy then
loads the resulting module with `envoy.wasm.runtime.v8`
([FTW configuration](ftw/envoy-config.yaml)).

Under the `tinygo` tag, [`internal/operators/operators.go`](internal/operators/operators.go)
calls `RegisterRX`, `RegisterPM`, `RegisterSQLi`, and `RegisterXSS`. Coraza's
plugin registration API explicitly overwrites an existing factory
([v3.3.3 source](https://github.com/corazawaf/coraza/blob/v3.3.3/experimental/plugins/operators.go)).
Therefore the active operators are wasilibs implementations, not Coraza's
built-ins. With those calls absent, the built-ins are already registered by
their package `init` functions.

## Implementation comparison

| Operator | Current wasilibs v0.2.0 | Coraza v3.3.3 built-in | TinyGo/WASI implication |
| --- | --- | --- | --- |
| `@rx` | `go-re2`: C++ RE2 | Go `regexp`, plus `binaryregexp` for non-UTF-8 patterns | The high-value performance candidate, but also the largest semantic and allocation change. |
| `@pm` | `go-aho-corasick` | `petar-dambovaliev/aho-corasick` | Both configure a case-insensitive DFA matcher; upstream WAF-level evidence does not establish a material advantage for the WASI version. |
| `@detectSQLi` | C libinjection through `go-libinjection` | `corazawaf/libinjection-go` | The package's own aggregate registration omits it for lack of a measured win. Test this drop first. |
| `@detectXSS` | C libinjection through `go-libinjection` | `corazawaf/libinjection-go` | The underlying library claims a TinyGo/WASM advantage, but publishes no Envoy/V8 measurement. |

Source: [wasilibs registrations](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/wasilibs.go),
[RX](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/rx.go),
[PM](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/pm.go),
[SQLi](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/sqli.go),
[XSS](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/xss.go), and
Coraza [RX](https://github.com/corazawaf/coraza/blob/v3.3.3/internal/operators/rx.go),
[PM](https://github.com/corazawaf/coraza/blob/v3.3.3/internal/operators/pm.go),
[SQLi](https://github.com/corazawaf/coraza/blob/v3.3.3/internal/operators/detect_sqli.go),
and [XSS](https://github.com/corazawaf/coraza/blob/v3.3.3/internal/operators/detect_xss.go).

## Why wasilibs exists, and how it links in TinyGo

wasilibs exists to substitute implementations compiled from C, C++, or Rust
for pure-Go operators. Its README says this generally improves performance at
the cost of slightly higher memory, and explicitly advises consumers to
benchmark their own use case ([README](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/README.md)).

The README's statement that the libraries normally run through wazero is not
the TinyGo path. Under `tinygo.wasm`, each underlying package selects source
that links its prebuilt native library into the outer plugin using TinyGo's C
link directives:

- [go-re2 link directive](https://github.com/wasilibs/go-re2/blob/v1.6.0/init_tinygowasm.go)
  links `cre2`, `re2`, C++, and compiler runtime libraries.
- [go-aho-corasick link directive](https://github.com/wasilibs/go-aho-corasick/blob/v0.6.0/init_tinygowasm.go)
  links `aho_corasick`.
- [go-libinjection link directive](https://github.com/wasilibs/go-libinjection/blob/v0.5.0/init_tinygowasm.go)
  links `injection`.

This is why the dependency is relevant to the existing `custommalloc`/
`nottinygc` environment: the replacement operators call native allocation
APIs in the same module memory. It is not a second WASM module interpreted by
wazero inside Envoy on this code path.

## Performance evidence and limits

There is a credible motivation, especially for `@rx`:

- `go-re2` says TinyGo's standard `regexp` is very slow and can fail to compile
  some expressions; it reports major wins on larger CRS-style POST bodies, but
  slower results for small inputs ([v1.6.0 README](https://github.com/wasilibs/go-re2/blob/v1.6.0/README.md)).
- `go-libinjection` says its TinyGo/WASM path should perform significantly
  better; its published non-TinyGo numbers show SQLi can be slower while XSS
  can be faster ([v0.5.0 README](https://github.com/wasilibs/go-libinjection/blob/v0.5.0/README.md)).
- `go-aho-corasick`'s CRS-style WAF benchmark reports results within noise and
  says the workload is dominated by regex rather than `@pm`
  ([v0.6.0 README](https://github.com/wasilibs/go-aho-corasick/blob/v0.6.0/README.md)).

Those are not deployment evidence. wasilibs v0.2.0's benchmark workflow runs
`go run mage.go wafbenchall`, with no TinyGo build, WASI target, Envoy process,
or V8 runtime ([workflow](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/.github/workflows/bench.yaml)).
The library's README likewise warns that runner performance is unstable. Coraza
v3.3.3 does run its own built-ins under TinyGo in CI, but at TinyGo 0.33 and
not through this plugin's Envoy integration
([workflow](https://github.com/corazawaf/coraza/blob/v3.3.3/.github/workflows/tinygo.yml)).

Functional equivalence also needs testing. `go-re2` documents differences from
Go `regexp`, notably handling of invalid UTF-8, while Coraza deliberately has
a `binaryregexp` fallback for arbitrary bytes. CRS/FTW plus the deployment's
own rules are the required compatibility oracle.

## Memory findings

wasilibs adds linked native code and native matcher state, so a smaller binary
and lower baseline memory after removal are plausible; upstream's only direct
overall memory claim is "slightly higher memory." No upstream source provides
an Envoy RSS, WASM-page, or binary-size comparison for these two configurations.

More importantly, removal is **not** a standalone fix for unbounded reload
retention. This build enables `memoize_builders`; wasilibs caches compiled RX
and PM builders in a process-global `sync.Map`
([source](https://github.com/corazawaf/coraza-wasilibs/blob/v0.2.0/internal/memoize/nosync.go)).
Coraza v3.3.3's built-ins use the same global-cache pattern, and its README
explicitly warns that live reload can retain old objects until process exit
([memoize source](https://github.com/corazawaf/coraza/blob/v3.3.3/internal/memoize/nosync.go),
[warning](https://github.com/corazawaf/coraza/blob/v3.3.3/internal/memoize/README.md)).

Thus a wasilibs removal changes the retained object type and removes native
matcher state, but it does not remove the global-cache mechanism. Measure it
independently from the `memoize_builders` investigation.

## Required validation before dropping

Compare the current build with a built-in-operator build, holding TinyGo,
`-target=wasip1`, GC/allocator, Envoy image, rules, and traffic fixed. Run the
existing Envoy FTW suite, then a sustained representative workload and a
reconfiguration/reload loop. Record:

1. FTW and local-rule match/deny results, including invalid UTF-8 and capture
   groups for `@rx`.
2. Module size, Envoy module-load/startup time, and request latency/throughput.
3. WASM memory pages and Envoy process RSS at startup, steady state, and after
   each reload; also record whether memory plateaus after traffic stops.

Stage the test by returning `@detectSQLi` to Coraza first, then `@pm`, and
leave `@rx` and `@detectXSS` for their own A/B comparisons. Remove the full
dependency only if all four built-ins meet the project's compatibility and
performance SLOs. The source evidence supports this experiment; it does not
support declaring the drop safe beforehand.
