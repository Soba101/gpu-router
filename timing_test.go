package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStreamSplitsFirstTokenAndGeneration(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond) // load + prefill
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"h\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond) // decode
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer s.Close()
	g := NewGateway([]Backend{{Name: "x", URL: s.URL, Model: "m"}})
	g.ServeChat(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true}`)))
	chat(g, false) // non-stream: no first-token sample
	body := metricsText(g)
	sum := func(name string) float64 {
		m := regexp.MustCompile(name + `_sum\{backend="x",model="m"\} (\S+)`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no %s in\n%s", name, body)
		}
		f, _ := strconv.ParseFloat(m[1], 64)
		return f
	}
	if ft := sum("gpu_router_first_token_seconds"); ft < 0.14 || ft > 0.4 {
		t.Errorf("first token %.3f, want about 0.15", ft)
	}
	if gen := sum("gpu_router_generation_seconds"); gen < 0.29 || gen > 0.6 {
		t.Errorf("generation %.3f, want about 0.3", gen)
	}
	for _, want := range []string{`gpu_router_first_token_seconds_count{backend="x",model="m"} 1`, `gpu_router_queue_wait_seconds_count{backend="x"} 2`, `gpu_router_queue_wait_seconds_bucket{backend="x",le="0.05"} 2`} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %s in\n%s", want, body)
		}
	}
}
