package engine

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"time"
)

// BenchPoint is one x-axis sample of savepoint operation latency.
type BenchPoint struct {
	N int `json:"n"`
	// SetNsPerOp is average nanoseconds per SAVEPOINT when the stack already
	// holds N savepoints (total of N consecutive sets / N).
	SetNsPerOp float64 `json:"set_ns_per_op"`
	// ReleaseNsPerOp is average ns per RELEASE of the top savepoint while
	// unwinding N nested savepoints.
	ReleaseNsPerOp float64 `json:"release_ns_per_op"`
	// RollbackNs is the cost of a single ROLLBACK TO the first of N empty
	// savepoints (O(1) stack reslice, no changes to undo).
	RollbackNs int64 `json:"rollback_ns"`
	// DumbSetNsPerOp is the dumb reference's SAVEPOINT cost: a full deep copy
	// of the whole database state at every savepoint.
	DumbSetNsPerOp float64 `json:"dumb_set_ns_per_op"`
	// LegacyScanNs is a simulated old implementation that scans the whole
	// savepoint stack on every set (O(N) per operation).
	LegacyScanNs float64 `json:"legacy_scan_ns"`
}

// BenchReport is the payload of /api/bench/savepoints.
type BenchReport struct {
	Counts []int        `json:"counts"`
	Points []BenchPoint `json:"points"`
	Note   string       `json:"note"`
}

// DefaultBenchCounts are used by the web page.
var DefaultBenchCounts = []int{100, 300, 1000, 3000, 8000, 16000}

// RunSavepointBenchmarks measures set/release/rollback latency versus the
// number of existing savepoints on a fresh engine, and overlays the dumb
// full-copy reference and a simulated O(N)-per-set legacy approach.
func RunSavepointBenchmarks(counts []int) BenchReport {
	if len(counts) == 0 {
		counts = append([]int(nil), DefaultBenchCounts...)
	}
	rep := BenchReport{Counts: append([]int(nil), counts...), Note: "真实引擎的 SAVEPOINT/RELEASE 是 O(1) 栈操作; ROLLBACK TO 的代价只与撤销的修改量成正比。笨办法每次保存点整库深拷贝, 旧实现每次扫描全部保存点。"}
	for _, n := range counts {
		p := BenchPoint{N: n}
		p.SetNsPerOp = benchRealSet(n)
		p.ReleaseNsPerOp = benchRealRelease(n)
		p.RollbackNs = benchRealRollback(n)
		p.DumbSetNsPerOp = benchDumbSet(n)
		p.LegacyScanNs = benchLegacyScan(n)
		rep.Points = append(rep.Points, p)
	}
	return rep
}

func benchRealSet(n int) float64 {
	e := NewEngine(WithLockTimeout(time.Second))
	s := e.CreateSession()
	ctx := context.Background()
	if r := e.ExecSQL(ctx, s, "BEGIN"); !r.OK {
		return -1
	}
	start := time.Now()
	for i := 0; i < n; i++ {
		r := e.ExecSQL(ctx, s, fmt.Sprintf("SAVEPOINT sp_%d", i))
		if !r.OK {
			return -1
		}
	}
	total := time.Since(start)
	e.CloseSession(s.ID)
	return float64(total.Nanoseconds()) / float64(n)
}

func benchRealRelease(n int) float64 {
	e := NewEngine(WithLockTimeout(time.Second))
	s := e.CreateSession()
	ctx := context.Background()
	e.ExecSQL(ctx, s, "BEGIN")
	for i := 0; i < n; i++ {
		if r := e.ExecSQL(ctx, s, fmt.Sprintf("SAVEPOINT sp_%d", i)); !r.OK {
			return -1
		}
	}
	start := time.Now()
	for i := n - 1; i >= 0; i-- {
		if r := e.ExecSQL(ctx, s, fmt.Sprintf("RELEASE SAVEPOINT sp_%d", i)); !r.OK {
			return -1
		}
	}
	total := time.Since(start)
	e.CloseSession(s.ID)
	return float64(total.Nanoseconds()) / float64(n)
}

func benchRealRollback(n int) int64 {
	e := NewEngine(WithLockTimeout(time.Second))
	s := e.CreateSession()
	ctx := context.Background()
	e.ExecSQL(ctx, s, "BEGIN")
	for i := 0; i < n; i++ {
		e.ExecSQL(ctx, s, fmt.Sprintf("SAVEPOINT rb_%d", i))
	}
	// Median of 5 measurements, each on a freshly built stack.
	var samples []int64
	for rep := 0; rep < 5; rep++ {
		start := time.Now()
		r := e.ExecSQL(ctx, s, "ROLLBACK TO SAVEPOINT rb_0")
		if !r.OK {
			return -1
		}
		samples = append(samples, time.Since(start).Nanoseconds())
		// Rebuild frames above rb_0 for the next measurement: rb_0 is kept.
		for i := 1; i < n; i++ {
			e.ExecSQL(ctx, s, fmt.Sprintf("SAVEPOINT rb_%d", i))
		}
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	e.CloseSession(s.ID)
	return samples[len(samples)/2]
}

func benchDumbSet(n int) float64 {
	d := NewDumbEngine()
	rng := rand.New(rand.NewSource(7))
	if r := d.ExecSQL(context.Background(), ShipSetupSQL(rng, 200)); !r.OK {
		return -1
	}
	ctx := context.Background()
	d.ExecSQL(ctx, "BEGIN")
	start := time.Now()
	for i := 0; i < n; i++ {
		if r := d.ExecSQL(ctx, fmt.Sprintf("SAVEPOINT dsp_%d", i)); !r.OK {
			return -1
		}
	}
	total := time.Since(start)
	return float64(total.Nanoseconds()) / float64(n)
}

// benchLegacyScan simulates the original slow program's per-savepoint cost:
// every new savepoint walks the whole existing stack (and would copy/check it).
func benchLegacyScan(n int) float64 {
	type frame struct {
		name  string
		depth int
	}
	frames := make([]frame, 0, n)
	// Warm up.
	for i := 0; i < 100; i++ {
		frames = append(frames, frame{name: fmt.Sprintf("sp_%d", i), depth: i + 1})
	}
	const reps = 20
	start := time.Now()
	for r := 0; r < reps; r++ {
		frames = frames[:0]
		for i := 0; i < n; i++ {
			// The naive implementation scans every existing savepoint before
			// pushing the new one (duplicate check / bookkeeping).
			var checksum int
			for _, f := range frames {
				checksum += len(f.name) + f.depth
			}
			_ = checksum
			frames = append(frames, frame{name: fmt.Sprintf("sp_%d", i), depth: i + 1})
		}
	}
	total := time.Since(start)
	return float64(total.Nanoseconds()) / float64(n*reps)
}
