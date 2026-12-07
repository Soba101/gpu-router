package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func replyWith(t *testing.T, body string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func metricsText(g *Gateway) string {
	rec := httptest.NewRecorder()
	g.serveMetrics(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

func TestTokensCountedFromReplyAndStream(t *testing.T) {
	plain := replyWith(t, `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":12,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens":8,"total_tokens":20}}`)
	stream := replyWith(t, "data: {\"choices\":[{\"delta\":{\"content\":\"h\"}}],\"usage\":null}\n\n"+
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
	noUsage := replyWith(t, "data: {\"choices\":[{\"delta\":{\"content\":\"h\"}}]}\n\ndata: [DONE]\n\n")
	g := NewGateway([]Backend{{Name: "x", URL: plain.URL, Model: "m"}})
	chat(g, false)
	g.backends[0].URL = stream.URL
	chat(g, false)
	g.backends[0].URL = noUsage.URL
	chat(g, false)
	body := metricsText(g)
	for _, want := range []string{
		`gpu_router_prompt_tokens_total{backend="x",model="m"} 17`,
		`gpu_router_completion_tokens_total{backend="x",model="m"} 11`,
		`gpu_router_cached_prompt_tokens_total{backend="x",model="m"} 4`,
		`gpu_router_replies_with_usage_total{backend="x",model="m"} 2`,
		`gpu_router_replies_without_usage_total{backend="x",model="m"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %s in\n%s", want, body)
		}
	}
}

func TestErrorReplyIsNotCounted(t *testing.T) {
	bad := fake(t, 400, nil)
	g := NewGateway([]Backend{{Name: "x", URL: bad.URL, Model: "m"}})
	chat(g, false)
	if strings.Contains(metricsText(g), "gpu_router_replies_without_usage_total{") {
		t.Fatal("a 4xx reply must not count as a reply without usage")
	}
}

func TestWaitingGaugeWhileQueued(t *testing.T) {
	release := make(chan struct{})
	var peak int32
	a := slow(t, release, &peak)
	g := NewGateway([]Backend{{Name: "a", URL: a.URL, MaxConcurrent: 1}})
	done := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		go func() { chat(g, false); done <- struct{}{} }()
	}
	time.Sleep(200 * time.Millisecond)
	if !strings.Contains(metricsText(g), `gpu_router_backend_waiting{backend="a"} 1`+"\n") {
		t.Fatalf("want 1 waiting:\n%s", metricsText(g))
	}
	close(release)
	<-done
	<-done
	if !strings.Contains(metricsText(g), `gpu_router_backend_waiting{backend="a"} 0`+"\n") {
		t.Fatal("waiting gauge did not return to 0")
	}
	// one request got a slot at once, the other waited about 200 ms
	if b := metricsText(g); !strings.Contains(b, `gpu_router_queue_wait_seconds_bucket{backend="a",le="0.05"} 1`+"\n") || !strings.Contains(b, `gpu_router_queue_wait_seconds_count{backend="a"} 2`+"\n") {
		t.Fatalf("queue wait not split:\n%s", b)
	}
}
