// Package ocibench provides a benchmark harness for OCI-compatible registries.
//
// It can benchmark any [oci.Registry] implementation directly (in-process
// backends like ocimem or ocisqlite) or any remote OCI Distribution Spec
// server over HTTP via [github.com/ohseeeye/oci/ociclient].
//
// Each benchmark scenario runs in distinct Seed, Warmup, and Measure phases.
// An optional [Profiler] (such as [PprofProfiler]) can be attached to capture
// server-side CPU, memory, and contention profiles synchronized to the
// steady-state measurement window.
package ocibench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ohseeeye/oci"
)

// Config configures a benchmark [Runner].
type Config struct {
	// Target is the OCI registry under test. Required.
	Target oci.Registry

	// TargetName is a human-readable identifier recorded in the report
	// (e.g. "http://localhost:5000" or "distribution-v3").
	TargetName string

	// RepoPrefix namespaces all repositories created during the benchmark.
	// Defaults to "ocibench".
	RepoPrefix string

	// Concurrency is the number of concurrent workers per scenario.
	// Defaults to 8.
	Concurrency int

	// Duration is the steady-state measurement duration per scenario.
	// Defaults to 10s.
	Duration time.Duration

	// Warmup is the unmeasured warmup duration before each scenario.
	// Defaults to 2s. Set to a negative duration to disable warmup.
	Warmup time.Duration

	// Seed controls deterministic fixture generation. Defaults to 42.
	Seed int64

	// Profiler optionally records server-side profiles during each
	// scenario's measurement window.
	Profiler Profiler

	// OutDir is the directory where summary.json and captured profiles
	// are written. If empty, results are only returned in memory.
	OutDir string

	// Progress receives human-readable status updates if non-nil.
	Progress io.Writer
}

func (c *Config) normalize() error {
	if c.Target == nil {
		return errors.New("ocibench: Config.Target is required")
	}
	if c.TargetName == "" {
		c.TargetName = "unknown"
	}
	if c.RepoPrefix == "" {
		c.RepoPrefix = "ocibench"
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 8
	}
	if c.Duration <= 0 {
		c.Duration = 10 * time.Second
	}
	if c.Warmup == 0 {
		c.Warmup = 2 * time.Second
	} else if c.Warmup < 0 {
		c.Warmup = 0
	}
	if c.Seed == 0 {
		c.Seed = 42
	}
	return nil
}

// OpResult holds optional metadata returned by a single scenario iteration.
type OpResult struct {
	// Bytes is the number of payload bytes transferred during the operation.
	Bytes int64
}

// Env provides scenario-scoped helpers and pre-seeded state.
type Env struct {
	// Registry is the target OCI registry.
	Registry oci.Registry

	// RepoPrefix is the base repository prefix for this scenario.
	RepoPrefix string

	// Fixtures generates deterministic OCI blobs and manifests.
	Fixtures *FixtureGen

	// Concurrency is the configured worker count for the scenario.
	Concurrency int
}

// Repo returns a repository name scoped to this scenario.
func (e *Env) Repo(name string) string {
	if name == "" {
		return e.RepoPrefix
	}
	return e.RepoPrefix + "/" + name
}

// Scenario defines a single benchmark workload.
type Scenario interface {
	// Name returns a short, URL/filename-safe identifier for the scenario.
	Name() string

	// Description returns a brief human-readable summary of what the scenario tests.
	Description() string

	// Seed prepares any fixtures required by the scenario before Warmup and Measure.
	Seed(ctx context.Context, env *Env) error

	// RunOnce executes one measured unit of work.
	// workerID is in [0, Concurrency) and iter is monotonically increasing per worker.
	RunOnce(ctx context.Context, env *Env, workerID int, iter uint64) (OpResult, error)
}

// Runner executes benchmark scenarios against a target registry.
type Runner struct {
	cfg Config
}

// NewRunner validates cfg and constructs a [Runner].
func NewRunner(cfg Config) (*Runner, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return &Runner{cfg: cfg}, nil
}

// Run executes the provided scenarios sequentially and returns an aggregated [Report].
func (r *Runner) Run(ctx context.Context, scenarios ...Scenario) (*Report, error) {
	if len(scenarios) == 0 {
		return nil, errors.New("ocibench: at least one scenario is required")
	}

	if r.cfg.OutDir != "" {
		if err := os.MkdirAll(r.cfg.OutDir, 0o750); err != nil {
			return nil, fmt.Errorf("create output dir: %w", err)
		}
	}

	report := &Report{
		Timestamp:   time.Now().UTC(),
		Target:      r.cfg.TargetName,
		GoVersion:   runtime.Version(),
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
		NumCPU:      runtime.NumCPU(),
		Concurrency: r.cfg.Concurrency,
		Duration:    r.cfg.Duration,
		Warmup:      r.cfg.Warmup,
		Seed:        r.cfg.Seed,
		Scenarios:   make([]ScenarioResult, 0, len(scenarios)),
	}

	runID := fmt.Sprintf("r%d", time.Now().UnixNano())

	for i, sc := range scenarios {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		res, err := r.runScenario(ctx, sc, runID, i)
		if err != nil {
			return report, fmt.Errorf("scenario %s: %w", sc.Name(), err)
		}
		report.Scenarios = append(report.Scenarios, res)
	}

	if r.cfg.OutDir != "" {
		summaryPath := filepath.Join(r.cfg.OutDir, "summary.json")
		if err := WriteReport(summaryPath, report); err != nil {
			return report, fmt.Errorf("write summary: %w", err)
		}
	}

	return report, nil
}

