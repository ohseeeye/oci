# ocibench

`ocibench` is a benchmark harness and CLI (`cmd/ocibench`) for OCI-compatible container registries.

It can benchmark:
- **Any remote OCI Distribution Spec registry** over HTTP (Go or non-Go) via `ociclient`.
- **Any in-process `oci.Registry` implementation** (such as `ocimem`, `ocilayout`, or `ocisqlite`) directly from Go.
- **An in-process `ociserver` + `ocimem`** (the default `-target builtin` for quick smoke checks).

The package uses only the Go standard library at runtime.

## Quick start

List available scenarios:

```sh
go run ./cmd/ocibench list
```

Run a quick smoke check against the built-in in-process `ociserver` + `ocimem` (the default when `-target` is omitted, with pprof and `/debug/vars` automatically enabled):

```sh
go run ./cmd/ocibench run -duration 5s -out results/builtin
```

Run against any OCI registry (no pprof required — measures client-side throughput, latency percentiles, and errors):

```sh
go run ./cmd/ocibench run -target http://localhost:5000 -concurrency 8 -duration 10s -out results/registry
```

Run against a Go registry with pprof/expvar or Prometheus metrics exposed (e.g. CNCF Distribution's `http.debug.addr`):

```sh
go run ./cmd/ocibench run \
  -target http://localhost:5000 \
  -pprof http://localhost:5001 \
  -concurrency 8 \
  -duration 10s \
  -out results/baseline
```

Compare two benchmark runs (shows ops/s, latency, and—when both runs captured runtime stats—server-side allocation/GC deltas plus `go tool pprof -diff_base` commands):

```sh
go run ./cmd/ocibench compare results/baseline/summary.json results/candidate/summary.json
```

## Built-in scenarios

Each scenario runs in three distinct phases: **Seed** (prepares deterministic fixtures outside the timed window), **Warmup** (unmeasured steady-state ramp), and **Measure** (timed concurrent execution).

| Scenario | Category | OCI operations | Seeded state | What it stresses |
| --- | --- | --- | --- | --- |
| `push-blob-small` | Write | `PushBlob` (monolithic) | Pre-allocated 4 KiB per-worker buffers | Upload session overhead, request routing, small-object metadata writes |
| `push-blob-large` | Write | `PushBlob` (monolithic) | Pre-allocated 1 MiB (`-blob-size`) per-worker buffers | Streaming ingest throughput, SHA-256 hashing, storage write bandwidth |
| `push-blob-chunked` | Write | `PushBlobChunked` (`Write` + `Commit`) | Pre-allocated 1 MiB (`-blob-size`) buffers, 256 KiB chunks | Chunked `PATCH` upload state management, range handling, commit path |
| `push-manifest` | Write | `PushManifest` (unique tags) | Seeded config + 4 KiB layer blob | Manifest parsing/validation, digest verification, tag index writes |
| `pull-blob-hot` | Read | `GetBlob` | Single 256 KiB blob | Concurrent read contention on a single hot object, response streaming |
| `pull-blob-cold` | Read | `GetBlob` | 64 distinct 64 KiB blobs | Multi-object read fan-out, storage lookup and cache behavior |
| `pull-manifest-hot` | Read | `GetTag` | Single tagged manifest | Tag resolution + manifest read hot path |
| `pull-manifest-digest` | Read | `GetManifest` | Single untagged manifest | Direct digest-addressed manifest read path |
| `resolve-blob` | Read | `ResolveBlob` (`HEAD`) | Single 4 KiB blob | Blob existence checks (heavily exercised before pushes and mounts) |
| `resolve-tag` | Read | `ResolveTag` (`HEAD`) | Single tagged manifest | Lightweight tag/manifest metadata resolution |
| `tag-list` | List | `Tags` (full iteration) | 200 tags (`-tag-count`) | Tag enumeration, sorting, and pagination overhead |
| `referrers` | List | `Referrers` (full iteration) | Subject manifest + 16 referrers (`-referrer-count`) | OCI 1.1 referrers index lookup and response serialization |
| `mixed` | Blend | 50% `GetTag`, 25% `GetBlob`, 15% `ResolveTag`, 5% `Tags`, 5% `PushManifest` | Config, 256 KiB layer, up to 50 tags | Realistic read-heavy registry mix and reader/writer lock contention |

Run a subset with `-scenarios`:

```sh
go run ./cmd/ocibench run -target http://localhost:5000 -scenarios resolve-blob,pull-manifest-digest,referrers
```

## Profiling and server runtime metrics

Passing `-pprof <url>` attaches a `PprofProfiler` synchronized to each scenario's **Measure** window (excluding Seed and Warmup):

- **Server-side Go runtime stats** (`B/op`, `allocs/op`, GC cycles, GC pause time, end-of-window heap and goroutine count) are diffed from `/debug/vars` (`expvar`), with automatic fallback to Prometheus Go metrics at `/metrics`.
- **Profiles** saved under `<out>/profiles/<scenario>/` when `-out` is set:
  - `cpu.pprof` (captured concurrently across the measurement window)
  - `allocs_before.pprof` and `allocs.pprof` (for `go tool pprof -diff_base`)
  - `heap.pprof`, `goroutine.pprof`, `mutex.pprof`
  - `metrics_before.prom` and `metrics_after.prom` (when `/metrics` is available)
- **Non-Go or pprof-less registries:** Omit `-pprof` to collect client-side metrics only. If `-pprof` is provided against a server missing some endpoints, `404` responses are skipped gracefully without failing the benchmark.

## CLI reference

### `ocibench run`

| Flag | Default | Description |
| --- | --- | --- |
| `-target` | `builtin` | Registry URL (`http://localhost:5000`, `localhost:5000`) or `builtin` for in-process `ociserver` + `ocimem` |
| `-pprof` | `""` | Optional pprof / expvar / Prometheus metrics base URL |
| `-scenarios` | `all` | Comma-separated scenario names or `all` |
| `-concurrency` | `8` | Number of concurrent worker goroutines |
| `-duration` | `10s` | Steady-state measurement duration per scenario |
| `-warmup` | `2s` | Unmeasured warmup duration per scenario (negative disables warmup) |
| `-blob-size` | `1048576` | Blob size in bytes for `push-blob-large` and `push-blob-chunked` |
| `-tag-count` | `200` | Number of tags seeded for `tag-list` |
| `-referrer-count` | `16` | Number of referrer manifests seeded for `referrers` |
| `-out` | `""` | Output directory for `summary.json` and captured profiles |
| `-repo-prefix` | `ocibench` | Repository prefix for generated benchmark data |
| `-seed` | `42` | Deterministic PRNG seed for fixture generation |
| `-insecure` | `false` | Use HTTP instead of HTTPS (auto-enabled for `http://`, `localhost`, `127.0.0.1`) |

### `ocibench compare`

```sh
ocibench compare <baseline-summary.json> <candidate-summary.json>
```

## Go library usage

```go
runner, err := ocibench.NewRunner(ocibench.Config{
	Target:      ocimem.New(),
	TargetName:  "ocimem",
	Concurrency: 8,
	Duration:    5 * time.Second,
	Warmup:      1 * time.Second,
})
if err != nil {
	return err
}

scenarios, err := ocibench.ScenariosByName(ocibench.ScenarioOptions{}, []string{"pull-blob-hot", "resolve-tag"})
if err != nil {
	return err
}

report, err := runner.Run(ctx, scenarios...)
if err != nil {
	return err
}
return ocibench.FormatTable(os.Stdout, report)
```
