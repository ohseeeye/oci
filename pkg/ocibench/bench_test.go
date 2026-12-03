package ocibench_test

import (
	"bytes"
	"context"
	"expvar"
	"net/http"
	"net/http/httptest"
	"net/http/pprof"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ohseeeye/oci/ociclient"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ocibench"
)

func TestRunnerAllBuiltinScenariosHTTP(t *testing.T) {
	srv, err := ociserver.New(ocimem.New(), nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client, err := ociclient.New(ts.Listener.Addr().String(), &ociclient.Options{
		Insecure: true,
	})
	require.NoError(t, err)

	outDir := t.TempDir()
	runner, err := ocibench.NewRunner(ocibench.Config{
		Target:      client,
		TargetName:  "test-ociserver",
		Concurrency: 2,
		Duration:    150 * time.Millisecond,
		Warmup:      50 * time.Millisecond,
		Seed:        7,
		OutDir:      outDir,
	})
	require.NoError(t, err)

	scenarios := ocibench.BuiltinScenarios(ocibench.ScenarioOptions{
		SmallBlobSize: 1024,
		LargeBlobSize: 16 * 1024,
		ChunkSize:     4 * 1024,
		HotBlobSize:   8 * 1024,
		ColdBlobSize:  4 * 1024,
		ColdBlobCount: 8,
		TagCount:      10,
		ReferrerCount: 4,
	})

	report, err := runner.Run(context.Background(), scenarios...)
	require.NoError(t, err)
	require.Len(t, report.Scenarios, len(scenarios))

	for _, s := range report.Scenarios {
		require.Zero(t, s.Errors, "scenario %s had errors: %v", s.Name, s.SampleErrors)
		require.Positive(t, s.Ops, "scenario %s recorded 0 ops", s.Name)
		require.Positive(t, s.OpsPerSec, "scenario %s recorded 0 ops/s", s.Name)
		require.LessOrEqual(t, s.Latency.Min, s.Latency.P50)
		require.LessOrEqual(t, s.Latency.P50, s.Latency.P95)
		require.LessOrEqual(t, s.Latency.P95, s.Latency.P99)
		require.LessOrEqual(t, s.Latency.P99, s.Latency.Max)
	}

	// Verify summary.json round-trips cleanly.
	loaded, err := ocibench.LoadReport(filepath.Join(outDir, "summary.json"))
	require.NoError(t, err)
	require.Equal(t, report.Target, loaded.Target)
	require.Len(t, loaded.Scenarios, len(report.Scenarios))

	var tableBuf bytes.Buffer
	require.NoError(t, ocibench.FormatTable(&tableBuf, loaded))
	require.Contains(t, tableBuf.String(), "push-blob-small")
	require.Contains(t, tableBuf.String(), "pull-manifest-digest")
	require.Contains(t, tableBuf.String(), "resolve-blob")
	require.Contains(t, tableBuf.String(), "tag-list")
	require.Contains(t, tableBuf.String(), "referrers")
}

func TestPprofProfilerCapture(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.Handle("/debug/vars", expvar.Handler())
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("# HELP test_metric A test metric\ntest_metric 1\n"))
	})
	dbg := httptest.NewServer(mux)
	defer dbg.Close()

	outDir := t.TempDir()
	runner, err := ocibench.NewRunner(ocibench.Config{
		Target:      ocimem.New(),
		TargetName:  "ocimem",
		Concurrency: 2,
		Duration:    1100 * time.Millisecond,
		Warmup:      -1,
		Profiler:    ocibench.NewPprofProfiler(dbg.URL),
		OutDir:      outDir,
	})
	require.NoError(t, err)

	scenarios, err := ocibench.ScenariosByName(ocibench.ScenarioOptions{}, []string{"resolve-tag"})
	require.NoError(t, err)

	report, err := runner.Run(context.Background(), scenarios...)
	require.NoError(t, err)
	require.Len(t, report.Scenarios, 1)
	require.NotNil(t, report.Scenarios[0].Runtime)
	require.Positive(t, report.Scenarios[0].Runtime.TotalAllocBytes)
	require.Positive(t, report.Scenarios[0].Runtime.Mallocs)
	require.Positive(t, report.Scenarios[0].Runtime.BytesPerOp)
	require.Positive(t, report.Scenarios[0].Runtime.AllocsPerOp)

	expectedFiles := []string{
		"cpu.pprof",
		"heap.pprof",
		"allocs_before.pprof",
		"allocs.pprof",
		"goroutine.pprof",
		"mutex.pprof",
		"metrics_before.prom",
		"metrics_after.prom",
	}
	for _, name := range expectedFiles {
		p := filepath.Join(outDir, "profiles", "resolve-tag", name)
		info, statErr := os.Stat(p)
		require.NoError(t, statErr, "expected profile file %s", name)
		require.Positive(t, info.Size(), "expected non-empty profile file %s", name)
	}
}