func (r *Runner) runScenario(ctx context.Context, sc Scenario, runID string, idx int) (ScenarioResult, error) {
	env := &Env{
		Registry:    r.cfg.Target,
		RepoPrefix:  fmt.Sprintf("%s/%s/%s", r.cfg.RepoPrefix, runID, sc.Name()),
		Fixtures:    NewFixtureGen(r.cfg.Seed + int64(idx)*10007),
		Concurrency: r.cfg.Concurrency,
	}

	r.logf("[%s] seeding...\n", sc.Name())
	seedStart := time.Now()
	if err := sc.Seed(ctx, env); err != nil {
		return ScenarioResult{}, fmt.Errorf("seed: %w", err)
	}
	seedDur := time.Since(seedStart)

	if r.cfg.Warmup > 0 {
		r.logf("[%s] warming up (%s, %d workers)...\n", sc.Name(), r.cfg.Warmup, r.cfg.Concurrency)
		if err := r.runWorkers(ctx, sc, env, r.cfg.Warmup, nil); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return ScenarioResult{}, fmt.Errorf("warmup: %w", err)
		}
	}

	var profSession ProfileSession
	if r.cfg.Profiler != nil {
		profDir := ""
		if r.cfg.OutDir != "" {
			profDir = filepath.Join(r.cfg.OutDir, "profiles", sc.Name())
		}
		var err error
		profSession, err = r.cfg.Profiler.Start(ctx, sc.Name(), r.cfg.Duration, profDir)
		if err != nil {
			r.logf("[%s] warning: profiler start failed: %v\n", sc.Name(), err)
		}
	}

	r.logf("[%s] measuring (%s, %d workers)...\n", sc.Name(), r.cfg.Duration, r.cfg.Concurrency)
	rec := newRecorder(r.cfg.Concurrency)
	measureStart := time.Now()
	if err := r.runWorkers(ctx, sc, env, r.cfg.Duration, rec); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return ScenarioResult{}, fmt.Errorf("measure: %w", err)
	}
	measureDur := time.Since(measureStart)

	var (
		profileFiles []string
		runtimeStats *RuntimeStats
	)
	if profSession != nil {
		profRes, err := profSession.Stop(ctx)
		if err != nil {
			r.logf("[%s] warning: profiler stop failed: %v\n", sc.Name(), err)
		}
		runtimeStats = profRes.Runtime
		for _, f := range profRes.Files {
			if r.cfg.OutDir != "" {
				if rel, relErr := filepath.Rel(r.cfg.OutDir, f); relErr == nil {
					profileFiles = append(profileFiles, rel)
					continue
				}
			}
			profileFiles = append(profileFiles, f)
		}
	}

	res := rec.summarize(sc.Name(), sc.Description(), seedDur, measureDur, r.cfg.Concurrency)
	res.Profiles = profileFiles
	if runtimeStats != nil {
		if res.Ops > 0 {
			runtimeStats.BytesPerOp = float64(runtimeStats.TotalAllocBytes) / float64(res.Ops)
			runtimeStats.AllocsPerOp = float64(runtimeStats.Mallocs) / float64(res.Ops)
		}
		res.Runtime = runtimeStats
	}

	if res.Runtime != nil {
		r.logf("[%s] done: %.1f ops/s, p50=%s, p99=%s, %s/op, %.0f allocs/op, gc=%d, errors=%d\n",
			sc.Name(), res.OpsPerSec, res.Latency.P50.Round(time.Microsecond), res.Latency.P99.Round(time.Microsecond),
			formatBytes(res.Runtime.BytesPerOp), res.Runtime.AllocsPerOp, res.Runtime.GCCycles, res.Errors)
	} else {
		r.logf("[%s] done: %.1f ops/s, p50=%s, p99=%s, errors=%d\n",
			sc.Name(), res.OpsPerSec, res.Latency.P50.Round(time.Microsecond), res.Latency.P99.Round(time.Microsecond), res.Errors)
	}

	return res, nil
}

func (r *Runner) runWorkers(ctx context.Context, sc Scenario, env *Env, duration time.Duration, rec *recorder) error {
	phaseCtx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()

	var wg sync.WaitGroup
	var phaseDone atomic.Bool

	for w := range r.cfg.Concurrency {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			var iter uint64
			for {
				if phaseCtx.Err() != nil {
					return
				}
				start := time.Now()
				opRes, err := sc.RunOnce(phaseCtx, env, workerID, iter)
				elapsed := time.Since(start)
				iter++

				// Do not count errors caused by the measurement window expiring.
				if err != nil && phaseCtx.Err() != nil && ctx.Err() == nil {
					phaseDone.Store(true)
					return
				}
				if rec != nil {
					rec.record(workerID, elapsed, opRes.Bytes, err)
				}
			}
		}(w)
	}

	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = phaseDone.Load()
	return nil
}

func (r *Runner) logf(format string, args ...any) {
	if r.cfg.Progress != nil {
		_, _ = fmt.Fprintf(r.cfg.Progress, format, args...)
	}
}

// WriteReport serializes report as indented JSON to path.
func WriteReport(path string, report *Report) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

// LoadReport reads a [Report] previously written by [WriteReport].
func LoadReport(path string) (*Report, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var report Report
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}
	return &report, nil
}
