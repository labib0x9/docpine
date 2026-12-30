# Architecture

Docpine is an authenticated lab runner split into two services. The HTTP API handles identity, labs, and SSE delivery; a separate worker service consumes run jobs and owns all Docker interaction. RabbitMQ carries both jobs and execution events, and PostgreSQL stores durable state.

## Services

| Service | Entry point | Responsibility |
| --- | --- | --- |
| API | `cmd/docpine` | OAuth, user/profile, labs, repository, run and result endpoints, SSE event bridge |
| Worker | `cmd/docpine-worker` | Consume run jobs, clone repositories, execute lab commands, publish events |
| PostgreSQL | external | Users, sessions, labs, saved repos, runs, results |
| RabbitMQ | external | Durable job queue plus fanout exchange for live run events |
| Docker | worker host | One-shot isolated lab containers |

## Packages

| Component | Package | Responsibility |
| --- | --- | --- |
| HTTP handlers | `internal/handler` | OAuth, auth middleware, labs, runs, results, SSE endpoints |
| Middleware | `internal/middleware` | Request id, structured logging, CORS, Turnstile verification |
| Domain models | `internal/model` | `User`, `Session`, `Lab`, `UserRepo`, `LabRun`, `LabResult` |
| Persistence | `internal/repository` | SQL for users/sessions and labs/runs/results |
| Services | `internal/service` | Repo normalization, run creation, ownership checks, session parsing |
| Queue | `internal/queue` | Job publish/consume and event publish/fanout consume |
| Runner | `internal/runner` | One-shot Docker container creation, file copy, output streaming |
| Worker logic | `internal/worker` | Clone repository, execute lab commands, persist result, emit events |
| SSE hub | `internal/sse` | In-memory per-run event history and subscribers |
| Config/logging | `internal/config`, `pkg/logger` | Viper environment loading and slog handlers |

## Request and authentication flow

```mermaid
sequenceDiagram
    participant Browser
    participant API as Gin API
    participant GitHub
    participant DB as Postgres

    Browser->>API: GET/POST /v1/auth/login
    API->>Browser: 302 GitHub authorize URL + oauth_state cookie
    Browser->>GitHub: Authorize
    GitHub->>Browser: Redirect with code + state
    Browser->>API: GET/POST /v1/auth/callback
    API->>GitHub: Exchange code and fetch profile
    API->>DB: Upsert user, create session row
    API->>Browser: 303 / + session cookie
```

`RequireAuth` reads the `session` cookie, verifies its HMAC and expiry, resolves the GitHub id to a local user, and stores the database user id in the Gin context. All run and result reads are filtered by that user id.

## Run and event lifecycle

```mermaid
sequenceDiagram
    participant Client
    participant API
    participant DB as Postgres
    participant Jobs as RabbitMQ jobs
    participant Worker
    participant Docker
    participant Events as RabbitMQ events
    participant Hub as SSE hub

    Client->>API: POST /v1/labs/{id}/runs
    API->>DB: Save normalized repo and create run (queued)
    API->>Jobs: Publish run id
    API-->>Client: 202 LabRun
    Jobs->>Worker: Deliver run id
    Worker->>DB: Load run and lab, set status running
    Worker->>Events: status: running
    Worker->>Worker: git clone into temp dir
    loop each lab test
        Worker->>Events: output: command header
        Worker->>Docker: Create container, copy repo, run shell command
        Docker-->>Worker: Output chunks
        Worker->>Events: output: chunks
    end
    Worker->>DB: Save LabResult and final status
    Worker->>Events: result or error
    Events->>API: Fanout delivery to per-instance queue
    API->>Hub: Publish or Finish event
    Client->>API: GET .../events
    API->>Hub: Subscribe and replay history
    Hub-->>Client: SSE events
```

The worker never writes to the API's in-memory hub. The API consumes the event exchange for every run and mirrors events locally.

## Data model

| Table | Purpose | Key columns |
| --- | --- | --- |
| `users` | GitHub identity | `github_id`, `login`, `avatar_url` |
| `sessions` | Login audit rows | `user_id`, `token_hash`, `expires_at` |
| `labs` | Available labs and commands | `name`, `tests TEXT[]` |
| `user_repo` | User's saved repository | `user_id`, `github_repo` |
| `lab_run` | One execution attempt | `user_id`, `lab_id`, `github_repo`, `status` |
| `lab_result` | Persisted combined output | `run_id`, `results` |

Run status transitions are `queued` → `running` → `passed` or `failed`. Publish failures mark the run `failed`.

## RabbitMQ topology

| Resource | Type | Producer | Consumer |
| --- | --- | --- | --- |
| `RABBITMQ_QUEUE` | durable queue | API | Worker |
| `RABBITMQ_EVENTS_EXCHANGE` | durable fanout exchange | Worker | Every API instance |

Job messages are persistent JSON containing `run_id`. The worker uses `Qos(1)`, acknowledges successful runs, and rejects malformed messages without requeue. A handler error is requeued once; if it fails again on redelivery the message is dropped and logged, so a poison message cannot block the queue. Errors caused by shutdown are always requeued. Both services reconnect to RabbitMQ with exponential backoff when the connection drops. Event messages are JSON objects containing `run_id`, `type`, and `data`. Each API instance declares an exclusive auto-delete queue bound to the fanout exchange, so all replicas receive every event without competing for messages.

