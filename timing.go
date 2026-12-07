package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// firstByteReader records when the first body byte arrives. For a stream that is the first token.
type firstByteReader struct {
	r     io.Reader
	first time.Time
}

func (f *firstByteReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 && f.first.IsZero() {
		f.first = time.Now()
	}
	return n, err
}

func (g *Gateway) recordQueueWait(backend string, sec float64) {
	g.metrics.mu.Lock()
	v := g.metrics.backends[backend]
	v.queueWait = v.queueWait.observe(sec)
	g.metrics.backends[backend] = v
	g.metrics.mu.Unlock()
}

// recordStream splits a streamed reply into time to first token (includes model load and prefill) and generation.
func (g *Gateway) recordStream(backend, model string, firstToken, generation float64) {
	g.metrics.mu.Lock()
	v := g.metrics.backends[backend]
	if v.firstToken == nil {
		v.firstToken, v.generation = make(map[string]durationHist), make(map[string]durationHist)
	}
	v.firstToken[model] = v.firstToken[model].observe(firstToken)
	v.generation[model] = v.generation[model].observe(generation)
	g.metrics.backends[backend] = v
	g.metrics.mu.Unlock()
}

func writeHist(out *strings.Builder, name, lbl string, h durationHist) {
	var cum uint64
	for i, le := range durationBuckets {
		cum += h.counts[i]
		fmt.Fprintf(out, "%s_bucket{%s,le=\"%g\"} %d\n", name, lbl, le, cum)
	}
	fmt.Fprintf(out, "%s_bucket{%s,le=\"+Inf\"} %d\n%s_sum{%s} %g\n%s_count{%s} %d\n", name, lbl, h.n, name, lbl, h.sum, name, lbl, h.n)
}

func writeTimingMetrics(out *strings.Builder, snapshot map[string]backendMetrics) {
	names := make([]string, 0, len(snapshot))
	for n := range snapshot {
		names = append(names, n)
	}
	sort.Strings(names)
	out.WriteString("# HELP gpu_router_queue_wait_seconds Time a routed request waited for a backend slot (0 when a slot was free).\n# TYPE gpu_router_queue_wait_seconds histogram\n")
	for _, n := range names {
		if h := snapshot[n].queueWait; h.n > 0 {
			writeHist(out, "gpu_router_queue_wait_seconds", "backend="+metricLabel(n), h)
		}
	}
	for _, m := range []struct {
		name, help string
		get        func(backendMetrics) map[string]durationHist
	}{
		{"gpu_router_first_token_seconds", "Streamed replies: time from sending the request to the first body byte (model load + prefill).", func(v backendMetrics) map[string]durationHist { return v.firstToken }},
		{"gpu_router_generation_seconds", "Streamed replies: time from the first body byte to the end of the stream (decode).", func(v backendMetrics) map[string]durationHist { return v.generation }},
	} {
		fmt.Fprintf(out, "# HELP %s %s\n# TYPE %s histogram\n", m.name, m.help, m.name)
		for _, n := range names {
			for model, h := range m.get(snapshot[n]) {
				writeHist(out, m.name, fmt.Sprintf("backend=%s,model=%s", metricLabel(n), metricLabel(model)), h)
			}
		}
	}
}
