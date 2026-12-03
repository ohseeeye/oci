package ocibench

import (
	"fmt"
	"io"
	"math"
	"slices"
	"text/tabwriter"
	"time"
)

// Report holds the full output of a benchmark run.
type Report struct {
	Timestamp   time.Time        `json:"timestamp"`
	Target      string           `json:"target"`
	GoVersion   string           `json:"go_version"`
	GOOS        string           `json:"goos"`
	GOARCH      string           `json:"goarch"`
	NumCPU      int              `json:"num_cpu"`
	Concurrency int              `json:"concurrency"`
	Duration    time.Duration    `json:"duration_ns"`
	Warmup      time.Duration    `json:"warmup_ns"`
	Seed        int64            `json:"seed"`
	Scenarios   []ScenarioResult `json:"scenarios"`
}

// ScenarioResult summarizes the measurements for one scenario.
type ScenarioResult struct {
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	SeedDuration time.Duration `json:"seed_duration_ns"`
	Duration     time.Duration `json:"duration_ns"`
	Concurrency  int           `json:"concurrency"`
	Ops          int64         `json:"ops"`
	Errors       int64         `json:"errors"`
	ErrorRate    float64       `json:"error_rate"`
	OpsPerSec    float64       `json:"ops_per_sec"`
	Bytes        int64         `json:"bytes"`
	BytesPerSec  float64       `json:"bytes_per_sec"`
	Latency      LatencyStats  `json:"latency"`
	Runtime      *RuntimeStats `json:"runtime,omitempty"`
	Profiles     []string      `json:"profiles,omitempty"`
	SampleErrors []string      `json:"sample_errors,omitempty"`
}

// RuntimeStats captures server-side Go runtime memory and GC pressure
// observed during a scenario's steady-state measurement window.
type RuntimeStats struct {
	TotalAllocBytes uint64        `json:"total_alloc_bytes"`
	BytesPerOp      float64       `json:"bytes_per_op"`
	Mallocs         uint64        `json:"mallocs"`
	AllocsPerOp     float64       `json:"allocs_per_op"`
	GCCycles        uint32        `json:"gc_cycles"`
	GCPauseTotal    time.Duration `json:"gc_pause_total_ns"`
	GCCPUFraction   float64       `json:"gc_cpu_fraction"`
	HeapAllocEnd    uint64        `json:"heap_alloc_end_bytes"`
	HeapInuseEnd    uint64        `json:"heap_inuse_end_bytes"`
	HeapObjectsEnd  uint64        `json:"heap_objects_end"`
	GoroutinesEnd   int           `json:"goroutines_end,omitempty"`
}

// LatencyStats summarizes operation latency percentiles.
type LatencyStats struct {
	Min  time.Duration `json:"min_ns"`
	Mean time.Duration `json:"mean_ns"`
	P50  time.Duration `json:"p50_ns"`
	P90  time.Duration `json:"p90_ns"`
	P95  time.Duration `json:"p95_ns"`
	P99  time.Duration `json:"p99_ns"`
	Max  time.Duration `json:"max_ns"`
}

const maxSampleErrors = 5

type workerSamples struct {
	latencies []time.Duration
	bytes     int64
	errors    int64
	errMsgs   []string
}

type recorder struct {
	workers []workerSamples
}

func newRecorder(concurrency int) *recorder {
	workers := make([]workerSamples, concurrency)
	for i := range workers {
		workers[i].latencies = make([]time.Duration, 0, 1024)
	}
	return &recorder{workers: workers}
}

func (r *recorder) record(workerID int, d time.Duration, nbytes int64, err error) {
	ws := &r.workers[workerID]
	if err != nil {
		ws.errors++
		if len(ws.errMsgs) < maxSampleErrors {
			msg := err.Error()
			if !slices.Contains(ws.errMsgs, msg) {
				ws.errMsgs = append(ws.errMsgs, msg)
			}
		}
		return
	}
	ws.latencies = append(ws.latencies, d)
	ws.bytes += nbytes
}

