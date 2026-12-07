package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fake returns an OpenAI-style backend that answers /models and /chat/completions with the given status.
func fake(t *testing.T, status int, gotModel *string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.WriteHeader(200)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if gotModel != nil {
			*gotModel, _ = body["model"].(string)
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"choices":[]}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func chat(g *Gateway, private bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[]}`))
	if private {
		req.Header.Set("X-Privacy", "private")
	}
	rec := httptest.NewRecorder()
	g.ServeChat(rec, req)
	return rec
}

func TestFirstHealthyBackendWinsAndModelIsRewritten(t *testing.T) {
	var model string
	a := fake(t, 200, &model)
	g := NewGateway([]Backend{{Name: "a", URL: a.URL, Model: "qwen", Local: true}, {Name: "b", URL: a.URL, Local: true}})
	rec := chat(g, false)
	if rec.Code != 200 || rec.Header().Get("X-Gateway-Backend") != "a" || model != "qwen" {
		t.Fatalf("code=%d backend=%q model=%q", rec.Code, rec.Header().Get("X-Gateway-Backend"), model)
	}
}

func TestClientPicksServedModelEvenAfterFailover(t *testing.T) {
	var model string
	bad := fake(t, 500, nil)
	good := fake(t, 200, &model)
	g := NewGateway([]Backend{{Name: "bad", URL: bad.URL, Model: "big"}, {Name: "good", URL: good.URL, Model: "small-default", Models: []string{"qwen"}}})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"qwen","messages":[]}`))
	rec := httptest.NewRecorder()
	g.ServeChat(rec, req)
	if rec.Header().Get("X-Gateway-Backend") != "good" || model != "qwen" {
		t.Fatalf("backend=%q model=%q", rec.Header().Get("X-Gateway-Backend"), model)
	}
}

func TestModelsListsUpBackendsOnce(t *testing.T) {
	g := NewGateway([]Backend{{Name: "a", Model: "x", Models: []string{"y"}}, {Name: "b", Model: "y"}, {Name: "c", Model: "z"}})
	g.setState("c", state{Reason: "down"})
	rec := httptest.NewRecorder()
	g.ServeModels(rec, httptest.NewRequest("GET", "/v1/models", nil))
	var out struct{ Data []struct{ ID string } }
	json.NewDecoder(rec.Body).Decode(&out)
	got := []string{}
	for _, m := range out.Data {
		got = append(got, m.ID)
	}
	if strings.Join(got, ",") != "x,y" {
		t.Fatalf("got %v", got)
	}
}

func TestFailoverOn5xxAndOnDeadHost(t *testing.T) {
	bad := fake(t, 500, nil)
	dead := httptest.NewServer(nil)
	dead.Close() // connection refused
	good := fake(t, 200, nil)
	g := NewGateway([]Backend{{Name: "bad", URL: bad.URL}, {Name: "dead", URL: dead.URL}, {Name: "good", URL: good.URL}})
	rec := chat(g, false)
	if rec.Header().Get("X-Gateway-Backend") != "good" {
		t.Fatalf("got %q, body %s", rec.Header().Get("X-Gateway-Backend"), rec.Body)
	}
	if g.isUp("bad") || g.isUp("dead") {
		t.Fatal("failed backends should be marked down")
	}
}

func TestPrivateNeverGoesToCloud(t *testing.T) {
	cloud := fake(t, 200, nil)
	g := NewGateway([]Backend{{Name: "cloud", URL: cloud.URL, Local: false}})
	if rec := chat(g, true); rec.Code != 503 || !strings.Contains(rec.Body.String(), "private") {
		t.Fatalf("private request: code=%d body=%s", rec.Code, rec.Body)
	}
	if rec := chat(g, false); rec.Code != 200 {
		t.Fatalf("normal request should use cloud, code=%d", rec.Code)
	}
}

