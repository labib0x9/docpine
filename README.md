# Docpine

Docpine runs repository-backed coding labs. A user signs in with GitHub, selects a repository, starts a lab, and watches build/test output stream over Server-Sent Events while a separate worker service clones the repository and executes the lab's commands in an isolated Docker container.

## Architecture at a glance

```mermaid
flowchart LR
    Browser -->|GitHub OAuth| API[Gin API]
    Browser -->|SSE| API
    API -->|users / sessions / labs| DB[(Postgres)]
    API -->|run id| Jobs[(RabbitMQ jobs)]
    Jobs --> Worker[worker service]
    Worker -->|git clone| GitHub
    Worker -->|one-shot container| Docker
    Worker -->|status / output / result| Events[(RabbitMQ fanout)]
    Events -->|event bridge| API
    API --> Hub[SSE hub]
    Worker -->|runs / results| DB
```

The API never talks to Docker. Only the worker service mounts `/var/run/docker.sock` and spawns containers.

## Run lifecycle

1. `POST /v1/auth/login` starts GitHub OAuth and sets an `oauth_state` cookie.
2. `GET /v1/auth/callback` exchanges the code, creates the user/session, and sets a `session` cookie.
3. `PUT /v1/me/repo` saves the normalized GitHub repository for the user.
4. `POST /v1/labs/{id}/runs` creates a `lab_run` and publishes its id to the RabbitMQ jobs queue.
5. The worker service consumes the job, clones the repository, copies it into a temporary container filesystem, and runs each configured lab command with `/bin/sh -c`.
6. The worker persists the final `lab_result` and publishes status/output/result events to a RabbitMQ fanout exchange.
7. The API consumes that exchange, feeds its in-memory SSE hub, and streams events to `GET /v1/labs/{id}/runs/{runID}/events`.

## Requirements

- Go 1.26+
- PostgreSQL 16
- RabbitMQ 3
- Docker Engine reachable by the worker service
- A GitHub OAuth application
- Optional Cloudflare Turnstile keys

## Quick start

```bash
cp .env.example .env
```

Set `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET`, `GITHUB_CALLBACK_URL`, and `COOKIE_SECRET` (at least 32 bytes, e.g. `openssl rand -hex 32`; the API refuses to start with a short or placeholder secret). Then start the stack:

```bash
docker compose up -d --build
```

Migrations run automatically through the `migrate` service. The API is available on `http://localhost:8080`, the frontend on `http://localhost:3000`, and the worker runs as `worker`.

Seed at least one lab before creating runs:

```sql
INSERT INTO labs (name, tests)
VALUES ('smoke', ARRAY['echo hello', 'test -f README.md']);
```

## API overview

Full request/response definitions are in [`openapi.yaml`](openapi.yaml).

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/healthz` | Liveness probe |
| `GET`, `POST` | `/v1/auth/login` | Start GitHub OAuth |
| `GET`, `POST` | `/v1/auth/callback` | Complete GitHub OAuth (failures redirect to `FRONTEND_URL/login?error=<code>`) |
| `POST` | `/v1/auth/logout` | Delete session and clear cookies |
| `GET` | `/v1/me` | Current user |
| `GET`, `PUT` | `/v1/me/repo` | Read or save the user's GitHub repository |
| `GET` | `/v1/labs` | List available labs (public) |
| `GET` | `/v1/labs/{id}` | One lab (public) |
| `GET` | `/v1/runs?limit=` | The caller's recent runs across all labs |
| `GET` | `/v1/runs/{runID}` | One of the caller's runs by id (to discover its lab) |
| `POST`, `GET` | `/v1/labs/{id}/runs` | Create or list runs for a lab |
| `GET` | `/v1/labs/{id}/runs/{runID}` | Read one run |
| `GET` | `/v1/labs/{id}/runs/{runID}/result` | Read persisted output |
| `GET` | `/v1/labs/{id}/runs/{runID}/events` | SSE stream for a run |

All `/v1` endpoints except auth and the public `GET /v1/labs` and `GET /v1/labs/{id}` use the `session` cookie, which must match a live row in `sessions` (logout revokes it immediately). Both `GET` and `POST /v1/auth/login`, and `POST /v1/labs/{id}/runs`, require a Turnstile token (`CF-Turnstile-Response` header or `cf-turnstile-response` field) when Turnstile is enabled. A user may have `LAB_MAX_ACTIVE_RUNS` queued or running runs; further run requests get `409`.

## Configuration

| Variable | Purpose | Default |
| --- | --- | --- |
| `ADDR`, `PORT` | HTTP bind address | `0.0.0.0:8080` |
| `COOKIE_SECRET` | Signs session tokens (≥ 32 bytes) | required by the API |
| `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET` | OAuth app credentials | required for login |
| `GITHUB_CALLBACK_URL` | OAuth redirect URL | `http://localhost:8080/v1/auth/callback` |
| `GITHUB_FORCE_SECURE` | Emit `Secure` cookies | `false` |
| `ALLOWED_ORIGINS` | Comma-separated exact CORS origins (`*` is rejected) | empty |
| `FRONTEND_URL` | Where the browser lands after login | `/` |
| `TRUSTED_PROXIES` | Proxies allowed to set `X-Forwarded-For` | empty (trust none) |
| `BEHIND_CLOUDFLARE` | Take the client IP from `CF-Connecting-IP` | `false` |
| `LAB_MAX_ACTIVE_RUNS` | Queued/running runs per user (API) | `1` |
| `DATABASE_URL` | PostgreSQL DSN | local compose-style DSN |
| `RABBITMQ_URL` | AMQP connection | local compose-style URL |
| `RABBITMQ_QUEUE` | Job queue name | `docpine.lab.runs` |
| `RABBITMQ_EVENTS_EXCHANGE` | Worker-to-API event fanout | `docpine.lab.events` |
| `LAB_RUNNER_IMAGE` | Image used for lab commands | `alpine:3.20` |
| `LAB_RUN_TIMEOUT` | Per-run deadline | `10m` |
| `LAB_MEMORY` | Container memory limit in bytes | `268435456` |
| `LAB_CPUS` | CPUs per sandbox | `1` |
| `LAB_PIDS_LIMIT` | Processes per sandbox | `256` |
| `LAB_MAX_OUTPUT_BYTES` | Output kept/streamed per run | `1048576` |
| `LAB_MAX_REPO_BYTES` | Max checkout size (excluding `.git`) | `209715200` |
| `TURNSTILE_SECRET` | Cloudflare Turnstile secret | empty disables checks (the API logs a warning, also for Cloudflare test keys) |
| `LOG_DIR`, `LOG_LEVEL` | File logging and level | empty, `info` |

