package main

import (
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type backendMetrics struct {
	attempts, failovers uint64
	inFlight            uint64
	deferrals           map[string]uint64
	durations           map[string]durationHist // by model sent to the backend
	tokens              map[string]tokenCounts  // by model sent to the backend
	waiting             uint64                  // requests queued for a slot on this backend
	queueWait           durationHist
	firstToken          map[string]durationHist // streams only, by model
	generation          map[string]durationHist // streams only, by model
}

type clientMetrics struct {
	ok, failed uint64
	duration   durationHist
	tokens     tokenCounts
}

// durationBuckets are upper bounds in seconds; LLM requests range from under a second to minutes.
var durationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300, 600}

type durationHist struct {
	counts []uint64 // per bucket, not cumulative; last slot is +Inf
	sum    float64
	n      uint64
}

func (h durationHist) observe(sec float64) durationHist {
	if h.counts == nil {
		h.counts = make([]uint64, len(durationBuckets)+1)
	} else {
		h.counts = append([]uint64(nil), h.counts...)
	}
	i := sort.SearchFloat64s(durationBuckets, sec) // first bound >= sec
	h.counts[i]++
	h.sum += sec
	h.n++
	return h
}

func (g *Gateway) recordDeferral(backend, reason string) {
	g.metrics.mu.Lock()
	defer g.metrics.mu.Unlock()
	v := g.metrics.backends[backend]
	if v.deferrals == nil {
		v.deferrals = make(map[string]uint64)
	}
	v.deferrals[reason]++
	g.metrics.backends[backend] = v
}

type routerMetrics struct {
	mu       sync.Mutex
	requests uint64
	backends map[string]backendMetrics
	clients  map[string]clientMetrics
}

func (g *Gateway) recordClientRequest(name string, answered bool, elapsed float64) {
	g.metrics.mu.Lock()
	v := g.metrics.clients[name]
	if answered {
		v.ok++
	} else {
		v.failed++
	}
	v.duration = v.duration.observe(elapsed)
	g.metrics.clients[name] = v
	g.metrics.mu.Unlock()
}

func (g *Gateway) measuredForward(w http.ResponseWriter, r *http.Request, b Backend, body map[string]any, want string, private bool, client string) (bool, bool, string) {
	g.metrics.mu.Lock()
	v := g.metrics.backends[b.Name]
	v.inFlight++
	g.metrics.backends[b.Name] = v
	g.metrics.mu.Unlock()
	start := time.Now()
	done, answered, why := g.forward(w, r, b, body, want, private, client)
	elapsed := time.Since(start).Seconds()
	model, _ := body["model"].(string) // forward set the model it sent; config names only, so bounded
	if model == "" {
		model = "default"
	}
	g.metrics.mu.Lock()
	v = g.metrics.backends[b.Name]
	v.inFlight--
	v.attempts++
	if v.durations == nil {
		v.durations = make(map[string]durationHist)
	}
	v.durations[model] = v.durations[model].observe(elapsed)
	if !done {
		v.failovers++
	}
	g.metrics.backends[b.Name] = v
	g.metrics.mu.Unlock()
	return done, answered, why
}

func (g *Gateway) addWaiting(backend string, d int) {
	g.metrics.mu.Lock()
	v := g.metrics.backends[backend]
	if d > 0 {
		v.waiting++
	} else if v.waiting > 0 {
		v.waiting--
	}
	g.metrics.backends[backend] = v
	g.metrics.mu.Unlock()
}

