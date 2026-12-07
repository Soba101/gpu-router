package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	path := flag.String("config", "config.json", "config file")
	listen := flag.String("listen", "", "listen address; overrides the config (a pod needs :8088, not 127.0.0.1)")
	flag.Parse()
	raw, err := os.ReadFile(*path)
	if err != nil {
		log.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		log.Fatalf("config: %v", err)
	}
	if len(cfg.Backends) == 0 {
		log.Fatal("config: no backends")
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8088"
	}
	if cfg.HealthEverySecs <= 0 {
		cfg.HealthEverySecs = 10
	}

	g := NewGateway(cfg.Backends, cfg.Clients...)
	g.defaultPrivate = cfg.DefaultPrivate
	g.CheckAll()
	go func() {
		for range time.Tick(time.Duration(cfg.HealthEverySecs) * time.Second) {
			g.CheckAll()
		}
	}()

	log.Printf("listening on %s with %d backends", cfg.Listen, len(cfg.Backends))
	log.Fatal(http.ListenAndServe(cfg.Listen, g.routes()))
}

func (g *Gateway) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", g.ServeChat)
	mux.HandleFunc("/v1/models", g.ServeModels)
	mux.HandleFunc("/healthz", g.ServeHealth)
	mux.HandleFunc("GET /metrics", g.serveMetrics)
	return mux
}