`LAB_*` settings are used by the worker only, except `LAB_MAX_ACTIVE_RUNS` and `LAB_RUN_TIMEOUT`, which the API also reads (runs older than twice the timeout plus five minutes stop counting toward the limit, so a crashed worker cannot lock a user out). `RUNTIME_NAME`, `SESSION_TTL`, `RATE_LIMIT_*`, and Firecracker/gVisor settings from the previous sandbox design are no longer used.

## GitHub Oauth App

Create a github oauth app and config these two `.env` variables.

```
GITHUB_CLIENT_ID=
GITHUB_CLIENT_SECRET=
```

Also, exactly set these in the app.

```
Redirect URI = http://localhost:8080/v1/auth/callback
Homepage URL = https://docpine-frontend.vercel.app
```

## Worker behavior

- The worker is a separate binary (`cmd/worker`) and consumes jobs with prefetch 1.
- Only the worker container mounts the host Docker socket; the API has no Docker client.
- Repositories are normalized to `https://github.com/owner/repo.git`.
- Each run gets one sandbox container; all of the lab's commands execute in it with `docker exec`, so later commands see earlier build output.
- The checkout (without `.git`) is streamed into `/tmp/workspace` through the Docker API, owned by the sandbox user; no host bind mount is used.
- Sandboxes run as uid/gid `65534` with all capabilities dropped, `no-new-privileges`, an init process, no network, a memory limit with swap disabled, a CPU limit (`LAB_CPUS`), a PID limit (`LAB_PIDS_LIMIT`) and the run timeout. The container is force-removed afterwards.
- Clones are shallow and non-interactive (`GIT_TERMINAL_PROMPT=0`), so private repositories fail fast. Checkouts larger than `LAB_MAX_REPO_BYTES` are rejected.
- Output beyond `LAB_MAX_OUTPUT_BYTES` is truncated with a notice; stored output is sanitised for Postgres (NUL bytes and invalid UTF-8 are replaced).
- Job errors: a failure is retried once, then the job is dropped and logged. Infrastructure failures during a run (clone, sandbox, timeout) complete the run as `failed` instead. On shutdown the in-flight job is requeued for another worker.
- The RabbitMQ client reconnects automatically with exponential backoff.
- The runner image is pulled automatically if it is not already present on the Docker host.
- Use an image that provides the toolchains your labs need; `alpine:3.20` only includes a POSIX shell and core tools.

## SSE across services

Worker events are published to the durable RabbitMQ fanout exchange `RABBITMQ_EVENTS_EXCHANGE`. Each API instance declares its own exclusive queue bound to that exchange and mirrors events into its local hub. Terminal `result` and `failed` events close the stream. (The failure event is not called `error`: browsers deliver a named `error` event to `EventSource.onerror` too, where it is indistinguishable from a dropped connection.)

| Event | Data |
| --- | --- |
| `status` | `running`, `queued`, `passed`, or `failed` |
| `output` | A chunk of combined command output |
| `result` | Full output on success (replaces the streamed chunks) |
| `failed` | Full output on failure (replaces the streamed chunks) |
| `ping` | 25-second keepalive from the API |

The hub history is still per-process. Multiple API replicas receive all events, but a restarted replica loses history for runs that started before it came back. A durable event log is needed for complete replay.

## Development

```bash
go build ./...
go vet ./...
go test ./...                 # unit, handler and service tests; no Docker needed
docker compose config -q
```

### Integration tests

Integration tests use [testcontainers](https://golang.testcontainers.org/) to start PostgreSQL 16 and RabbitMQ 3, apply `migrations/`, and run the real API, worker and Docker sandbox end to end (GitHub OAuth is served by a local fake). They need a running Docker daemon and are skipped without one.

```bash
go test -tags integration ./...
```

| Suite | Covers |
| --- | --- |
| `internal/integration` | Repositories against Postgres (session revocation, atomic active-run limit), queue delivery and poison-message handling against RabbitMQ, and full login → run → SSE → result → logout flows |
| `internal/runner` (`docker_integration_test.go`) | Sandbox hardening: non-root user, no capabilities, no network, cgroup limits, timeouts, cleanup |

Use the dev container definition in `deploy/devcontainer/` for a Go toolchain plus Docker socket access when running the worker locally.

## Operational notes

- The API and worker scale independently; workers consume from the same durable job queue.
- The Docker socket grants root-equivalent host access; isolate the worker accordingly.
- Session rows are written at login, but request authentication validates the signed cookie and looks up the user. Deleting the row does not immediately invalidate an issued cookie.
- RabbitMQ management ports and PostgreSQL credentials should be restricted outside local development.

## More documentation

- [Architecture](docs/architecture.md)
- [Deployment](docs/deployment.md)
- [OpenAPI specification](openapi.yaml)