func (g *Gateway) serveMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	g.metrics.mu.Lock()
	requests := g.metrics.requests
	clients := maps.Clone(g.metrics.clients) // observe copies histogram counts before writing
	snapshot := make(map[string]backendMetrics, len(g.metrics.backends))
	for k, v := range g.metrics.backends {
		deferrals := make(map[string]uint64, len(v.deferrals))
		for reason, count := range v.deferrals {
			deferrals[reason] = count
		}
		v.deferrals = deferrals
		durations := make(map[string]durationHist, len(v.durations))
		for m, h := range v.durations {
			durations[m] = h // observe copies counts, so this slice is never written again
		}
		v.durations = durations
		tokens := make(map[string]tokenCounts, len(v.tokens))
		for m, t := range v.tokens {
			tokens[m] = t
		}
		v.tokens = tokens
		v.firstToken, v.generation = copyHists(v.firstToken), copyHists(v.generation)
		snapshot[k] = v
	}
	g.metrics.mu.Unlock()
	var out strings.Builder
	fmt.Fprintf(&out, "# TYPE gpu_router_chat_requests_total counter\ngpu_router_chat_requests_total %d\n", requests)
	out.WriteString("# HELP gpu_router_backend_available Whether a backend is eligible according to the router's last check, before per-request policy and capacity.\n# TYPE gpu_router_backend_available gauge\n")
	for _, b := range g.backends {
		available := 0
		if g.isUp(b.Name) {
			available = 1
		}
		fmt.Fprintf(&out, "gpu_router_backend_available{backend=%s} %d\n", metricLabel(b.Name), available)
	}
	out.WriteString("# HELP gpu_router_backend_in_flight Active requests currently being forwarded by this router, excluding queue wait.\n# TYPE gpu_router_backend_in_flight gauge\n")
	for _, b := range g.backends {
		fmt.Fprintf(&out, "gpu_router_backend_in_flight{backend=%s} %d\n", metricLabel(b.Name), snapshot[b.Name].inFlight)
	}
	out.WriteString("# HELP gpu_router_backend_waiting Requests queued for a slot on this backend (all healthy backends were full).\n# TYPE gpu_router_backend_waiting gauge\n")
	for _, b := range g.backends {
		fmt.Fprintf(&out, "gpu_router_backend_waiting{backend=%s} %d\n", metricLabel(b.Name), snapshot[b.Name].waiting)
	}
	out.WriteString("# TYPE gpu_router_backend_attempts_total counter\n")
	for name, v := range snapshot {
		fmt.Fprintf(&out, "gpu_router_backend_attempts_total{backend=%s} %d\n", metricLabel(name), v.attempts)
	}
	out.WriteString("# HELP gpu_router_backend_failovers_total Backend attempts that triggered fallback, even when no replacement was available.\n# TYPE gpu_router_backend_failovers_total counter\n")
	for name, v := range snapshot {
		fmt.Fprintf(&out, "gpu_router_backend_failovers_total{backend=%s} %d\n", metricLabel(name), v.failovers)
	}
	out.WriteString("# HELP gpu_router_backend_duration_seconds Time spent forwarding, including streaming, excluding queue wait, by backend and model sent.\n# TYPE gpu_router_backend_duration_seconds histogram\n")
	for name, v := range snapshot {
		for model, h := range v.durations {
			lbl := fmt.Sprintf("backend=%s,model=%s", metricLabel(name), metricLabel(model))
			writeHist(&out, "gpu_router_backend_duration_seconds", lbl, h)
		}
	}
	out.WriteString("# HELP gpu_router_backend_deferrals_total Eligible backends not selected on the first pass, by reason. A backend at capacity may be selected after waiting.\n# TYPE gpu_router_backend_deferrals_total counter\n")
	for name, v := range snapshot {
		for reason, count := range v.deferrals {
			fmt.Fprintf(&out, "gpu_router_backend_deferrals_total{backend=%s,reason=%s} %d\n", metricLabel(name), metricLabel(reason), count)
		}
	}
	writeTokenMetrics(&out, snapshot)
	writeTimingMetrics(&out, snapshot)
	writeClientMetrics(&out, clients)
	fmt.Fprint(w, out.String())
}

func writeClientMetrics(out *strings.Builder, snapshot map[string]clientMetrics) {
	names := make([]string, 0, len(snapshot))
	for name := range snapshot {
		names = append(names, name)
	}
	sort.Strings(names)
	out.WriteString("# HELP gpu_router_client_requests_total Chat requests completed by the router, by client and whether a backend reply was returned.\n# TYPE gpu_router_client_requests_total counter\n")
	for _, name := range names {
		v := snapshot[name]
		if v.duration.n > 0 {
			label := metricLabel(name)
			fmt.Fprintf(out, "gpu_router_client_requests_total{client=%s,outcome=\"ok\"} %d\n", label, v.ok)
			fmt.Fprintf(out, "gpu_router_client_requests_total{client=%s,outcome=\"failed\"} %d\n", label, v.failed)
		}
	}
	out.WriteString("# HELP gpu_router_client_duration_seconds Whole chat request time, including routing, queue wait and forwarding, by client.\n# TYPE gpu_router_client_duration_seconds histogram\n")
	for _, name := range names {
		if h := snapshot[name].duration; h.n > 0 {
			writeHist(out, "gpu_router_client_duration_seconds", "client="+metricLabel(name), h)
		}
	}
	out.WriteString("# HELP gpu_router_client_tokens_total Prompt and completion tokens reported in replies with usage, by client.\n# TYPE gpu_router_client_tokens_total counter\n")
	for _, name := range names {
		if t := snapshot[name].tokens; t.withUsage > 0 {
			label := metricLabel(name)
			fmt.Fprintf(out, "gpu_router_client_tokens_total{client=%s,kind=\"prompt\"} %d\n", label, t.prompt)
			fmt.Fprintf(out, "gpu_router_client_tokens_total{client=%s,kind=\"completion\"} %d\n", label, t.completion)
		}
	}
}

func copyHists(m map[string]durationHist) map[string]durationHist {
	c := make(map[string]durationHist, len(m))
	for k, h := range m {
		c[k] = h // observe copies counts, so h is never written again
	}
	return c
}

func metricLabel(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}