func TestCompare(t *testing.T) {
	base := &ocibench.Report{
		Target: "baseline",
		Scenarios: []ocibench.ScenarioResult{
			{
				Name:      "resolve-tag",
				OpsPerSec: 1000,
				Latency: ocibench.LatencyStats{
					P50: 2 * time.Millisecond,
					P99: 10 * time.Millisecond,
				},
				Runtime: &ocibench.RuntimeStats{
					BytesPerOp:   10000,
					AllocsPerOp:  100,
					GCCycles:     10,
					GCPauseTotal: 5 * time.Millisecond,
				},
			},
		},
	}
	cand := &ocibench.Report{
		Target: "candidate",
		Scenarios: []ocibench.ScenarioResult{
			{
				Name:      "resolve-tag",
				OpsPerSec: 1250,
				Latency: ocibench.LatencyStats{
					P50: 1500 * time.Microsecond,
					P99: 8 * time.Millisecond,
				},
				Runtime: &ocibench.RuntimeStats{
					BytesPerOp:   5000,
					AllocsPerOp:  50,
					GCCycles:     4,
					GCPauseTotal: 2 * time.Millisecond,
				},
			},
		},
	}

	comps := ocibench.Compare(base, cand)
	require.Len(t, comps, 1)
	require.InDelta(t, 25.0, comps[0].OpsDeltaPct, 0.01)
	require.InDelta(t, -25.0, comps[0].P50DeltaPct, 0.01)
	require.InDelta(t, -20.0, comps[0].P99DeltaPct, 0.01)
	require.True(t, comps[0].HasRuntime)
	require.InDelta(t, -50.0, comps[0].BytesPerOpDelta, 0.01)
	require.InDelta(t, -50.0, comps[0].AllocsPerOpDelta, 0.01)

	var buf bytes.Buffer
	require.NoError(t, ocibench.FormatComparison(&buf, base.Target, cand.Target, comps))
	require.Contains(t, buf.String(), "+25.0%")
	require.Contains(t, buf.String(), "-25.0%")
	require.Contains(t, buf.String(), "Runtime & GC Pressure:")
	require.Contains(t, buf.String(), "-50.0%")
}

func TestCompareWithoutRuntime(t *testing.T) {
	base := &ocibench.Report{
		Target: "reg-a",
		Scenarios: []ocibench.ScenarioResult{
			{
				Name:      "resolve-blob",
				OpsPerSec: 500,
				Latency:   ocibench.LatencyStats{P50: time.Millisecond, P99: 4 * time.Millisecond},
			},
			{
				Name:      "only-in-base",
				OpsPerSec: 100,
			},
		},
	}
	cand := &ocibench.Report{
		Target: "reg-b",
		Scenarios: []ocibench.ScenarioResult{
			{
				Name:      "resolve-blob",
				OpsPerSec: 600,
				Latency:   ocibench.LatencyStats{P50: time.Millisecond, P99: 3 * time.Millisecond},
			},
		},
	}

	comps := ocibench.Compare(base, cand)
	require.Len(t, comps, 1)
	require.Equal(t, "resolve-blob", comps[0].Scenario)
	require.False(t, comps[0].HasRuntime)

	var buf bytes.Buffer
	require.NoError(t, ocibench.FormatComparison(&buf, base.Target, cand.Target, comps))
	require.Contains(t, buf.String(), "resolve-blob")
	require.NotContains(t, buf.String(), "Runtime & GC Pressure:")
}

