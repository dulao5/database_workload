// Package stats prints a one-line summary of session latency, throughput
// and errors every interval, plus a whole-run summary at exit. A "session"
// is one iteration of a worker's loop (one transaction when
// use_transaction is true). Errors are counted from the log lines the
// workers already write: every failure path logs a line containing
// "ERROR", so counting those lines needs no change to the worker code.
package stats

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

var (
	mu       sync.Mutex
	cur      []time.Duration
	all      []time.Duration
	errCur   atomic.Int64
	errTotal atomic.Int64
	start    time.Time
	enabled  atomic.Bool
)

// Record adds one finished session's duration. It is a no-op unless Start
// was called.
func Record(d time.Duration) {
	if !enabled.Load() {
		return
	}
	mu.Lock()
	cur = append(cur, d)
	mu.Unlock()
}

// ErrorCountingWriter wraps w and counts written lines containing "ERROR".
func ErrorCountingWriter(w io.Writer) io.Writer { return &errWriter{w: w} }

type errWriter struct{ w io.Writer }

func (e *errWriter) Write(p []byte) (int, error) {
	if n := bytes.Count(p, []byte("ERROR")); n > 0 {
		errCur.Add(int64(n))
		errTotal.Add(int64(n))
	}
	return e.w.Write(p)
}

func pct(s []time.Duration, q float64) float64 {
	if len(s) == 0 {
		return 0
	}
	i := int(q * float64(len(s)-1))
	return float64(s[i].Microseconds()) / 1000
}

func line(label string, s []time.Duration, errs int64, secs float64) string {
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	var sum time.Duration
	for _, d := range s {
		sum += d
	}
	mean := 0.0
	if len(s) > 0 {
		mean = float64(sum.Microseconds()) / 1000 / float64(len(s))
	}
	return fmt.Sprintf("%s n=%d tps=%.1f mean_ms=%.2f p50_ms=%.2f p99_ms=%.2f p999_ms=%.2f max_ms=%.2f errors=%d",
		label, len(s), float64(len(s))/secs, mean, pct(s, .5), pct(s, .99), pct(s, .999), pct(s, 1), errs)
}

// Start begins printing one STAT line to out every interval.
func Start(out io.Writer, interval time.Duration) {
	start = time.Now()
	enabled.Store(true)
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for now := range t.C {
			mu.Lock()
			s := cur
			cur = nil
			all = append(all, s...)
			mu.Unlock()
			fmt.Fprintln(out, line("STAT "+now.UTC().Format("15:04:05"), s, errCur.Swap(0), interval.Seconds()))
		}
	}()
}

// Summary prints the whole-run line. Call it after all workers stopped.
func Summary(out io.Writer) {
	if !enabled.Load() {
		return
	}
	mu.Lock()
	s := append(all, cur...)
	mu.Unlock()
	fmt.Fprintln(out, line("SUMMARY", s, errTotal.Load(), time.Since(start).Seconds()))
}

// Stdout is the default destination for STAT lines.
var Stdout io.Writer = os.Stdout
