package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// usage is the OpenAI "usage" object that Ollama's /v1 returns (streams only with stream_options.include_usage).
type usage struct {
	PromptTokens        uint64 `json:"prompt_tokens"`
	CompletionTokens    uint64 `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens uint64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type tokenCounts struct {
	prompt, completion, cached, withUsage, withoutUsage uint64
}

// tailBuffer keeps the last max bytes written, so the usage object at the end of a reply can be read.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append(t.b[:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

// parseUsage reads the last "usage" object in a reply body or SSE stream.
// shortcut: assumes usage is in the last 64 KB, which holds for OpenAI-style replies (usage comes last).
func parseUsage(tail []byte) (usage, bool) {
	key := []byte(`"usage":`)
	for end := len(tail); end > 0; {
		i := bytes.LastIndex(tail[:end], key)
		if i < 0 {
			return usage{}, false
		}
		var u *usage
		if err := json.NewDecoder(bytes.NewReader(tail[i+len(key):])).Decode(&u); err == nil && u != nil {
			return *u, true
		}
		end = i // "usage": null or broken: look further back
	}
	return usage{}, false
}

func (g *Gateway) recordUsage(backend, model, client string, u usage, ok bool) {
	g.metrics.mu.Lock()
	defer g.metrics.mu.Unlock()
	v := g.metrics.backends[backend]
	if v.tokens == nil {
		v.tokens = make(map[string]tokenCounts)
	}
	t := v.tokens[model]
	if ok {
		t.prompt += u.PromptTokens
		t.completion += u.CompletionTokens
		t.cached += u.PromptTokensDetails.CachedTokens
		t.withUsage++
		c := g.metrics.clients[client]
		c.tokens.prompt += u.PromptTokens
		c.tokens.completion += u.CompletionTokens
		c.tokens.withUsage++
		g.metrics.clients[client] = c
	} else {
		t.withoutUsage++
	}
	v.tokens[model] = t
	g.metrics.backends[backend] = v
}

func writeTokenMetrics(out *strings.Builder, snapshot map[string]backendMetrics) {
	type row struct {
		name string
		help string
		get  func(tokenCounts) uint64
	}
	rows := []row{
		{"gpu_router_prompt_tokens_total", "Prompt tokens reported in replies (usage).", func(t tokenCounts) uint64 { return t.prompt }},
		{"gpu_router_completion_tokens_total", "Generated tokens reported in replies (usage).", func(t tokenCounts) uint64 { return t.completion }},
		{"gpu_router_cached_prompt_tokens_total", "Prompt tokens served from the prompt cache (usage.prompt_tokens_details.cached_tokens).", func(t tokenCounts) uint64 { return t.cached }},
		{"gpu_router_replies_with_usage_total", "Successful replies that carried a usage object.", func(t tokenCounts) uint64 { return t.withUsage }},
		{"gpu_router_replies_without_usage_total", "Successful replies without usage (e.g. a stream without include_usage). Their tokens are unknown, not zero.", func(t tokenCounts) uint64 { return t.withoutUsage }},
	}
	names := make([]string, 0, len(snapshot))
	for n := range snapshot {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, r := range rows {
		fmt.Fprintf(out, "# HELP %s %s\n# TYPE %s counter\n", r.name, r.help, r.name)
		for _, n := range names {
			for model, t := range snapshot[n].tokens {
				fmt.Fprintf(out, "%s{backend=%s,model=%s} %d\n", r.name, metricLabel(n), metricLabel(model), r.get(t))
			}
		}
	}
}
