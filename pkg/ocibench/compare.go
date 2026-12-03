package ocibench

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"
)

// Comparison holds the before/after delta for a single benchmark scenario.
type Comparison struct {
	Scenario       string
	BaseOpsPerSec  float64
	CandOpsPerSec  float64
	OpsDeltaPct    float64
	BaseP50        time.Duration
	CandP50        time.Duration
	P50DeltaPct    float64
	BaseP99        time.Duration
	CandP99        time.Duration
	P99DeltaPct    float64
	BaseErrorCount int64
	CandErrorCount int64

	HasRuntime       bool
	BaseBytesPerOp   float64
	CandBytesPerOp   float64
	BytesPerOpDelta  float64
	BaseAllocsPerOp  float64
	CandAllocsPerOp  float64
	AllocsPerOpDelta float64
	BaseGCCycles     uint32
	CandGCCycles     uint32
	BaseGCPause      time.Duration
	CandGCPause      time.Duration
	BaseHeapInuseEnd uint64
	CandHeapInuseEnd uint64
}

// Compare computes per-scenario deltas between baseline and candidate reports
// for every scenario present in both.
func Compare(baseline, candidate *Report) []Comparison {
	candByName := make(map[string]ScenarioResult, len(candidate.Scenarios))
	for _, s := range candidate.Scenarios {
		candByName[s.Name] = s
	}

	comps := make([]Comparison, 0, len(baseline.Scenarios))
	for _, base := range baseline.Scenarios {
		cand, ok := candByName[base.Name]
		if !ok {
			continue
		}
		comp := Comparison{
			Scenario:       base.Name,
			BaseOpsPerSec:  base.OpsPerSec,
			CandOpsPerSec:  cand.OpsPerSec,
			OpsDeltaPct:    pctDelta(base.OpsPerSec, cand.OpsPerSec),
			BaseP50:        base.Latency.P50,
			CandP50:        cand.Latency.P50,
			P50DeltaPct:    pctDelta(float64(base.Latency.P50), float64(cand.Latency.P50)),
			BaseP99:        base.Latency.P99,
			CandP99:        cand.Latency.P99,
			P99DeltaPct:    pctDelta(float64(base.Latency.P99), float64(cand.Latency.P99)),
			BaseErrorCount: base.Errors,
			CandErrorCount: cand.Errors,
		}
		if base.Runtime != nil && cand.Runtime != nil {
			comp.HasRuntime = true
			comp.BaseBytesPerOp = base.Runtime.BytesPerOp
			comp.CandBytesPerOp = cand.Runtime.BytesPerOp
			comp.BytesPerOpDelta = pctDelta(base.Runtime.BytesPerOp, cand.Runtime.BytesPerOp)
			comp.BaseAllocsPerOp = base.Runtime.AllocsPerOp
			comp.CandAllocsPerOp = cand.Runtime.AllocsPerOp
			comp.AllocsPerOpDelta = pctDelta(base.Runtime.AllocsPerOp, cand.Runtime.AllocsPerOp)
			comp.BaseGCCycles = base.Runtime.GCCycles
			comp.CandGCCycles = cand.Runtime.GCCycles
			comp.BaseGCPause = base.Runtime.GCPauseTotal
			comp.CandGCPause = cand.Runtime.GCPauseTotal
			comp.BaseHeapInuseEnd = base.Runtime.HeapInuseEnd
			comp.CandHeapInuseEnd = cand.Runtime.HeapInuseEnd
		}
		comps = append(comps, comp)
	}
	return comps
}

// FormatComparison writes a benchstat-style comparison table (plus a Runtime & GC
// table when both reports contain runtime stats) to w.
func FormatComparison(w io.Writer, baseLabel, candLabel string, comps []Comparison) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintf(tw, "Baseline:\t%s\nCandidate:\t%s\n\n", baseLabel, candLabel); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(tw, "SCENARIO\tBASE OPS/S\tCAND OPS/S\tDELTA\tBASE P50\tCAND P50\tDELTA\tBASE P99\tCAND P99\tDELTA"); err != nil {
		return err
	}
	hasRuntime := false
	for _, c := range comps {
		if c.HasRuntime {
			hasRuntime = true
		}
		if _, err := fmt.Fprintf(tw, "%s\t%.1f\t%.1f\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			c.Scenario,
			c.BaseOpsPerSec,
			c.CandOpsPerSec,
			formatDelta(c.OpsDeltaPct),
			formatDuration(c.BaseP50),
			formatDuration(c.CandP50),
			formatDelta(c.P50DeltaPct),
			formatDuration(c.BaseP99),
			formatDuration(c.CandP99),
			formatDelta(c.P99DeltaPct),
		); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if !hasRuntime {
		return nil
	}

	if _, err := fmt.Fprintln(w, "\nRuntime & GC Pressure:"); err != nil {
		return err
	}
	rtw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(rtw, "SCENARIO\tBASE B/OP\tCAND B/OP\tDELTA\tBASE ALLOCS/OP\tCAND ALLOCS/OP\tDELTA\tBASE GC\tCAND GC\tBASE PAUSE\tCAND PAUSE"); err != nil {
		return err
	}
	for _, c := range comps {
		if !c.HasRuntime {
			continue
		}
		if _, err := fmt.Fprintf(rtw, "%s\t%s\t%s\t%s\t%.0f\t%.0f\t%s\t%d\t%d\t%s\t%s\n",
			c.Scenario,
			formatBytes(c.BaseBytesPerOp),
			formatBytes(c.CandBytesPerOp),
			formatDelta(c.BytesPerOpDelta),
			c.BaseAllocsPerOp,
			c.CandAllocsPerOp,
			formatDelta(c.AllocsPerOpDelta),
			c.BaseGCCycles,
			c.CandGCCycles,
			formatDuration(c.BaseGCPause),
			formatDuration(c.CandGCPause),
		); err != nil {
			return err
		}
	}
	return rtw.Flush()
}

func pctDelta(base, cand float64) float64 {
	if base == 0 {
		return 0
	}
	return ((cand - base) / base) * 100
}

func formatDelta(pct float64) string {
	return fmt.Sprintf("%+.1f%%", pct)
}
