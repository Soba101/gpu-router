package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BusyCheck reads one GPU sensor from Libre Hardware Monitor's data.json.
// "D3D 3D" rises when a game runs but not when Ollama (CUDA) runs, so it means "the owner is using the PC".
type BusyCheck struct {
	URL        string  `json:"url"`
	Sensor     string  `json:"sensor"`
	MaxPercent float64 `json:"max_percent"`
	// BusyChecks: checks in a row above MaxPercent before the PC counts as busy (0 or 1 = at once).
	// Short desktop spikes of "D3D 3D" then do not push requests away.
	BusyChecks int `json:"busy_checks"`
	// LockFile: an optional advisory lock file. While it exists, another program holds the GPU directly.
	LockFile string `json:"lock_file"`
}

type Backend struct {
	Name   string     `json:"name"`
	URL    string     `json:"url"`    // OpenAI-style base, e.g. http://host:11434/v1
	Model  string     `json:"model"`  // default when the client asks for a model this backend does not serve
	Models []string   `json:"models"` // other models the client may pick by name
	Local  bool       `json:"local"`  // true = runs on a home machine; only local backends get private requests
	KeyEnv string     `json:"key_env"`
	Busy   *BusyCheck `json:"busy_check"`
	// MaxConcurrent caps requests in flight on this backend (0 = no cap). Extra requests wait for a slot.
	MaxConcurrent int `json:"max_concurrent"`
}

type ClientMatch struct {
	Name      string `json:"name"`
	Header    string `json:"header"`
	UserAgent string `json:"user_agent"`
	// Private: every request from this client is private, with or without the X-Privacy header.
	Private bool `json:"private"`
	// Cloud: with default_private on, only clients with cloud=true may reach cloud backends.
	Cloud bool `json:"cloud"`
}

type Config struct {
	Listen          string        `json:"listen"`
	HealthEverySecs int           `json:"health_every_secs"`
	DefaultPrivate  bool          `json:"default_private"` // every request is private unless its client has cloud=true
	Backends        []Backend     `json:"backends"`
	Clients         []ClientMatch `json:"clients"`
}

type state struct {
	Up       bool   `json:"up"`
	Reason   string `json:"reason,omitempty"`
	deferral string
}

type Gateway struct {
	metrics        routerMetrics
	backends       []Backend
	clients        []ClientMatch
	defaultPrivate bool
	client         *http.Client // for inference: long waits are normal (cold model load)
	probe          *http.Client // for health checks: short timeout
	mu             sync.RWMutex
	states         map[string]state
	hot            map[string]int           // checks in a row above the busy limit, per backend
	slots          map[string]chan struct{} // nil channel = no cap
}

const maxBody = 10 << 20

func NewGateway(b []Backend, clients ...ClientMatch) *Gateway {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		ResponseHeaderTimeout: 180 * time.Second,
	}
	g := &Gateway{
		metrics: routerMetrics{
			backends: make(map[string]backendMetrics),
			clients:  make(map[string]clientMetrics),
		},
		backends: b,
		clients:  slices.Clone(clients),
		probe:    &http.Client{Timeout: 3 * time.Second},
		states:   map[string]state{},
		hot:      map[string]int{},
		slots:    map[string]chan struct{}{},
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	for _, be := range b {
		g.states[be.Name] = state{Up: true, Reason: "not checked yet"}
		if be.MaxConcurrent > 0 {
			g.slots[be.Name] = make(chan struct{}, be.MaxConcurrent)
		}
	}
	return g
}

// tryTake takes a slot without waiting. A backend with no cap always has room.
func (g *Gateway) tryTake(name string) bool {
	s := g.slots[name]
	if s == nil {
		return true
	}
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g *Gateway) give(name string) {
	if s := g.slots[name]; s != nil {
		<-s
	}
}

func (g *Gateway) key(b Backend) string {
	if b.KeyEnv == "" {
		return ""
	}
	return os.Getenv(b.KeyEnv)
}

func (g *Gateway) setState(name string, s state) {
	g.mu.Lock()
	g.states[name] = s
	g.mu.Unlock()
}

func (g *Gateway) isUp(name string) bool {
	return g.backendState(name).Up
}

func (g *Gateway) backendState(name string) state {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.states[name]
}

// CheckAll probes every backend once: /models must answer 200, and a busy PC counts as down.
func (g *Gateway) CheckAll() {
	var wg sync.WaitGroup
	for _, b := range g.backends {
		wg.Add(1)
		go func(b Backend) {
			defer wg.Done()
			g.setState(b.Name, g.check(b))
		}(b)
	}
	wg.Wait()
}

