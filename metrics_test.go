package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestMetricsRecordsChatFailover(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer good.Close()
	g := NewGateway([]Backend{{Name: "pc1", URL: bad.URL, Local: true}, {Name: "small-gpu", URL: good.URL, Local: true}})
	mux := g.routes()
	chat := httptest.NewRecorder()
	mux.ServeHTTP(chat, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`)))
	if chat.Code != 200 {
		t.Fatalf("chat status %d", chat.Code)
	}
	metrics := httptest.NewRecorder()
	mux.ServeHTTP(metrics, httptest.NewRequest("GET", "/metrics", nil))
	if metrics.Code != 200 {
		t.Fatalf("metrics status %d", metrics.Code)
	}
	for _, want := range []string{`gpu_router_chat_requests_total 1`, `gpu_router_backend_attempts_total{backend="pc1"} 1`, `gpu_router_backend_duration_seconds_count{backend="small-gpu",model="default"} 1`, `gpu_router_backend_duration_seconds_bucket{backend="small-gpu",model="default",le="+Inf"} 1`, `gpu_router_backend_failovers_total{backend="pc1"} 1`} {
		if !strings.Contains(metrics.Body.String(), want+"\n") {
			t.Errorf("missing %s in %s", want, metrics.Body.String())
		}
	}
}

type chatTransportFunc func(*http.Request) (*http.Response, error)

func (f chatTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientMetrics(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"clients":[
		{"name":"Scripts","user_agent":"ExampleSDK/"},
		{"name":"Notes","header":"notes"},
		{"name":"Unmatched"}
	]}`), &cfg); err != nil {
		t.Fatal(err)
	}
	responses := map[string]struct {
		status int
		body   string
	}{
		"plain":       {http.StatusOK, `{"usage":{"prompt_tokens":12,"completion_tokens":8}}`},
		"stream":      {http.StatusOK, "data: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"},
		"no-usage":    {http.StatusOK, `{"usage":null}`},
		"bad-request": {http.StatusBadRequest, `{}`},
		"unavailable": {http.StatusServiceUnavailable, `{}`},
	}
	g := NewGateway([]Backend{
		{Name: "unavailable", Models: []string{"unavailable", "fallback"}, URL: "http://unavailable"},
		{Name: "plain", Models: []string{"fallback"}, URL: "http://plain"},
		{Name: "stream", Models: []string{"stream"}, URL: "http://stream"},
		{Name: "no-usage", Models: []string{"no-usage"}, URL: "http://no-usage"},
		{Name: "bad-request", Models: []string{"bad-request"}, URL: "http://bad-request"},
	}, cfg.Clients...)
	g.client.Transport = chatTransportFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		reply := responses[r.URL.Host]
		return &http.Response{StatusCode: reply.status, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
	})
	mux := g.routes()
	for _, tc := range []struct {
		name, body, header, userAgent string
		status                        int
	}{
		{"header wins through failover", `{"model":"fallback"}`, "nOtEs", "other ExampleSDK/1.2", http.StatusOK},
		{"user agent fallback", `{"model":"stream","stream":true}`, "unlisted-header", "other ExampleSDK/1.2", http.StatusOK},
		{"unknown", `{"model":"no-usage"}`, "unlisted-header", "unlisted-agent", http.StatusOK},
		{"backend 4xx", `{"model":"bad-request"}`, "notes", "", http.StatusBadRequest},
		{"no backend", `{"model":"unavailable"}`, "notes", "", http.StatusServiceUnavailable},
		{"invalid JSON", `{`, "notes", "", http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(tc.body))
		req.Header.Set("X-Client", tc.header)
		req.Header.Set("User-Agent", tc.userAgent)
		mux.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s: got status %d, want %d", tc.name, rec.Code, tc.status)
		}
	}
	metrics := httptest.NewRecorder()
	mux.ServeHTTP(metrics, httptest.NewRequest("GET", "/metrics", nil))
	got := metrics.Body.String()
	for _, want := range []string{
		`gpu_router_chat_requests_total 6`,
		`gpu_router_backend_failovers_total{backend="unavailable"} 1`,
		`gpu_router_client_requests_total{client="Notes",outcome="ok"} 2`,
		`gpu_router_client_requests_total{client="Notes",outcome="failed"} 2`,
		`gpu_router_client_requests_total{client="Scripts",outcome="ok"} 1`,
		`gpu_router_client_requests_total{client="Unknown",outcome="ok"} 1`,
		`gpu_router_client_duration_seconds_count{client="Notes"} 4`,
		`gpu_router_client_duration_seconds_bucket{client="Notes",le="+Inf"} 4`,
		`gpu_router_client_duration_seconds_count{client="Scripts"} 1`,
		`gpu_router_client_duration_seconds_count{client="Unknown"} 1`,
		`gpu_router_client_tokens_total{client="Notes",kind="prompt"} 12`,
		`gpu_router_client_tokens_total{client="Notes",kind="completion"} 8`,
		`gpu_router_client_tokens_total{client="Scripts",kind="prompt"} 5`,
		`gpu_router_client_tokens_total{client="Scripts",kind="completion"} 3`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	for _, unexpected := range []string{"nOtEs", "notes", "ExampleSDK/", "unlisted-header", "unlisted-agent", "Unmatched", `gpu_router_client_tokens_total{client="Unknown"`} {
		if strings.Contains(got, unexpected) {
			t.Errorf("unexpected %q in metrics", unexpected)
		}
	}
}

func TestClientMetricsIncludesQueueTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGateway([]Backend{{Name: "small-gpu", URL: "http://small-gpu", MaxConcurrent: 1}})
		if !g.tryTake("small-gpu") {
			t.Fatal("could not occupy the test slot")
		}
		defer g.give("small-gpu")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`)).WithContext(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			g.ServeChat(httptest.NewRecorder(), req)
		}()
		synctest.Wait()
		if !strings.Contains(metricsText(g), `gpu_router_backend_waiting{backend="small-gpu"} 1`+"\n") {
			t.Fatal("request never queued")
		}
		time.Sleep(2 * time.Second)
		cancel()
		<-done
		got := metricsText(g)
		for _, want := range []string{
			`gpu_router_client_requests_total{client="Unknown",outcome="failed"} 1`,
			`gpu_router_client_duration_seconds_count{client="Unknown"} 1`,
			`gpu_router_client_duration_seconds_sum{client="Unknown"} 2`,
		} {
			if !strings.Contains(got, want+"\n") {
				t.Errorf("missing %s", want)
			}
		}
	})
}

func TestClientMetricsOnCancelBeforeBackendReply(t *testing.T) {
	started := make(chan struct{})
	g := NewGateway([]Backend{{Name: "small-gpu", URL: "http://small-gpu"}})
	g.client.Transport = chatTransportFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`)).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.ServeChat(httptest.NewRecorder(), req)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("backend never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled request did not finish")
	}
	got := metricsText(g)
	for _, want := range []string{
		`gpu_router_client_requests_total{client="Unknown",outcome="ok"} 0`,
		`gpu_router_client_requests_total{client="Unknown",outcome="failed"} 1`,
		`gpu_router_client_duration_seconds_count{client="Unknown"} 1`,
		`gpu_router_backend_failovers_total{backend="small-gpu"} 0`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
}

func TestDurationHistogramBucketsAreCumulative(t *testing.T) {
	var h durationHist
	for _, sec := range []float64{0.2, 3, 3, 700} {
		h = h.observe(sec)
	}
	g := NewGateway([]Backend{{Name: "small-gpu"}})
	g.metrics.backends["small-gpu"] = backendMetrics{durations: map[string]durationHist{"qwen": h}}
	rec := httptest.NewRecorder()
	g.serveMetrics(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`gpu_router_backend_duration_seconds_bucket{backend="small-gpu",model="qwen",le="0.5"} 1`,
		`gpu_router_backend_duration_seconds_bucket{backend="small-gpu",model="qwen",le="5"} 3`,
		`gpu_router_backend_duration_seconds_bucket{backend="small-gpu",model="qwen",le="600"} 3`,
		`gpu_router_backend_duration_seconds_bucket{backend="small-gpu",model="qwen",le="+Inf"} 4`,
		`gpu_router_backend_duration_seconds_count{backend="small-gpu",model="qwen"} 4`,
		`gpu_router_backend_duration_seconds_sum{backend="small-gpu",model="qwen"} 706.2`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %s in\n%s", want, body)
		}
	}
}
