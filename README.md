# Bellwether

Incident response for AI agents. Bellwether sits between your agent and the
model provider, watches every call, and (as the roadmap lands) stops runaway
agents, alerts your team, and writes the postmortem.

**v0.1 is the invisible gateway:** a small Go proxy for OpenAI- and
Anthropic-style APIs that records, for every call, the model, token usage,
estimated cost, latency, status and run id, without ever touching your prompts.

## Promises (enforced by tests)

- **Fail-open.** Nothing on the request path depends on a database or another
  service. If event recording is slow or full, events are dropped and counted;
  your calls are never delayed or failed.
- **Streaming is never buffered.** Server-sent events are flushed immediately.
- **Your provider key passes through.** It is forwarded untouched and never
  logged or stored.
- **No content stored.** Events hold metadata only, never prompts or completions.
- **Fixed upstreams.** The request path cannot choose where traffic goes.

## Quick start

```bash
go build -o bellwether ./cmd/bellwether
./bellwether keygen        # prints a key (once) and its hash
export BELLWETHER_KEYS='myproject:<hash from keygen>'
./bellwether
```

Point your agent at Bellwether and add the key header:

```python
from openai import OpenAI
client = OpenAI(
    base_url="http://localhost:8080/openai/v1",
    default_headers={"X-Bellwether-Key": "bw_live_..."},
)
```

```python
import anthropic
client = anthropic.Anthropic(
    base_url="http://localhost:8080/anthropic",
    default_headers={"X-Bellwether-Key": "bw_live_..."},
)
```

For n8n / Make style tools, set the provider base URL to
`https://<your-gateway>/openai/v1` (or `/anthropic`) and add the
`X-Bellwether-Key` custom header.

Optionally group calls into one agent run with `X-Bellwether-Run-Id: <id>`.

## What you get

One JSON line per call on stdout, for example:

```json
{
  "id": "call_ab12",
  "project": "myproject",
  "provider": "openai",
  "model": "gpt-4o-mini",
  "status": 200,
  "duration_ms": 812,
  "input_tokens": 1000,
  "output_tokens": 500,
  "cost_micros": 450,
  "cost_known": true,
  "run_id": "run-42"
}
```

`cost_micros` is millionths of a US dollar. Prometheus metrics are at
`/metrics` on the admin port (default `127.0.0.1:9090`), with `/healthz` and
`/readyz`.

## Configuration

| Variable                        | Default                     | Meaning                                                  |
| ------------------------------- | --------------------------- | -------------------------------------------------------- |
| `BELLWETHER_KEYS`               | none                        | `name:sha256hex,...` from `bellwether keygen`. Required. |
| `BELLWETHER_AUTH_DISABLED`      | false                       | Local development only.                                  |
| `BELLWETHER_LISTEN`             | `:8080`                     | Gateway address.                                         |
| `BELLWETHER_ADMIN_LISTEN`       | `127.0.0.1:9090`            | Health and metrics. Keep private.                        |
| `BELLWETHER_UPSTREAM_OPENAI`    | `https://api.openai.com`    |                                                          |
| `BELLWETHER_UPSTREAM_ANTHROPIC` | `https://api.anthropic.com` |                                                          |
| `BELLWETHER_PRICES_FILE`        | none                        | JSON price overrides (below).                            |
| `BELLWETHER_MAX_BODY_MB`        | 64                          | Largest request body.                                    |
| `BELLWETHER_UPSTREAM_TIMEOUT`   | 10m                         | Wait for provider response headers.                      |
| `BELLWETHER_EVENT_BUFFER`       | 10000                       | Event queue size before dropping.                        |
| `BELLWETHER_EVENTS_LOG`         | stdout                      | `off` to silence event lines.                            |

### Prices

Model prices change often. The built-in table is a small seed and may be out of
date. Models without a price are reported as `cost_known: false` and counted in
`bellwether_cost_unknown_total`. Add or correct prices (USD per million tokens)
with a file:

```json
{
  "my-model-prefix": {
    "input": 3,
    "output": 15,
    "cache_read": 0.3,
    "cache_write": 3.75
  }
}
```

## Deploy

```bash
docker build -t bellwether .
docker run -p 8080:8080 -e BELLWETHER_KEYS='myproject:<hash>' bellwether
```

Run it behind TLS (a load balancer or Caddy/nginx). Do not publish port 9090.

## Development

```bash
make test     # vet + race-detector tests
make build
```

## Roadmap

0.2 guard rails (spend cap, loop detection, circuit breaker, Slack alert) ·
0.3 dashboard · 0.4 hosted cloud and billing · 0.5 deploy watch, OpenTelemetry
intake · 1.0 teams.

## License

Apache-2.0 (add a LICENSE file before publishing).