func (g *Gateway) check(b Backend) state {
	if b.KeyEnv != "" && g.key(b) == "" {
		return state{Reason: b.KeyEnv + " not set"}
	}
	req, _ := http.NewRequest("GET", strings.TrimRight(b.URL, "/")+"/models", nil)
	if k := g.key(b); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := g.probe.Do(req)
	if err != nil {
		return state{Reason: err.Error()}
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return state{Reason: "models: HTTP " + strconv.Itoa(resp.StatusCode)}
	}
	if b.Busy != nil && b.Busy.LockFile != "" {
		if held, err := os.ReadFile(expandHome(b.Busy.LockFile)); err == nil {
			return state{Reason: "locked: " + strings.TrimSpace(string(held)), deferral: "gpu_lock"}
		}
	}
	if b.Busy != nil && b.Busy.URL != "" {
		load, err := g.gpuLoad(b.Busy)
		if err != nil {
			// shortcut: sensor unreadable counts as "not busy"; Ollama answered, so the PC is on.
			log.Printf("%s: busy check failed: %v", b.Name, err)
		} else if n := g.countHot(b.Name, load > b.Busy.MaxPercent); n > 0 && n >= b.Busy.BusyChecks {
			return state{Reason: fmt.Sprintf("busy: %s %.0f%% > %.0f%% (%d checks)", b.Busy.Sensor, load, b.Busy.MaxPercent, n), deferral: "gpu_busy"}
		}
	}
	return state{Up: true}
}

type lhmNode struct {
	Text     string    `json:"Text"`
	SensorID string    `json:"SensorId"`
	Value    string    `json:"Value"`
	Children []lhmNode `json:"Children"`
}

// countHot counts checks in a row above the busy limit; a check at or below the limit resets it.
func (g *Gateway) countHot(name string, hot bool) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !hot {
		g.hot[name] = 0
		return 0
	}
	g.hot[name]++
	return g.hot[name]
}

func (g *Gateway) gpuLoad(c *BusyCheck) (float64, error) {
	resp, err := g.probe.Get(c.URL)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var root lhmNode
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&root); err != nil {
		return 0, err
	}
	if v, ok := findSensor(root, c.Sensor); ok {
		return v, nil
	}
	return 0, fmt.Errorf("sensor %q not found", c.Sensor)
}

// findSensor returns the first GPU sensor whose label matches, parsing values like "57.0 %".
func findSensor(n lhmNode, name string) (float64, bool) {
	if n.Text == name && strings.HasPrefix(n.SensorID, "/gpu") {
		f := strings.Fields(n.Value)
		if len(f) > 0 {
			if v, err := strconv.ParseFloat(f[0], 64); err == nil {
				return v, true
			}
		}
	}
	for _, c := range n.Children {
		if v, ok := findSensor(c, name); ok {
			return v, true
		}
	}
	return 0, false
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return h + p[1:]
		}
	}
	return p
}

func isPrivate(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("X-Privacy"), "private")
}

func (g *Gateway) matchClient(r *http.Request) ClientMatch {
	header := r.Header.Get("X-Client")
	for _, c := range g.clients {
		if c.Name != "" && c.Header != "" && strings.EqualFold(header, c.Header) {
			return c
		}
	}
	ua := r.UserAgent()
	for _, c := range g.clients {
		if c.Name != "" && c.UserAgent != "" && strings.Contains(ua, c.UserAgent) {
			return c
		}
	}
	return ClientMatch{Name: "Unknown"}
}

