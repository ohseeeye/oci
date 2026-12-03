package ocibench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Profiler captures server-side performance data during a benchmark scenario's
// steady-state measurement window.
type Profiler interface {
	// Start begins profiling for scenario over the expected duration, saving
	// artifacts under outDir (if non-empty).
	Start(ctx context.Context, scenario string, duration time.Duration, outDir string) (ProfileSession, error)
}

// ProfileResult holds the artifacts and runtime metrics captured by a [ProfileSession].
type ProfileResult struct {
	Files   []string
	Runtime *RuntimeStats
}

// ProfileSession represents an active profiling capture started by a [Profiler].
type ProfileSession interface {
	// Stop finishes profiling, collects any end-of-window snapshots, and
	// returns saved artifact paths and optional Go runtime statistics.
	Stop(ctx context.Context) (ProfileResult, error)
}

// PprofProfiler captures Go pprof profiles, expvar/Prometheus runtime memstats,
// and optional Prometheus metrics over HTTP (such as CNCF Distribution's
// http.debug.addr server).
type PprofProfiler struct {
	// BaseURL is the root URL of the debug server, e.g. "http://localhost:5001".
	BaseURL string

	// VarsPath is the expvar endpoint used to read Go runtime.MemStats before
	// and after each scenario. Defaults to "/debug/vars". Set to "-" to disable.
	VarsPath string

	// MetricsPath is the path to scrape Prometheus metrics before and after
	// each scenario (also used as a fallback for Go runtime stats if VarsPath
	// is unavailable). Defaults to "/metrics". Set to "-" to disable.
	MetricsPath string

	// Profiles controls which pprof profiles to collect when OutDir is set.
	CPU       bool
	Heap      bool
	Allocs    bool
	Goroutine bool
	Mutex     bool
	Block     bool

	// HTTPClient is used for debug requests. Defaults to a client with no global timeout
	// so long CPU profile captures are not cut short.
	HTTPClient *http.Client
}

// NewPprofProfiler creates a [PprofProfiler] targeting baseURL with sensible defaults.
func NewPprofProfiler(baseURL string) *PprofProfiler {
	return &PprofProfiler{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		VarsPath:    "/debug/vars",
		MetricsPath: "/metrics",
		CPU:         true,
		Heap:        true,
		Allocs:      true,
		Goroutine:   true,
		Mutex:       true,
		HTTPClient:  &http.Client{},
	}
}

// Start begins an HTTP pprof and runtime-stats capture synchronized with the measurement window.
func (p *PprofProfiler) Start(ctx context.Context, _ string, duration time.Duration, outDir string) (ProfileSession, error) {
	if p.BaseURL == "" {
		return nil, errors.New("ocibench: PprofProfiler.BaseURL is empty")
	}
	if outDir != "" {
		if err := os.MkdirAll(outDir, 0o750); err != nil {
			return nil, fmt.Errorf("create profile dir: %w", err)
		}
	}

	client := p.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	baseURL := strings.TrimRight(p.BaseURL, "/")
	varsPath := p.VarsPath
	if varsPath == "" {
		varsPath = "/debug/vars"
	}
	metricsPath := p.MetricsPath
	if metricsPath == "" {
		metricsPath = "/metrics"
	}

	sess := &pprofSession{
		profiler:    p,
		client:      client,
		baseURL:     baseURL,
		varsPath:    varsPath,
		metricsPath: metricsPath,
		outDir:      outDir,
	}

	// Capture baseline runtime memstats + optional metrics/allocs before load starts.
	var metricsBefore []byte
	if metricsPath != "-" {
		if data, ok, err := sess.fetchBytes(ctx, baseURL+metricsPath); err == nil && ok {
			metricsBefore = data
			if outDir != "" {
				outPath := filepath.Join(outDir, "metrics_before.prom")
				if writeErr := os.WriteFile(outPath, data, 0o600); writeErr == nil {
					sess.addFile(outPath)
				}
			}
		}
	}
	sess.before = sess.readMemSnapshot(ctx, metricsBefore)

	if outDir != "" && p.Allocs {
		outPath := filepath.Join(outDir, "allocs_before.pprof")
		if ok, err := sess.fetchToFile(ctx, baseURL+"/debug/pprof/allocs", outPath); err == nil && ok {
			sess.addFile(outPath)
		}
	}

	// Kick off CPU profile concurrently with the measurement window.
	if outDir != "" && p.CPU {
		secs := max(int(duration.Seconds()), 1)
		cpuURL := fmt.Sprintf("%s/debug/pprof/profile?seconds=%d", baseURL, secs)
		outPath := filepath.Join(outDir, "cpu.pprof")
		sess.wg.Add(1)
		go func() {
			defer sess.wg.Done()
			reqCtx, cancel := context.WithTimeout(ctx, time.Duration(secs+15)*time.Second)
			defer cancel()
			ok, err := sess.fetchToFile(reqCtx, cpuURL, outPath)
			if err != nil {
				sess.addErr(fmt.Errorf("cpu profile: %w", err))
				return
			}
			if ok {
				sess.addFile(outPath)
			}
		}()
	}

	return sess, nil
}

