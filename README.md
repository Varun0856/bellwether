# Bellwether

**Incident response for AI agents: detect, act, explain.**

Bellwether sits between your AI agents and OpenAI or Anthropic. It watches every call, stops a runaway agent before it burns money, tells your team in Slack or Teams, and writes a plain-English postmortem of what happened.

You change one thing in your agent: the base URL. No SDK, no code rewrite.

```
 your agent ──▶ Bellwether ──▶ OpenAI / Anthropic
 (n8n, LangChain,   │
  your own code)    ├─ blocks the bad call            (HTTP 429 + Retry-After)
                    ├─ alerts Slack / Teams / webhook
                    ├─ saves the incident in Postgres
                    └─ writes a postmortem with Claude
                                  │
                                  ▼
                      browser dashboard (read-only)
```

## What it does

|                           |                                                                                                                                                                  |
| ------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Daily budgets**         | Cap spend per project. At the cap, calls get `429` with `Retry-After` until 00:00 UTC.                                                                           |
| **Loop breaker**          | An agent that repeats the same request (or gets the same usage) N times in a row is paused for a cooldown. Other runs are untouched.                             |
| **Concurrency cap**       | Limit calls in flight per project, so one stuck workflow cannot flood the provider.                                                                              |
| **Alerts**                | One message per incident to Slack, Microsoft Teams, and/or a signed JSON webhook.                                                                                |
| **Postmortems**           | Claude writes a short explanation of each incident from call metadata only. Prompts and replies are never stored.                                                |
| **Dashboard**             | Live status per project, spend chart, incident list with postmortems.                                                                                            |
| **Streaming**             | Streamed replies pass through unbuffered; first bytes arrive as fast as the provider sends them.                                                                 |
| **Observe mode**          | Run with `BELLWETHER_MODE=observe` first: everything is detected and alerted, nothing is ever blocked. Tune thresholds on real traffic, then switch blocking on. |
| **Budget warnings**       | Heads-up alerts before the cap, at levels you choose (default 80%).                                                                                              |
| **Degraded mode**         | `/v1/status` and the dashboard say when guard rails are weaker than configured (no database, database down, today's spend not loaded).                           |
| **Fail-open or closed**   | Your choice for budgets during a database outage after a restart. Default is open: calls keep flowing.                                                           |
| **Unpriced-model alerts** | The first call with a model that has no price sends one alert, so you add its price instead of finding out from a surprise bill.                                 |

## Quick start: try the demo (2 minutes, no keys, no money)

Needs Go (see `go.mod` for the version) and, for history and incidents, Docker for a throwaway Postgres.

```bash
make db        # throwaway Postgres on localhost:5433 (needs Docker)
make demo      # fake provider + three scripted agents + dashboard
```

Open the dashboard URL printed in the terminal, paste the dashboard key it shows, and use the **Try it** buttons: make an agent loop, blow a budget, send wrong keys. Incidents appear within about 30 seconds.

Without Postgres the demo still runs; the dashboard shows live status but no history.

## Run it for real

### 1. Build

```bash
make build            # produces bin/bellwether
# or: docker compose --profile app up --build
```

### 2. Create keys

```bash
bin/bellwether keygen          # gateway key for an agent
bin/bellwether keygen read --all   # read-only dashboard key that sees every project
bin/bellwether keygen read myproject   # read-only key for one project
```

`keygen` prints the key **once** (give it to the agent) and a `name:hash` line (give it to the server). The name before the colon is the project name; choose it yourself. Only hashes are stored on the server.

```bash
export BELLWETHER_KEYS='myproject:<hash from keygen>'
export BELLWETHER_READ_KEYS='*:<hash from keygen read --all>'
```

### 3. Start

```bash
export BELLWETHER_DATABASE_URL='postgres://user:pass@host:5432/bellwether?sslmode=disable'
export BELLWETHER_API_LISTEN=127.0.0.1:9091       # dashboard + API
export BELLWETHER_PROJECT_BUDGETS_USD='myproject:25'
export BELLWETHER_SLACK_WEBHOOK_URL='https://hooks.slack.com/services/...'   # optional
export BELLWETHER_ANTHROPIC_API_KEY='sk-ant-...'  # optional: enables postmortems
bin/bellwether
```

The database schema is created automatically on first start.

Check your alert channel before you need it:

```bash
bin/bellwether test-alert
```

Before you deploy, check your settings without starting anything:

```bash
bin/bellwether check
```

It says what will be on, and flags the risky things: no budgets, no database, no alert channel, observe mode.

**Recommended rollout:** start with `BELLWETHER_MODE=observe` for a few days. Watch the alerts and the dashboard, adjust `BELLWETHER_LOOP_THRESHOLD` and the budgets, then remove the setting to start blocking.

### 4. Point your agent at it

Add the `X-Bellwether-Key` header and change the base URL. Your own provider key goes through unchanged.

**OpenAI SDK (Python)**

```python
from openai import OpenAI
client = OpenAI(
    base_url="http://localhost:8080/openai/v1",
    default_headers={"X-Bellwether-Key": "bw_live_..."},
)
```

**Anthropic SDK (Python)**

```python
import anthropic
client = anthropic.Anthropic(
    base_url="http://localhost:8080/anthropic",
    default_headers={"X-Bellwether-Key": "bw_live_..."},
)
```

**n8n, Make, and other tools** work if the node lets you set a custom base URL and a custom header. Use `http://<host>:8080/openai/v1` or `http://<host>:8080/anthropic`.

**Group calls into runs.** Add `X-Bellwether-Run-Id: <anything>` (an agent run, a workflow execution, a conversation). Loop detection and pausing then apply to that run only. Without it, the whole project counts as one run.

### 5. Open the dashboard

Visit `http://localhost:9091` and paste a `bw_read_` key.

## What your agent sees when Bellwether acts

A blocked call returns **HTTP 429** with a `Retry-After` header (seconds) and a JSON body:

```json
{
  "error": {
    "type": "bellwether_budget_exceeded",
    "message": "The daily budget for this project is used up. Calls resume at 00:00 UTC."
  }
}
```

| `error.type`                          | Meaning                                                                                                                 |
| ------------------------------------- | ----------------------------------------------------------------------------------------------------------------------- |
| `bellwether_budget_exceeded`          | Project hit its daily budget.                                                                                           |
| `bellwether_loop_detected`            | This run repeated itself; paused until the cooldown ends.                                                               |
| `bellwether_concurrency_limit`        | Too many calls in flight for this project.                                                                              |
| `bellwether_budget_state_unavailable` | Only with `BELLWETHER_BUDGET_FAIL_MODE=closed`: today's spend is still loading after a restart. Retry in a few seconds. |
| `bellwether_invalid_key`              | Missing or wrong `X-Bellwether-Key` (HTTP 401).                                                                         |
| `bellwether_too_many_failures`        | Too many wrong keys from this address (HTTP 429).                                                                       |

Official SDKs treat 429 as "slow down and retry", which is the behaviour you want.

## Configuration

Everything is an environment variable. Everything has a safe default except API keys.

### Core

| Variable                             | Default                     | Meaning                                                                                                      |
| ------------------------------------ | --------------------------- | ------------------------------------------------------------------------------------------------------------ |
| `BELLWETHER_KEYS`                    | none                        | Gateway keys: `project:sha256hash`, comma or newline separated. Required unless auth is disabled.            |
| `BELLWETHER_KEYS_FILE`               | none                        | Same format in a file, reloaded when it changes (about every 5 s) or on `SIGHUP`. Adds to `BELLWETHER_KEYS`. |
| `BELLWETHER_LISTEN`                  | `:8080`                     | Gateway address.                                                                                             |
| `BELLWETHER_ADMIN_LISTEN`            | `127.0.0.1:9090`            | `/healthz`, `/readyz`, `/metrics`. Keep it private.                                                          |
| `BELLWETHER_UPSTREAM_OPENAI`         | `https://api.openai.com`    | Provider base URL. Any OpenAI-compatible server works.                                                       |
| `BELLWETHER_UPSTREAM_ANTHROPIC`      | `https://api.anthropic.com` | Provider base URL.                                                                                           |
| `BELLWETHER_ALLOW_INSECURE_UPSTREAM` | `false`                     | Allow `http://` upstreams (local models, tests).                                                             |
| `BELLWETHER_UPSTREAM_TIMEOUT`        | `10m`                       | Per-call timeout.                                                                                            |
| `BELLWETHER_MAX_BODY_MB`             | `64`                        | Largest request body accepted.                                                                               |
| `BELLWETHER_AUTH_DISABLED`           | `false`                     | Local development only. The API then must listen on loopback.                                                |

### Guard rails

| Variable                          | Default   | Meaning                                                                                                                                                                                            |
| --------------------------------- | --------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `BELLWETHER_DAILY_BUDGET_USD`     | none      | Default daily budget per project.                                                                                                                                                                  |
| `BELLWETHER_PROJECT_BUDGETS_USD`  | none      | Per-project budgets, `name:usd,name2:usd`. Overrides the default.                                                                                                                                  |
| `BELLWETHER_LOOP_THRESHOLD`       | `10`      | Identical requests (or identical usage) in a row that trip the breaker. `0` turns it off.                                                                                                          |
| `BELLWETHER_LOOP_COOLDOWN`        | `5m`      | How long a tripped run stays blocked.                                                                                                                                                              |
| `BELLWETHER_MAX_CONCURRENT`       | `0`       | Calls in flight per project. `0` means no cap.                                                                                                                                                     |
| `BELLWETHER_PRICES_FILE`          | built-in  | Your own price table (see Limits).                                                                                                                                                                 |
| `BELLWETHER_MODE`                 | `enforce` | `observe` detects and alerts but never blocks. Start here in production.                                                                                                                           |
| `BELLWETHER_BUDGET_WARN_PERCENTS` | `80`      | Heads-up alert levels, e.g. `50,80,90`. `off` for none.                                                                                                                                            |
| `BELLWETHER_BUDGET_FAIL_MODE`     | `open`    | `closed` refuses calls for budgeted projects until today's spend is loaded from the database (after a restart). `open` lets them through, so budgets are under-counted until the database answers. |

### Alerts and postmortems

| Variable                       | Default             | Meaning                                                                 |
| ------------------------------ | ------------------- | ----------------------------------------------------------------------- |
| `BELLWETHER_SLACK_WEBHOOK_URL` | none                | Slack incoming webhook (https).                                         |
| `BELLWETHER_TEAMS_WEBHOOK_URL` | none                | Microsoft Teams "Workflows" webhook (https).                            |
| `BELLWETHER_WEBHOOK_URL`       | none                | Generic JSON webhook. https, or http on localhost only.                 |
| `BELLWETHER_WEBHOOK_SECRET`    | none                | 16+ characters; signs generic webhook requests.                         |
| `BELLWETHER_ANTHROPIC_API_KEY` | none                | Your Anthropic key, used only to write postmortems. Needs the database. |
| `BELLWETHER_POSTMORTEM_MODEL`  | `claude-sonnet-5-5` | Model for postmortems.                                                  |

### Storage and dashboard

| Variable                              | Default | Meaning                                                             |
| ------------------------------------- | ------- | ------------------------------------------------------------------- |
| `BELLWETHER_DATABASE_URL`             | none    | Postgres URL. Without it, history and budgets are lost on restart.  |
| `BELLWETHER_REQUIRE_DATABASE`         | `false` | Refuse to start if the database is unreachable.                     |
| `BELLWETHER_API_LISTEN`               | off     | Address for the dashboard and read-only API, e.g. `127.0.0.1:9091`. |
| `BELLWETHER_READ_KEYS`                | none    | Read-only keys, `project:hash` or `*:hash` for all projects.        |
| `BELLWETHER_READ_KEYS_FILE`           | none    | Same, reloadable file.                                              |
| `BELLWETHER_API_ALLOWED_ORIGIN`       | none    | One browser origin allowed to call the API (CORS).                  |
| `BELLWETHER_EVENTS_RETENTION_DAYS`    | `90`    | How long call records are kept. `0` keeps forever.                  |
| `BELLWETHER_INCIDENTS_RETENTION_DAYS` | `365`   | How long incidents and postmortems are kept. `0` keeps forever.     |

### Hardening and tuning

| Variable                      | Default  | Meaning                                                                                                 |
| ----------------------------- | -------- | ------------------------------------------------------------------------------------------------------- |
| `BELLWETHER_AUTH_FAIL_LIMIT`  | `30`     | Wrong keys per minute per address before it gets 429. `0` turns it off. A correct key is never limited. |
| `BELLWETHER_CLIENT_IP_HEADER` | none     | Header your reverse proxy sets with the caller's address, e.g. `X-Forwarded-For`.                       |
| `BELLWETHER_EVENT_BUFFER`     | `10000`  | Call records waiting to be saved. When full, records are dropped, never calls delayed.                  |
| `BELLWETHER_EVENTS_LOG`       | `stdout` | Set to `off` to stop logging one line per call.                                                         |

## Alerts

Each incident sends one alert, then a second message with the postmortem when it is ready.

**Slack:** create an incoming webhook and set `BELLWETHER_SLACK_WEBHOOK_URL`.

**Teams:** create a Workflow with the trigger "When a Teams webhook request is received" and a "Post card in a chat or channel" action; use its URL as `BELLWETHER_TEAMS_WEBHOOK_URL`.

**Generic webhook:** Bellwether POSTs JSON:

```json
{
  "event": "incident",
  "reason": "loop_detected",
  "project": "myproject",
  "run": "myproject/run-42",
  "detail": "10 identical requests in a row (gpt-4o-mini); blocked for 5m0s",
  "time": "2026-12-07T06:30:00Z",
  "message": "Bellwether: Run paused: possible loop\nProject: myproject\n..."
}
```

`event` is `incident` or `postmortem` (the latter also carries `postmortem`). Fields are only ever added, never renamed. `reason` is `loop_detected`, `budget_exceeded`, `budget_warning` or `unpriced_model`.

If `BELLWETHER_WEBHOOK_SECRET` is set, each request carries `X-Bellwether-Timestamp` and `X-Bellwether-Signature: sha256=<hex>`, the HMAC-SHA256 of `"<timestamp>.<raw body>"`. Verify it like this:

```python
import hmac, hashlib, time

def verify(secret: str, timestamp: str, body: bytes, signature: str) -> bool:
    if abs(time.time() - int(timestamp)) > 300:      # reject old requests
        return False
    expected = "sha256=" + hmac.new(
        secret.encode(), timestamp.encode() + b"." + body, hashlib.sha256
    ).hexdigest()
    return hmac.compare_digest(expected, signature)
```

Alerts are sent from a background queue with retries. A slow or broken channel can never delay or fail an agent's call, and one failing channel does not block the others.

## Dashboard and API

The dashboard is served by the API port and needs a `bw_read_` key. It shows:

- **Right now:** per project, spend against budget, calls running, runs paused.
- **Spend:** 7, 14 or 30 days, with a table view.
- **Incidents:** newest first; expand one for its postmortem.

The same data is available as JSON (send `X-Bellwether-Key: bw_read_...`):

| Endpoint                     | Returns                                                                |
| ---------------------------- | ---------------------------------------------------------------------- |
| `GET /v1/status`             | Live spend, budget, calls in flight, paused runs per project.          |
| `GET /v1/incidents?limit=50` | Incidents with postmortems. Needs the database.                        |
| `GET /v1/usage?days=7`       | Daily spend, calls, blocked calls, errors, tokens. Needs the database. |

A read key can never make a provider call, and a gateway key can never read the API. A read key scoped to one project sees only that project; a `*` key sees all.

## Deploying

**Docker Compose** (starts Postgres and the gateway):

```bash
# put your settings (keys, database URL, webhooks) in a .env file next to docker-compose.yml
docker compose --profile app up -d --build
```

Use `restart: unless-stopped` on the gateway service. The image includes a health check (`bellwether healthcheck`), so Docker marks it unhealthy if it stops answering.

**TLS:** Bellwether speaks plain HTTP. Put a reverse proxy in front for HTTPS, and keep the admin port private. For example with Caddy:

```
bellwether.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

Set `BELLWETHER_CLIENT_IP_HEADER=X-Forwarded-For` so wrong-key rate limiting sees the real caller.

**Rotating keys:** edit the file named in `BELLWETHER_KEYS_FILE`. It is picked up within about 5 seconds (or send `SIGHUP`), with no restart. A broken or empty file is refused and the old keys keep working.

**Monitoring:** `GET :9090/metrics` (Prometheus format) includes `bellwether_blocked_total{reason}`, `bellwether_incidents_total{reason}`, `bellwether_auth_failures_total`, `bellwether_database_up`, `bellwether_*_alerts_sent|failed|dropped`, and key reload counters. `/healthz` is liveness; `/readyz` turns 503 during shutdown.

**Shutdown:** on `SIGTERM` the gateway finishes in-flight calls (including streams), flushes saved events and alerts, then exits.

## Privacy and security

- **No prompts or replies are stored.** Bellwether records metadata only: project, run id, model, token counts, cost, status, timing. The loop breaker hashes each request body as it streams through and keeps only a number. Postmortems are written from that metadata.
- **Your provider key is never stored.** It passes through to the provider in the `Authorization` header. Bellwether's own headers are removed before forwarding.
- **Keys are stored as SHA-256 hashes.** Gateway keys (`bw_live_`) and read keys (`bw_read_`) are separate and cannot be swapped.
- **Postmortems send metadata to Anthropic** using the key you supply, and only when you set one.
- The dashboard runs under a strict Content-Security-Policy with no inline scripts.

## Known limits

Be aware of these before relying on it:

- **Single instance.** Budgets, loop streaks and concurrency caps live in one process's memory. Do not run two gateways behind a load balancer yet. Restart restores today's spend from the database.
- **If the gateway process dies, agents lose their route** until it restarts. Use a restart policy and health checks.
- **Events can be dropped** if the database is down for a long time with a full buffer; spend history then undercounts. Calls are never delayed by this.
- **Prices come from a built-in table.** A model that is not in it is estimated deliberately high so it can never slip past a budget, which means budgets may trip early for new models. The first such call raises an `unpriced_model` alert and the dashboard shows a banner. Supply `BELLWETHER_PRICES_FILE` to price your models exactly, and keep it up to date.
- **A budget stops new calls, not calls already running.** A call in flight when the budget is reached (including a stream) finishes. Spend can overshoot by what was in flight.
- **Retries after a 429.** The official OpenAI and Anthropic SDKs retry a few times with a delay and honour `Retry-After`. A loop block uses a long `Retry-After` (the cooldown), so retries do not pile up. Keep SDK `max_retries` low (2 or less) for agents behind Bellwether.
- **Without `X-Bellwether-Run-Id`, a loop pauses the whole project.** Always send a run id.
- **Loop detection catches an agent repeating the same request or getting the same usage.** An agent whose conversation grows every turn will not look identical.
- Budgets reset at 00:00 UTC.

## Development

```bash
make test        # unit tests with the race detector
make selftest    # start the real binary twice (enforce and observe) and check 21 behaviours end to end
make demo        # browser demo with Try-it buttons
make db          # throwaway Postgres in Docker on :5433
make help        # all targets
```

`make selftest` needs no Docker and spends no money. With `BELLWETHER_DATABASE_URL` set to a test database it also checks that incidents are stored and served. Never point it at a database you care about.

**Load test** (measures added latency by comparing direct and through-the-gateway runs):

```bash
go run ./cmd/loadtest fake -addr 127.0.0.1:5555 -latency 20ms &
BELLWETHER_UPSTREAM_OPENAI=http://127.0.0.1:5555 BELLWETHER_ALLOW_INSECURE_UPSTREAM=true \
  BELLWETHER_KEYS='<project:hash>' bin/bellwether &
go run ./cmd/loadtest -url http://127.0.0.1:5555/openai/v1/chat/completions -c 50 -d 20s
go run ./cmd/loadtest -url http://127.0.0.1:8080/openai/v1/chat/completions -key bw_live_... -c 50 -d 20s
```

## Contributing and security

Issues and pull requests are welcome; see [CONTRIBUTING.md](CONTRIBUTING.md). To report a vulnerability privately, see [SECURITY.md](SECURITY.md).

## License

Apache-2.0.