## Docker execution

Docker access exists only in the worker service. For each run the worker:

1. Shallow-clones the repository (`GIT_TERMINAL_PROMPT=0`) and rejects checkouts larger than `LAB_MAX_REPO_BYTES`.
2. Ensures `LAB_RUNNER_IMAGE` exists locally, pulling it if necessary.
3. Creates one sandbox container: uid/gid `65534`, `CapDrop=ALL`, `no-new-privileges`, an init process, `NetworkMode=none`, memory limit with swap disabled, `NanoCPUs` (`LAB_CPUS`) and `PidsLimit` (`LAB_PIDS_LIMIT`).
4. Streams the checkout (without `.git`, owned by the sandbox user) into `/tmp/workspace` with `CopyToContainer`, avoiding host bind paths, and starts the container.
5. Runs each lab command with `docker exec` in that same container, so build artefacts carry over between commands, streaming output (capped at `LAB_MAX_OUTPUT_BYTES`) as events.
6. Force-removes the container when the run ends, times out, or the worker shuts down.

A non-zero exit code stops the remaining commands and marks the run failed. The lab image must contain any language toolchains the commands require.

## SSE hub

The hub keeps a bounded history and a subscriber channel per run. Late subscribers receive replayed history before live events. A `ping` event is emitted every 25 seconds by the API. Slow subscribers are dropped rather than blocking the event bridge. Terminal `result` and `failed` events (each carrying the full output) call `Finish`, which appends the event and closes subscriber channels. The events endpoint checks run ownership before subscribing, so unknown or foreign run ids never allocate hub state. When the hub holds more than its run limit it evicts finished streams nobody watches first, then idle unfinished ones (whose clients can recover from the database), never streams with live subscribers.

The hub is in-process only. Multiple API replicas each receive the full event stream from RabbitMQ, but replay history is per-replica. For complete replay across restarts, add a durable event log and rebuild hub history from it on demand.

## Security boundaries

- Run routes are scoped by both owner and lab: `/v1/labs/{id}/runs/{runID}` (and `/result`, `/events`) returns `404` unless the run belongs to the caller and to lab `{id}`, and `GET /v1/labs/{id}/runs` lists only that lab's runs. `GET /v1/runs` and `GET /v1/runs/{runID}` are owner-scoped only, so a client can list runs across labs or find a run's lab in one request. `GET /v1/labs` is public.
- Browser clients never pass a user id; ownership is derived from the session cookie. The cookie must carry a valid HMAC signature and match an unexpired row in `sessions` (stored as a SHA-256 hash), so logout revokes it immediately. `COOKIE_SECRET` must be at least 32 bytes and not a known placeholder.
- GitHub state cookies are `HttpOnly`, `SameSite=Lax`, and expire after 10 minutes.
- Session cookies are `HttpOnly`, `SameSite=Lax`, last 7 days, and are `Secure` when `GITHUB_FORCE_SECURE=true`.
- CORS reflects only configured origins and allows credentials; a `*` origin is rejected at startup.
- Client IPs come from `c.ClientIP()`, which trusts forwarding headers only from `TRUSTED_PROXIES` (or Cloudflare when `BEHIND_CLOUDFLARE=true`).
- Each user may have `LAB_MAX_ACTIVE_RUNS` queued or running runs (default 1, enforced atomically with a per-user advisory lock); more get `409 active_run_exists`. This replaces the device-cookie limits of the old anonymous product.
- Turnstile verification is applied to both login verbs and to run creation when `TURNSTILE_SECRET` is set.
- Lab containers run unprivileged with no capabilities and no network, and have memory, CPU and PID limits. This is container isolation only: for hostile workloads run the worker on a dedicated host, ideally with a sandboxed runtime such as gVisor.
- The API has no Docker client or socket mount. The worker container mounts the Docker socket, which is root-equivalent on the host; deploy it as trusted infrastructure.

## Failure handling

| Failure | Result |
| --- | --- |
| Invalid GitHub repo | `400` before run creation |
| Unknown lab | `404` from repository lookup |
| Queue publish error | Run marked `failed`, API returns `500` |
| Clone failure, oversized repository | Run completed as `failed` with the reason |
| Run timeout | Sandbox removed, run completed as `failed` ("timed out after …") |
| Unknown run id in a job | Job dropped |
| Worker shutdown mid-run | Job requeued; the run is executed again |
| Test command failure | Remaining tests skipped, run marked `failed` |
| Runner error | Run completed as `failed` with error text |
| Database error during completion | Job requeued once, then dropped and logged |
| Active-run limit reached | `409`, nothing queued |
| Event publish failure | Logged by worker; persisted run/result remains authoritative |

## Removed legacy design

The previous anonymous sandbox product used `internal/runtime`, `internal/session`, WebSockets, device cookies, rate limiters, proof-of-work, and `internal/transport`. Those packages are gone. Docker execution now lives in a dedicated worker service using `internal/runner`, streaming uses SSE via RabbitMQ fanout, and identity is GitHub OAuth based.