func TestPrivateRequestDoesNotFollowBackendRedirect(t *testing.T) {
	var requests int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
	}))
	t.Cleanup(target.Close)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(local.Close)
	g := NewGateway([]Backend{{Name: "local", URL: local.URL, Local: true}})
	rec := chat(g, true)
	if n := atomic.LoadInt32(&requests); n != 0 {
		t.Fatalf("redirect target received %d requests", n)
	}
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != target.URL {
		t.Fatalf("code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestPrivateClientNeverGoesToCloud(t *testing.T) {
	cloud := fake(t, 200, nil)
	g := NewGateway([]Backend{{Name: "cloud", URL: cloud.URL, Local: false}},
		ClientMatch{Name: "Docs", Header: "docs", Private: true}, ClientMatch{Name: "Chat", Header: "chat"})
	send := func(client string) int {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[]}`))
		req.Header.Set("X-Client", client)
		rec := httptest.NewRecorder()
		g.ServeChat(rec, req)
		return rec.Code
	}
	if code := send("docs"); code != 503 {
		t.Fatalf("private client without header went to cloud, code=%d", code)
	}
	if code := send("chat"); code != 200 {
		t.Fatalf("normal client should use cloud, code=%d", code)
	}
}

func TestDefaultPrivateNeedsCloudClient(t *testing.T) {
	cloud := fake(t, 200, nil)
	g := NewGateway([]Backend{{Name: "cloud", URL: cloud.URL, Local: false}},
		ClientMatch{Name: "Web", Header: "web", Cloud: true}, ClientMatch{Name: "Chat", Header: "chat"})
	g.defaultPrivate = true
	send := func(client, privacy string) int {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[]}`))
		req.Header.Set("X-Client", client)
		if privacy != "" {
			req.Header.Set("X-Privacy", privacy)
		}
		rec := httptest.NewRecorder()
		g.ServeChat(rec, req)
		return rec.Code
	}
	for _, c := range []struct {
		client, privacy string
		want            int
	}{
		{"chat", "", 503},       // known client without cloud flag stays home
		{"nobody", "", 503},     // unknown client stays home
		{"web", "", 200},        // cloud client may use the cloud
		{"web", "private", 503}, // header still wins
	} {
		if got := send(c.client, c.privacy); got != c.want {
			t.Fatalf("client=%s privacy=%q: code=%d want %d", c.client, c.privacy, got, c.want)
		}
	}
}

func TestClientErrorIsNotFailover(t *testing.T) {
	a := fake(t, 400, nil)
	b := fake(t, 200, nil)
	g := NewGateway([]Backend{{Name: "a", URL: a.URL}, {Name: "b", URL: b.URL}})
	if rec := chat(g, false); rec.Code != 400 || !g.isUp("a") {
		t.Fatalf("4xx should go back to the client, code=%d", rec.Code)
	}
}

// slow returns a backend that holds each chat request until release is closed, and counts peak concurrency.
func slow(t *testing.T, release chan struct{}, peak *int32) *httptest.Server {
	var now int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			return
		}
		n := atomic.AddInt32(&now, 1)
		for {
			p := atomic.LoadInt32(peak)
			if n <= p || atomic.CompareAndSwapInt32(peak, p, n) {
				break
			}
		}
		<-release
		atomic.AddInt32(&now, -1)
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestFullBackendQueuesInsteadOfOverloading(t *testing.T) {
	release := make(chan struct{})
	var peak int32
	a := slow(t, release, &peak)
	g := NewGateway([]Backend{{Name: "a", URL: a.URL, MaxConcurrent: 1}})
	codes := make(chan int, 3)
	for i := 0; i < 3; i++ {
		go func() { codes <- chat(g, false).Code }()
	}
	time.Sleep(200 * time.Millisecond) // let all three arrive; two must be waiting
	close(release)
	for i := 0; i < 3; i++ {
		if c := <-codes; c != 200 {
			t.Fatalf("queued request got %d", c)
		}
	}
	if peak != 1 {
		t.Fatalf("peak concurrency %d, want 1", peak)
	}
}

func TestFullBackendSpillsToNext(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	var peak int32
	a := slow(t, release, &peak)
	b := fake(t, 200, nil)
	g := NewGateway([]Backend{{Name: "a", URL: a.URL, MaxConcurrent: 1}, {Name: "b", URL: b.URL}})
	go chat(g, false) // holds a's only slot
	time.Sleep(100 * time.Millisecond)
	if rec := chat(g, false); rec.Header().Get("X-Gateway-Backend") != "b" {
		t.Fatalf("second request went to %q", rec.Header().Get("X-Gateway-Backend"))
	}
}

func TestLockFileMarksBusy(t *testing.T) {
	ollama := fake(t, 200, nil)
	lock := filepath.Join(t.TempDir(), "gpu.lock")
	g := NewGateway([]Backend{{Name: "pc", URL: ollama.URL, Busy: &BusyCheck{LockFile: lock}}})
	g.CheckAll()
	if !g.isUp("pc") {
		t.Fatal("no lock file: should be up")
	}
	os.WriteFile(lock, []byte(`{"who":"batch-job"}`), 0o600)
	g.CheckAll()
	if g.isUp("pc") {
		t.Fatal("lock held: should be busy")
	}
}