// ServeChat forwards an OpenAI chat request to the first healthy backend in config order.
// A connection error or a 5xx moves on to the next backend; a 4xx goes back to the client.
func (g *Gateway) ServeChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	start := time.Now()
	match := g.matchClient(r)
	client := match.Name
	answered := false
	defer func() { g.recordClientRequest(client, answered, time.Since(start).Seconds()) }()
	var body map[string]any
	g.metrics.mu.Lock()
	g.metrics.requests++
	g.metrics.mu.Unlock()
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body); err != nil {
		http.Error(w, "bad JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	private := isPrivate(r) || match.Private || (g.defaultPrivate && !match.Cloud)
	want, _ := body["model"].(string) // read once: forward rewrites body per backend
	var tried []string
	var full []Backend // healthy but at their concurrency cap
	for _, b := range g.candidates(want) {
		if private && !b.Local {
			continue // private data never leaves the house
		}
		if s := g.backendState(b.Name); !s.Up {
			reason := s.deferral
			if reason == "" {
				reason = "unavailable"
			}
			g.recordDeferral(b.Name, reason)
			continue
		}
		if !g.tryTake(b.Name) {
			g.recordDeferral(b.Name, "capacity")
			full = append(full, b)
			continue
		}
		g.recordQueueWait(b.Name, 0)
		done, backendAnswered, why := g.measuredForward(w, r, b, body, want, private, client)
		g.give(b.Name)
		if done {
			answered = backendAnswered
			return
		}
		tried = append(tried, why)
	}
	// Every healthy backend is full: queue on the first one instead of failing.
	if len(full) > 0 {
		b := full[0]
		g.addWaiting(b.Name, 1)
		queued := time.Now()
		select {
		case g.slots[b.Name] <- struct{}{}:
			g.addWaiting(b.Name, -1)
			g.recordQueueWait(b.Name, time.Since(queued).Seconds())
		case <-r.Context().Done():
			g.addWaiting(b.Name, -1)
			return
		}
		done, backendAnswered, why := g.measuredForward(w, r, b, body, want, private, client)
		g.give(b.Name)
		if done {
			answered = backendAnswered
			return
		}
		tried = append(tried, why)
	}
	msg := "no backend available"
	if private {
		msg += " for a private request (cloud is not allowed)"
	}
	if len(tried) > 0 {
		msg += "; tried: " + strings.Join(tried, "; ")
	}
	log.Printf("chat client=%q private=%v failed: %s", client, private, msg)
	http.Error(w, msg, http.StatusServiceUnavailable)
}

// candidates returns the backends that list the asked model in Models, in config order.
// A default model (Backend.Model) does not pin: a client that asks for the small GPU default
// still gets the fast GPU first. If no backend lists the model (e.g. "auto"), all backends qualify.
func (g *Gateway) candidates(want string) []Backend {
	var out []Backend
	for _, b := range g.backends {
		if slices.Contains(b.Models, want) {
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		return g.backends
	}
	return out
}

// forward sends one request to b. done=false means "try another backend"; answered means a reply was sent back.
// A connection error or a 5xx is a failover; a 4xx goes back to the client as it is.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, b Backend, body map[string]any, want string, private bool, client string) (done, answered bool, why string) {
	body["model"] = b.Model
	if slices.Contains(b.Models, want) {
		body["model"] = want
	}
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(r.Context(), "POST", strings.TrimRight(b.URL, "/")+"/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if k := g.key(b); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	sent := time.Now()
	resp, err := g.client.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return true, false, "" // client went away; do not blame the backend
		}
		g.setState(b.Name, state{Reason: err.Error()})
		return false, false, b.Name + ": " + err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		g.setState(b.Name, state{Reason: "HTTP " + strconv.Itoa(resp.StatusCode)})
		return false, false, b.Name + ": HTTP " + strconv.Itoa(resp.StatusCode)
	}
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.Header().Set("X-Gateway-Backend", b.Name)
	w.WriteHeader(resp.StatusCode)
	tail := &tailBuffer{max: 64 << 10}
	fb := &firstByteReader{r: resp.Body}
	copyFlush(w, io.TeeReader(fb, tail)) // streams SSE chunks as they arrive
	if resp.StatusCode < 300 {
		u, ok := parseUsage(tail.b)
		model, _ := body["model"].(string)
		if model == "" {
			model = "default"
		}
		g.recordUsage(b.Name, model, client, u, ok)
		if stream, _ := body["stream"].(bool); stream && !fb.first.IsZero() {
			g.recordStream(b.Name, model, fb.first.Sub(sent).Seconds(), time.Since(fb.first).Seconds())
		}
	}
	log.Printf("chat client=%q private=%v backend=%s status=%d", client, private, b.Name, resp.StatusCode)
	return true, true, ""
}

func copyFlush(w http.ResponseWriter, r io.Reader) {
	f, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if f != nil {
				f.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// ServeModels lists the models of backends that are up now (OpenAI format), so clients can pick one.
func (g *Gateway) ServeModels(w http.ResponseWriter, _ *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := []model{}
	seen := map[string]bool{}
	for _, b := range g.backends {
		if !g.isUp(b.Name) {
			continue
		}
		for _, m := range append([]string{b.Model}, b.Models...) {
			if m != "" && !seen[m] {
				seen[m] = true
				data = append(data, model{m, "model", b.Name})
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

func (g *Gateway) ServeHealth(w http.ResponseWriter, _ *http.Request) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(g.states)
}