func TestPprofProfilerPrometheusFallbackAnd404(t *testing.T) {
	t.Run("prometheus fallback when /debug/vars is 404", func(t *testing.T) {
		calls := 0
		mux := http.NewServeMux()
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls == 1 {
				_, _ = w.Write([]byte("go_memstats_alloc_bytes_total 1000\ngo_memstats_mallocs_total 10\ngo_gc_duration_seconds_count 1\ngo_gc_duration_seconds_sum 0.001\ngo_memstats_heap_inuse_bytes 4096\ngo_goroutines 12\n"))
				return
			}
			_, _ = w.Write([]byte("go_memstats_alloc_bytes_total 6000\ngo_memstats_mallocs_total 60\ngo_gc_duration_seconds_count 3\ngo_gc_duration_seconds_sum 0.004\ngo_memstats_heap_inuse_bytes 8192\ngo_goroutines 16\n"))
		})
		dbg := httptest.NewServer(mux)
		defer dbg.Close()

		prof := ocibench.NewPprofProfiler(dbg.URL)
		prof.CPU = false
		sess, err := prof.Start(context.Background(), "test", time.Second, "")
		require.NoError(t, err)
		res, err := sess.Stop(context.Background())
		require.NoError(t, err)
		require.NotNil(t, res.Runtime)
		require.Equal(t, uint64(5000), res.Runtime.TotalAllocBytes)
		require.Equal(t, uint64(50), res.Runtime.Mallocs)
		require.Equal(t, uint32(2), res.Runtime.GCCycles)
		require.Equal(t, uint64(8192), res.Runtime.HeapInuseEnd)
		require.Equal(t, 16, res.Runtime.GoroutinesEnd)
	})

	t.Run("graceful no-op when all endpoints 404", func(t *testing.T) {
		dbg := httptest.NewServer(http.NotFoundHandler())
		defer dbg.Close()

		prof := ocibench.NewPprofProfiler(dbg.URL)
		prof.CPU = false
		sess, err := prof.Start(context.Background(), "test", time.Second, t.TempDir())
		require.NoError(t, err)
		res, err := sess.Stop(context.Background())
		require.NoError(t, err)
		require.Nil(t, res.Runtime)
		require.Empty(t, res.Files)
	})
}

func TestScenariosByNameAndValidation(t *testing.T) {
	all, err := ocibench.ScenariosByName(ocibench.ScenarioOptions{}, []string{"all"})
	require.NoError(t, err)
	require.Len(t, all, len(ocibench.BuiltinScenarios(ocibench.ScenarioOptions{})))

	subset, err := ocibench.ScenariosByName(ocibench.ScenarioOptions{}, []string{"resolve-blob", "referrers"})
	require.NoError(t, err)
	require.Len(t, subset, 2)
	require.Equal(t, "resolve-blob", subset[0].Name())
	require.Equal(t, "referrers", subset[1].Name())

	_, err = ocibench.ScenariosByName(ocibench.ScenarioOptions{}, []string{"does-not-exist"})
	require.Error(t, err)

	_, err = ocibench.NewRunner(ocibench.Config{})
	require.Error(t, err)

	runner, err := ocibench.NewRunner(ocibench.Config{Target: ocimem.New()})
	require.NoError(t, err)
	_, err = runner.Run(context.Background())
	require.Error(t, err)
}

func TestFixtureGenDeterministic(t *testing.T) {
	g1 := ocibench.NewFixtureGen(12345)
	g2 := ocibench.NewFixtureGen(12345)
	b1 := g1.NewBlob(1024, "")
	b2 := g2.NewBlob(1024, "")
	require.Equal(t, b1.Desc, b2.Desc)
	require.Equal(t, b1.Data, b2.Data)
}