func TestBusyCheckAndMissingKey(t *testing.T) {
	ollama := fake(t, 200, nil)
	lhm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Text":"root","Children":[{"Text":"GPU","Children":[
			{"Text":"GPU Core","SensorId":"/gpu-nvidia/0/load/0","Value":"99.0 %"},
			{"Text":"D3D 3D","SensorId":"/gpu-nvidia/0/load/7","Value":"85.5 %"}]}]}`)
	}))
	defer lhm.Close()
	g := NewGateway([]Backend{
		{Name: "pc", URL: ollama.URL, Local: true, Busy: &BusyCheck{URL: lhm.URL, Sensor: "D3D 3D", MaxPercent: 20}},
		{Name: "idle", URL: ollama.URL, Local: true, Busy: &BusyCheck{URL: lhm.URL, Sensor: "D3D 3D", MaxPercent: 90}},
		{Name: "nokey", URL: ollama.URL, KeyEnv: "GPU_GATEWAY_TEST_UNSET_KEY"},
	})
	g.CheckAll()
	if g.isUp("pc") || !g.isUp("idle") || g.isUp("nokey") {
		t.Fatalf("states: %+v", g.states)
	}
}

func TestShortGameSpikeDoesNotMarkBusy(t *testing.T) {
	ollama := fake(t, 200, nil)
	d3d := "85.5"
	lhm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Text":"root","Children":[{"Text":"D3D 3D","SensorId":"/gpu-nvidia/0/load/7","Value":"`+d3d+` %"}]}`)
	}))
	defer lhm.Close()
	g := NewGateway([]Backend{{Name: "pc", URL: ollama.URL, Local: true,
		Busy: &BusyCheck{URL: lhm.URL, Sensor: "D3D 3D", MaxPercent: 20, BusyChecks: 3}}})
	for i, want := range []bool{true, true, false, false} { // 3rd hot check in a row marks busy
		g.CheckAll()
		if g.isUp("pc") != want {
			t.Fatalf("hot check %d: up=%v, want %v", i+1, !want, want)
		}
	}
	d3d = "0.5" // one quiet check ends the busy state and resets the count
	g.CheckAll()
	d3d = "85.5"
	g.CheckAll()
	if !g.isUp("pc") {
		t.Fatal("one spike after a quiet check must not mark busy")
	}
}

func TestListedModelGoesOnlyToBackendsThatServeIt(t *testing.T) {
	var gotA, gotB string
	a := fake(t, 200, &gotA)
	b := fake(t, 200, &gotB)
	g := NewGateway([]Backend{
		{Name: "fast-gpu", URL: a.URL, Model: "big", Local: true},
		{Name: "small-gpu", URL: b.URL, Model: "small-default", Models: []string{"qwen3.5:9b"}, Local: true},
	})
	ask := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[]}`))
		rec := httptest.NewRecorder()
		g.ServeChat(rec, req)
		return rec
	}
	if rec := ask("qwen3.5:9b"); rec.Header().Get("X-Gateway-Backend") != "small-gpu" || gotB != "qwen3.5:9b" {
		t.Fatalf("listed model: backend=%q model=%q", rec.Header().Get("X-Gateway-Backend"), gotB)
	}
	// A backend default does not pin: the first backend still wins and uses its own default.
	if rec := ask("small-default"); rec.Header().Get("X-Gateway-Backend") != "fast-gpu" || gotA != "big" {
		t.Fatalf("default model: backend=%q model=%q", rec.Header().Get("X-Gateway-Backend"), gotA)
	}
	if rec := ask("auto"); rec.Header().Get("X-Gateway-Backend") != "fast-gpu" {
		t.Fatalf("auto: backend=%q", rec.Header().Get("X-Gateway-Backend"))
	}
}

func TestListedModelDoesNotFallBackToOtherModels(t *testing.T) {
	a := fake(t, 200, nil)
	dead := fake(t, 500, nil)
	g := NewGateway([]Backend{
		{Name: "fast-gpu", URL: a.URL, Model: "big", Local: true},
		{Name: "small-gpu", URL: dead.URL, Model: "small-default", Models: []string{"qwen3.5:9b"}, Local: true},
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"qwen3.5:9b","messages":[]}`))
	rec := httptest.NewRecorder()
	g.ServeChat(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503 when the only backend with the model fails, got %d from %q", rec.Code, rec.Header().Get("X-Gateway-Backend"))
	}
}
