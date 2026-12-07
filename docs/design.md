# gpu-router design

## Problem

Several home apps call LLMs: a chat agent, a document Q&A app, workflow automation. The example home has two GPU machines:

- A gaming PC with a large GPU. It is fast, but its owner also plays games on it, and it is sometimes off.
- An always-on small server with an 8 GB GPU. It is slower, but always there.

Cloud APIs (Groq, OpenRouter) can be a last fallback. Before the router, each app named one machine. When that machine was busy or off, the app failed. Some of the data is private (bank statements, scanned documents, personal notes) and must never leave the house.

## Goals

1. One OpenAI-compatible endpoint, so an app changes only its `base_url`.
2. Use the fastest free GPU, and fall back when it is busy, full or down.
3. Never send private data to the cloud.
4. Do not slow down a game on the gaming PC.
5. Show what happens: which backend answered, how long it took, why a backend was skipped.

Not goals: auth, multi-tenant quotas, more than one replica.

## Architecture

```mermaid
flowchart LR
    A[Apps] -->|"/v1/chat/completions"| R["gpu-router pod<br/>k3s, always-on node"]
    R --> P["Gaming PC<br/>Ollama, try 1st"]
    R --> D["Small server<br/>Ollama, try 2nd"]
    R -.-> G["Groq, try 3rd"]
    R -.-> O["OpenRouter, try 4th"]
    R -->|"GPU sensor"| L["Libre Hardware Monitor<br/>on the gaming PC"]
    M["Prometheus + Grafana"] -->|"/metrics"| R
```

- One Go binary, standard library only. Config is one JSON file.
- A background loop checks every backend every 10 s (`/models` for health, the LHM sensor for busy). Requests read this cached state, so the routing step does not wait on a probe.
- A Helm chart runs it on k3s. The pod runs on the always-on node, so apps keep working when other nodes sleep.

## Routing

For each request, the router walks the backends in config order:

1. A private request skips every backend that is not `local`.
2. A backend that is down or busy is skipped. The skip reason goes to a metric.
3. A backend at `max_concurrent` is skipped but remembered.
4. The first backend with room gets the request. A 5xx or a connection error moves on to the next backend. A 4xx goes back to the client, because another backend would refuse the same bad request.
5. If every healthy backend was full, the request waits for a slot on the first full one. If the client disconnects, the wait stops.
6. If nothing answered, the client gets 503 with the list of what was tried.

**Why config order and not load balancing:** the backends are not equal. The big GPU runs a 27B model fully in VRAM. The 8 GB card runs smaller models, and part of a long-context model still runs on the CPU. A fixed order makes the fast GPU the default and the others real fallbacks. It also makes the behavior easy to predict and to explain.

**Why a cap of 1 on the big GPU:** it serves one request at a time well. A second request on the same GPU slows both. With a cap of 1, the second request goes to the small server at once.

## Busy check

The fast PC is also a gaming PC. The router must not start a 27B model run during a game.

- **Signal:** the `D3D 3D` GPU load from Libre Hardware Monitor. Games use the 3D engine. Ollama uses CUDA, so its own work does not show up there. The router can tell a game from its own load.
- **Debounce:** one hot sample is not enough. Desktop apps cause short spikes. With one sample, 5 of 12 requests in one test went to the slow backend for no reason. Now the PC is busy only after 3 hot checks in a row (about 30 s). One quiet check resets the count.
- **Lock file:** other programs can claim the GPU through an advisory lock file. While it exists, the router treats that PC as busy. On a node without that folder, only the sensor check runs.

## Main trade-off: privacy routing

Private requests must never go to the cloud. There are three ways to build that rule.

| Option | How | Gain | Cost |
|---|---|---|---|
| A. Opt-in header (first version) | The client sends `X-Privacy: private`. Those requests go only to local backends | Non-private requests keep the cloud fallback. No change to the OpenAI request body | A client that forgets the header can leak data to the cloud |
| B. Private by default (**chosen**) | Every request is private. A client opts in to the cloud | A forgotten header fails safe | Every client that wants the cloud must change. The cloud fallback is mostly unused |
| C. Two endpoints | A private router and a public router | The network decides, not the client | Two services, two configs, double the metrics |

**Fail closed:** a private request never falls back to the cloud. When both GPUs are busy or off, it waits for a slot or gets 503. The service is less available, but data cannot leak by accident. A clear 503 is better than a silent leak.

**Why A first:** the cloud fallback matters only for non-private work, and the header keeps that path simple for clients. The risk of A is a client without the header. Before the first cloud key went in, the router moved to option B. Client names (`X-Client`) are also counted in metrics, so an unknown client is easy to see.

**Now: private by default.** With `"default_private": true` (the recommended setting), every request is private. Only a client with `"cloud": true` in the `clients` config may reach the cloud. This is option B. A forgotten header fails safe, and an unknown client stays home. The `X-Privacy: private` header and a client's `"private": true` still force a request private. The client match trusts the `X-Client` header or the User-Agent, so the flags guard against mistakes, not against a hostile caller on the LAN.

**Things that do not change the rule:** a model name never moves a request to the cloud. The model rule picks among the allowed backends only. The privacy filter runs first.

## Model choice

- A model in a backend's `models` list is pinned. Only backends that list it get the request. If they all fail, the client gets 503, not a different model. A client that asks for a small model gets that model.
- A default model does not pin. A client that asks for the small server's default model still gets the gaming PC first, with the gaming PC's default. This lets an agent always get the best free GPU.

## Observability

- `/metrics` in Prometheus text format, hand-written with no client library.
- Per backend and model: requests, duration histogram, queue wait, time to first token, generation time, prompt and completion tokens.
- Skip reasons with bounded values: `gpu_busy`, `gpu_lock`, `unavailable`, `capacity`.
- Per client: requests by outcome, duration, tokens.
- Labels hold no prompt text and no lock owner. That is the same privacy rule as the routing, applied to metrics.

## Deployment

- A small k3s cluster. Any Kubernetes works.
- The router pod can be pinned to an always-on node (nodeSelector and toleration). A taint on that node keeps other pods off it.
- No registry: the image is built for amd64 and imported into the node's containerd.
- One replica, because the health state and the queues are in memory. Two replicas would each think they had the big GPU's only slot.

## Limits and next steps

- No auth. Keep the router on a private network (LAN or VPN).
- No Ollama native API and no embeddings. Apps that use them cannot move yet.
- No failover after the first streamed byte.
- Give `"cloud": true` only to clients that never send private data.