func (r *recorder) summarize(name, desc string, seedDur, dur time.Duration, concurrency int) ScenarioResult {
	var totalOps int
	var totalBytes, totalErrors int64
	sampleErrs := make([]string, 0, maxSampleErrors)

	for i := range r.workers {
		ws := &r.workers[i]
		totalOps += len(ws.latencies)
		totalBytes += ws.bytes
		totalErrors += ws.errors
		for _, msg := range ws.errMsgs {
			if len(sampleErrs) >= maxSampleErrors {
				break
			}
			if !slices.Contains(sampleErrs, msg) {
				sampleErrs = append(sampleErrs, msg)
			}
		}
	}

	all := make([]time.Duration, 0, totalOps)
	for i := range r.workers {
		all = append(all, r.workers[i].latencies...)
	}

	res := ScenarioResult{
		Name:         name,
		Description:  desc,
		SeedDuration: seedDur,
		Duration:     dur,
		Concurrency:  concurrency,
		Ops:          int64(totalOps),
		Errors:       totalErrors,
		Bytes:        totalBytes,
		SampleErrors: sampleErrs,
	}

	totalAttempts := res.Ops + res.Errors
	if totalAttempts > 0 {
		res.ErrorRate = float64(res.Errors) / float64(totalAttempts)
	}
	secs := dur.Seconds()
	if secs > 0 {
		res.OpsPerSec = float64(res.Ops) / secs
		res.BytesPerSec = float64(res.Bytes) / secs
	}
	if len(all) > 0 {
		res.Latency = computeLatencyStats(all)
	}
	return res
}

func computeLatencyStats(samples []time.Duration) LatencyStats {
	slices.Sort(samples)
	var sum int64
	for _, d := range samples {
		sum += int64(d)
	}
	return LatencyStats{
		Min:  samples[0],
		Mean: time.Duration(sum / int64(len(samples))),
		P50:  percentile(samples, 0.50),
		P90:  percentile(samples, 0.90),
		P95:  percentile(samples, 0.95),
		P99:  percentile(samples, 0.99),
		Max:  samples[len(samples)-1],
	}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := p * float64(len(sorted)-1)
	idx := int(math.Ceil(rank))
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// FormatTable writes a human-readable summary table of report to w.
func FormatTable(w io.Writer, report *Report) error {
	hasRuntime := false
	for _, s := range report.Scenarios {
		if s.Runtime != nil {
			hasRuntime = true
			break
		}
	}

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintf(tw, "Target:\t%s\nConcurrency:\t%d\nDuration:\t%s\n\n",
		report.Target, report.Concurrency, report.Duration); err != nil {
		return err
	}
	if hasRuntime {
		if _, err := fmt.Fprintln(tw, "SCENARIO\tOPS\tOPS/S\tMB/S\tP50\tP99\tB/OP\tALLOCS/OP\tGC\tGC_PAUSE\tHEAP\tERRORS"); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintln(tw, "SCENARIO\tOPS\tOPS/S\tMB/S\tP50\tP95\tP99\tERRORS"); err != nil {
			return err
		}
	}
	for _, s := range report.Scenarios {
		mbps := s.BytesPerSec / (1024 * 1024)
		mbpsStr := "-"
		if s.Bytes > 0 {
			mbpsStr = fmt.Sprintf("%.1f", mbps)
		}
		if hasRuntime {
			bop, aop, gcStr, gcPause, heapStr := "-", "-", "-", "-", "-"
			if s.Runtime != nil {
				bop = formatBytes(s.Runtime.BytesPerOp)
				aop = fmt.Sprintf("%.0f", s.Runtime.AllocsPerOp)
				gcStr = fmt.Sprintf("%d", s.Runtime.GCCycles)
				gcPause = formatDuration(s.Runtime.GCPauseTotal)
				heapStr = formatBytes(float64(s.Runtime.HeapInuseEnd))
			}
			if _, err := fmt.Fprintf(tw, "%s\t%d\t%.1f\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n",
				s.Name,
				s.Ops,
				s.OpsPerSec,
				mbpsStr,
				formatDuration(s.Latency.P50),
				formatDuration(s.Latency.P99),
				bop,
				aop,
				gcStr,
				gcPause,
				heapStr,
				s.Errors,
			); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(tw, "%s\t%d\t%.1f\t%s\t%s\t%s\t%s\t%d\n",
				s.Name,
				s.Ops,
				s.OpsPerSec,
				mbpsStr,
				formatDuration(s.Latency.P50),
				formatDuration(s.Latency.P95),
				formatDuration(s.Latency.P99),
				s.Errors,
			); err != nil {
				return err
			}
		}
	}
	return tw.Flush()
}

func formatBytes(b float64) string {
	switch {
	case b == 0:
		return "0B"
	case b < 1024:
		return fmt.Sprintf("%.0fB", b)
	case b < 1024*1024:
		return fmt.Sprintf("%.1fKB", b/1024)
	case b < 1024*1024*1024:
		return fmt.Sprintf("%.1fMB", b/(1024*1024))
	default:
		return fmt.Sprintf("%.2fGB", b/(1024*1024*1024))
	}
}

func formatDuration(d time.Duration) string {
	switch {
	case d == 0:
		return "0"
	case d < time.Millisecond:
		return d.Round(time.Microsecond).String()
	case d < time.Second:
		return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond))
	default:
		return d.Round(time.Millisecond).String()
	}
}