type memSnapshot struct {
	valid         bool
	totalAlloc    uint64
	mallocs       uint64
	numGC         uint32
	pauseTotalNs  uint64
	gcCPUFraction float64
	heapAlloc     uint64
	heapInuse     uint64
	heapObjects   uint64
	goroutines    int
}

type pprofSession struct {
	profiler    *PprofProfiler
	client      *http.Client
	baseURL     string
	varsPath    string
	metricsPath string
	outDir      string
	before      memSnapshot

	wg    sync.WaitGroup
	mu    sync.Mutex
	files []string
	errs  []error
}

func (s *pprofSession) Stop(ctx context.Context) (ProfileResult, error) {
	// Capture end-of-window memstats immediately before waiting/dumping profiles
	// so profile-dumping allocations do not pollute the scenario's B/op numbers.
	snapCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var metricsAfter []byte
	if s.metricsPath != "-" {
		if data, ok, err := s.fetchBytes(snapCtx, s.baseURL+s.metricsPath); err == nil && ok {
			metricsAfter = data
			if s.outDir != "" {
				outPath := filepath.Join(s.outDir, "metrics_after.prom")
				if writeErr := os.WriteFile(outPath, data, 0o600); writeErr == nil {
					s.addFile(outPath)
				}
			}
		}
	}
	after := s.readMemSnapshot(snapCtx, metricsAfter)
	if after.valid && after.goroutines == 0 {
		after.goroutines = s.readGoroutineCount(snapCtx)
	}

	// Wait for the in-flight CPU profile to finish.
	s.wg.Wait()

	if s.outDir != "" {
		type snap struct {
			enabled  bool
			endpoint string
			filename string
		}
		snaps := []snap{
			{s.profiler.Heap, "/debug/pprof/heap", "heap.pprof"},
			{s.profiler.Allocs, "/debug/pprof/allocs", "allocs.pprof"},
			{s.profiler.Goroutine, "/debug/pprof/goroutine", "goroutine.pprof"},
			{s.profiler.Mutex, "/debug/pprof/mutex", "mutex.pprof"},
			{s.profiler.Block, "/debug/pprof/block", "block.pprof"},
		}
		for _, sn := range snaps {
			if !sn.enabled {
				continue
			}
			outPath := filepath.Join(s.outDir, sn.filename)
			ok, err := s.fetchToFile(snapCtx, s.baseURL+sn.endpoint, outPath)
			if err != nil {
				s.addErr(fmt.Errorf("%s: %w", sn.filename, err))
				continue
			}
			if ok {
				s.addFile(outPath)
			}
		}
	}

	var rt *RuntimeStats
	if s.before.valid && after.valid {
		rt = diffMemSnapshots(s.before, after)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return ProfileResult{
		Files:   append([]string(nil), s.files...),
		Runtime: rt,
	}, errors.Join(s.errs...)
}

func diffMemSnapshots(before, after memSnapshot) *RuntimeStats {
	var totalAlloc, mallocs, pauseNs uint64
	var gcCycles uint32
	if after.totalAlloc >= before.totalAlloc {
		totalAlloc = after.totalAlloc - before.totalAlloc
	}
	if after.mallocs >= before.mallocs {
		mallocs = after.mallocs - before.mallocs
	}
	if after.numGC >= before.numGC {
		gcCycles = after.numGC - before.numGC
	}
	if after.pauseTotalNs >= before.pauseTotalNs {
		pauseNs = after.pauseTotalNs - before.pauseTotalNs
	}
	return &RuntimeStats{
		TotalAllocBytes: totalAlloc,
		Mallocs:         mallocs,
		GCCycles:        gcCycles,
		GCPauseTotal:    time.Duration(pauseNs),
		GCCPUFraction:   after.gcCPUFraction,
		HeapAllocEnd:    after.heapAlloc,
		HeapInuseEnd:    after.heapInuse,
		HeapObjectsEnd:  after.heapObjects,
		GoroutinesEnd:   after.goroutines,
	}
}

func (s *pprofSession) readMemSnapshot(ctx context.Context, promData []byte) memSnapshot {
	if s.varsPath != "-" {
		if data, ok, err := s.fetchBytes(ctx, s.baseURL+s.varsPath); err == nil && ok {
			if snap, parsed := parseExpvarMemStats(data); parsed {
				if len(promData) > 0 {
					if ps, pok := parsePromMemStats(promData); pok && ps.goroutines > 0 {
						snap.goroutines = ps.goroutines
					}
				}
				return snap
			}
		}
	}
	if len(promData) > 0 {
		if snap, ok := parsePromMemStats(promData); ok {
			return snap
		}
	}
	return memSnapshot{}
}

func (s *pprofSession) readGoroutineCount(ctx context.Context) int {
	data, ok, err := s.fetchBytes(ctx, s.baseURL+"/debug/pprof/goroutine?debug=1")
	if err != nil || !ok {
		return 0
	}
	firstLine, _, _ := strings.Cut(string(data), "\n")
	// Format: "goroutine profile: total 14"
	const prefix = "goroutine profile: total "
	if rest, found := strings.CutPrefix(strings.TrimSpace(firstLine), prefix); found {
		if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil {
			return n
		}
	}
	return 0
}

func parseExpvarMemStats(data []byte) (memSnapshot, bool) {
	var payload struct {
		MemStats *runtime.MemStats `json:"memstats"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.MemStats == nil {
		return memSnapshot{}, false
	}
	m := payload.MemStats
	return memSnapshot{
		valid:         true,
		totalAlloc:    m.TotalAlloc,
		mallocs:       m.Mallocs,
		numGC:         m.NumGC,
		pauseTotalNs:  m.PauseTotalNs,
		gcCPUFraction: m.GCCPUFraction,
		heapAlloc:     m.HeapAlloc,
		heapInuse:     m.HeapInuse,
		heapObjects:   m.HeapObjects,
	}, true
}

func parsePromMemStats(data []byte) (memSnapshot, bool) {
	var snap memSnapshot
	var foundAlloc bool
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "go_memstats_alloc_bytes_total":
			snap.totalAlloc = uint64(val)
			foundAlloc = true
		case "go_memstats_mallocs_total":
			snap.mallocs = uint64(val)
		case "go_gc_duration_seconds_count":
			snap.numGC = uint32(val)
		case "go_gc_duration_seconds_sum":
			snap.pauseTotalNs = uint64(val * float64(time.Second))
		case "go_memstats_gc_cpu_fraction":
			snap.gcCPUFraction = val
		case "go_memstats_heap_alloc_bytes":
			snap.heapAlloc = uint64(val)
		case "go_memstats_heap_inuse_bytes":
			snap.heapInuse = uint64(val)
		case "go_memstats_heap_objects":
			snap.heapObjects = uint64(val)
		case "go_goroutines":
			snap.goroutines = int(val)
		}
	}
	snap.valid = foundAlloc
	return snap, foundAlloc
}

func (s *pprofSession) fetchBytes(ctx context.Context, rawURL string) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("unexpected status %s from %s", resp.Status, rawURL)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *pprofSession) fetchToFile(ctx context.Context, rawURL, outPath string) (bool, error) {
	data, ok, err := s.fetchBytes(ctx, rawURL)
	if err != nil || !ok {
		return ok, err
	}
	if err := os.WriteFile(outPath, data, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

func (s *pprofSession) addFile(path string) {
	s.mu.Lock()
	s.files = append(s.files, path)
	s.mu.Unlock()
}

func (s *pprofSession) addErr(err error) {
	s.mu.Lock()
	s.errs = append(s.errs, err)
	s.mu.Unlock()
}
