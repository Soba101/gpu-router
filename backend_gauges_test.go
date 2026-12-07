package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBackendGaugesShowActiveThenIdle(t *testing.T) {
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	g := NewGateway([]Backend{{Name: "fast-gpu", Local: true}, {Name: "small-gpu", URL: backend.URL, Local: true}})
	g.setState("fast-gpu", state{})
	scrape := func() string {
		r := httptest.NewRecorder()
		g.routes().ServeHTTP(r, httptest.NewRequest("GET", "/metrics", nil))
		return r.Body.String()
	}
	go func() { defer close(done); chat(g, true) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("backend never started")
	}
	for _, want := range []string{`gpu_router_backend_available{backend="fast-gpu"} 0`, `gpu_router_backend_available{backend="small-gpu"} 1`, `gpu_router_backend_in_flight{backend="small-gpu"} 1`, `gpu_router_backend_in_flight{backend="fast-gpu"} 0`} {
		if !strings.Contains(scrape(), want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not finish")
	}
	if !strings.Contains(scrape(), `gpu_router_backend_in_flight{backend="small-gpu"} 0`+"\n") {
		t.Fatal("small GPU did not return to idle")
	}
}
