package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricsExplainBackendDeferrals(t *testing.T) {
	ollama := fake(t, 200, nil)
	failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failed.Close()
	lock := filepath.Join(t.TempDir(), "gpu.lock")
	if err := os.WriteFile(lock, []byte("private-lock-owner"), 0o600); err != nil {
		t.Fatal(err)
	}
	lhm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Text":"D3D 3D","SensorId":"/gpu/0/load","Value":"50 %"}`)
	}))
	defer lhm.Close()
	g := NewGateway([]Backend{
		{Name: "locked", URL: ollama.URL, Local: true, Busy: &BusyCheck{LockFile: lock}},
		{Name: "gaming", URL: ollama.URL, Local: true, Busy: &BusyCheck{URL: lhm.URL, Sensor: "D3D 3D", MaxPercent: 20}},
		{Name: "down", URL: failed.URL, Local: true},
		{Name: "full", URL: ollama.URL, Local: true, MaxConcurrent: 1},
		{Name: "small-gpu", URL: ollama.URL, Local: true},
	})
	g.CheckAll()
	if !g.tryTake("full") {
		t.Fatal("could not occupy the test slot")
	}
	defer g.give("full")
	if got := chat(g, true).Header().Get("X-Gateway-Backend"); got != "small-gpu" {
		t.Fatalf("request routed to %q; want small-gpu", got)
	}
	rec := httptest.NewRecorder()
	g.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	got := rec.Body.String()
	for _, want := range []string{`backend="locked",reason="gpu_lock"`, `backend="gaming",reason="gpu_busy"`, `backend="down",reason="unavailable"`, `backend="full",reason="capacity"`} {
		if !strings.Contains(got, `gpu_router_backend_deferrals_total{`+want+"} 1\n") {
			t.Errorf("missing deferral for %s", want)
		}
	}
	if strings.Contains(got, "private-lock-owner") {
		t.Error("metrics disclose the lock owner")
	}
}
