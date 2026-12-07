# gpu-router

One OpenAI-compatible endpoint in front of your home GPU machines (Ollama) and optional cloud fallbacks. Apps change only their `base_url`. The router picks a free GPU, skips a gaming PC while you play, and keeps private requests off the cloud.

It is one small Go binary with no dependencies outside the standard library. It exports Prometheus metrics and ships with a Helm chart.

Why and how it works: [docs/design.md](docs/design.md).

## Features

- **Routing:** the router tries the backends in config order. It skips a backend that is down, busy or full.
- **Failover:** a connection error or a 5xx moves the request to the next backend. A 4xx goes back to the client.
- **Privacy:** with `"default_private": true` every request is private, unless its client has `"cloud": true` in the `clients` list. A request with the header `X-Privacy: private`, or from a client with `"private": true`, is always private. Private requests go only to `local` backends and never fall back to the cloud. If no local backend can answer, the client gets 503.
- **Queue:** `max_concurrent` caps the requests in flight per backend. A request goes to the next backend with room. When all healthy backends are full, it waits for a slot on the first one.
- **Busy PC:** `busy_check` reads one GPU sensor from [Libre Hardware Monitor](https://github.com/LibreHardwareMonitor/LibreHardwareMonitor)'s web server (`/data.json`). `D3D 3D` rises for games, not for CUDA inference. The PC counts as busy after `busy_checks` hot checks in a row, or while the optional lock file exists.
- **Models:** a model named in a backend's `models` list goes only to the backends that list it. Any other name (for example `auto`) can go to any backend, and that backend uses its default `model`. `GET /v1/models` lists the models of the backends that are up.
- **Clients:** the `clients` list names callers by the `X-Client` header, then by a User-Agent substring. Other callers are `Unknown`. The name is a metric label.
- **Keys:** a cloud key comes from the environment variable named in `key_env`. A backend without its key stays down. Keys never go in the config file.

## Endpoints

| Path | Use |
|---|---|
| `POST /v1/chat/completions` | Chat, streaming or not. The response header `X-Gateway-Backend` names the backend that answered. |
| `GET /v1/models` | Models of the backends that are up. |
| `GET /healthz` | State of each backend (JSON). |
| `GET /metrics` | Prometheus metrics. |

## Quick start

Requires Go 1.25.3 or newer.

```bash
cp config.example.json config.json
```

Edit `config.json` (see below), then:

```bash
go run . -config config.json
```

```bash
curl localhost:8088/healthz
```

```bash
curl localhost:8088/v1/chat/completions -H 'X-Client: chat-agent' -d '{"messages":[{"role":"user","content":"hi"}]}'
```

Point any OpenAI client at `http://<router-host>:8088/v1`.

## Configure backends

`config.json` holds global settings, a `clients` list and a `backends` list. Order matters: the router tries backends top to bottom.

| Backend field | Meaning |
|---|---|
| `name` | Label in logs, metrics and the `X-Gateway-Backend` header. |
| `url` | OpenAI-compatible base URL, for example `http://gpu-box.lan:11434/v1` for Ollama. |
| `model` | Default model, used when the request does not pin one. |
| `models` | Extra models this backend serves. A request for one of them goes only to backends that list it. |
| `local` | `true` = runs on your own hardware. Only local backends get private requests. |
| `max_concurrent` | Requests in flight at once. `0` = no limit. |
| `key_env` | Name of the env var with the API key (cloud backends). |
| `busy_check` | Optional: `url` of Libre Hardware Monitor `data.json`, `sensor` name, `max_percent`, `busy_checks` in a row, optional `lock_file`. |

| Client field | Meaning |
|---|---|
| `name` | Label in metrics. |
| `header` | Match on the `X-Client` header (case-insensitive). |
| `user_agent` | Match on a User-Agent substring. |
| `cloud` | `true` = this client may use cloud backends when `default_private` is on. |
| `private` | `true` = every request from this client is private. |

Cloud keys stay in the environment:

```bash
export GROQ_API_KEY=...
```

## Privacy routing: the trade-off

Set `"default_private": true` (the code default is `false`, so set it on purpose). Then every request stays on `local` backends unless its client is marked `"cloud": true`. A client that forgets a header fails safe: it gets a 503 when the local GPUs cannot answer, never a silent trip to the cloud.

The cost: the cloud fallback works only for clients you mark. Mark only clients that never send private data. Client names come from the `X-Client` header or the User-Agent, so this guards against mistakes, not against a hostile caller on your network. The design doc compares the options.

## Run on Kubernetes

The chart is in `charts/gpu-router`. Build the image and make it available to your cluster (a registry, or import it into the node's containerd):

```bash
docker build -t gpu-router:0.1.1 .
```

```bash
helm upgrade --install gpu-router charts/gpu-router -n gpu-router --create-namespace --set-file configJson=config.json
```

- The Service is a NodePort on `30088`.
- Cloud keys can come from an existing Secret (`--set keysSecret=<name>`). Its keys become env vars.
- `lockDir` mounts a host folder read-only at `/gpu-locks` for the lock file check.
- `nodeSelector` and `tolerations` pin the pod to an always-on node.
- Run one replica only. Health state and queues are in memory.
- The image is distroless, runs as user 65532, and has a read-only root file system. Probes call `/healthz`.

## Metrics

`/metrics` exports counters and histograms per backend, model and client: requests, failovers, skip reasons (`gpu_busy`, `gpu_lock`, `unavailable`, `capacity`), queue wait, time to first token, generation time and tokens. Labels hold no prompt data.

A minimal Prometheus scrape job:

```yaml
scrape_configs:
  - job_name: gpu-router
    static_configs:
      - targets: ["router-host:30088"]
```

## Test

```bash
go test -race ./...
```

## Limits

- No auth. Keep the router on a private network.
- No Ollama native API (`/api/chat`) and no embeddings yet.
- No failover in the middle of a streamed reply. Once the first byte goes to the client, a failure ends the request.

## License

MIT. See [LICENSE](LICENSE).
