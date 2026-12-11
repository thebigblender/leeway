# Leeway

Leeway is a Go deployment controller for one trusted Dockerized app on one Linux host. It starts a candidate beside the stable release, waits for readiness, and switches Traefik through **10% → 50% → 100%** candidate traffic. The campus demo runs on local Docker Compose and needs no cloud account.

- **Manual and automatic rollouts.** Advance or abort from an authenticated API. Opt in to automatic decisions with `-evaluate`. Leeway checks candidate health independently of Prometheus and holds when comparative evidence is sparse, missing, or inconclusive.
- **Crash recovery.** PostgreSQL records the desired revision before the route changes. The controller confirms the active revision in Traefik and can reconcile the saved intent after a restart.
- **Graceful drain.** After promotion or abort, Leeway stops sending new requests to the retired backend, waits for in-flight requests up to a persisted deadline, and removes the retired container.
- **Observability.** Prometheus tracks each version's work requests and latency. Grafana displays throughput, 5xx responses, P95, P99, and rollout events. Use the rollout ID to find the corresponding Loki logs or query PostgreSQL-backed history through the API.

## Architecture

```mermaid
flowchart LR
    Operator --> Controller["Go controller"]
    Controller --> Postgres["PostgreSQL<br/>desired state, confirmation, history"]
    Controller --> Docker["Docker Engine<br/>health and container lifecycle"]
    Controller -->|Route revisions| Traefik
    Traffic["HTTP traffic"] --> Traefik
    Traefik --> Stable["Stable app"]
    Traefik --> Candidate["Candidate app"]
    Prometheus -->|Scrape| Stable
    Prometheus -->|Scrape| Candidate
    Controller -->|Read samples| Prometheus
    Controller -->|Rollout events| Alloy --> Loki
    Grafana --> Prometheus
    Grafana --> Loki
```

The controller assumes one active rollout, one trusted operator, and schema-compatible app versions. Management endpoints bind to host loopback. Docker socket access is required by the host controller and stays outside the demo app containers.

## Run locally

Use Linux with Go 1.27+, Docker Engine and the Compose v2 CLI, `curl`, `jq`, and OpenSSL. These are Fish commands. Run them from the repository root on a fresh demo project. Ports 3000, 5433, 8080, 8081, 8090, and 9090 should be available.

### 1. Build the app and pin a candidate digest

```fish
docker build -t leeway-demo:latest .

set registry_id (docker run -d --rm -p 127.0.0.1::5000 registry:3.1.2)
set registry (docker port $registry_id 5000/tcp)
curl -fsS --retry 10 --retry-all-errors --retry-delay 1 "http://$registry/v2/"

set candidate_repository "$registry/leeway-demo"
docker tag leeway-demo:latest "$candidate_repository:v2"
set digest (docker push "$candidate_repository:v2" | awk '/digest:/ { print $(NF-2) }')
set -gx LEEWAY_CANDIDATE_IMAGE "$candidate_repository@$digest"
```

The demo uses the same image with different version labels so you can see which backend handled a request. The Docker adapter pulls the exact approved digest.

### 2. Start Compose and the controller

```fish
mkdir -p .leeway/routes .leeway/metrics .leeway/logs
sh -c 'umask 077
test -s .leeway/maintainer.token || openssl rand -hex 32 > .leeway/maintainer.token
test -s .leeway/db-password || openssl rand -hex 24 > .leeway/db-password
test -s .leeway/grafana.env || printf "GF_SECURITY_ADMIN_PASSWORD=%s\n" "$(openssl rand -hex 32)" > .leeway/grafana.env
printf "Authorization: Bearer %s\n" "$(cat .leeway/maintainer.token)" > .leeway/auth-header'

set -gx LEEWAY_DB_PASSWORD (cat .leeway/db-password)
set -gx LEEWAY_DATABASE_URL "postgres://leeway:$LEEWAY_DB_PASSWORD@127.0.0.1:5433/leeway?sslmode=disable"
set -gx LEEWAY_MAINTAINER_TOKEN_FILE "$PWD/.leeway/maintainer.token"
set -gx LEEWAY_APP_NETWORK leeway-manual_app

docker compose -p leeway-manual -f compose.yaml -f compose.rollout.yaml -f compose.demo.yaml up -d --wait
go build -o .leeway/controller ./cmd/controller
.leeway/controller
```

Keep this terminal open. If you already initialized the Compose database or Grafana, reuse their existing credentials. Start the controller with `-evaluate` to enable automatic decisions for newly started rollouts.

### 3. Try the rollout

In a second Fish terminal at the repository root, check that `/version` returns `v1` and that the initial route is confirmed.

```fish
set api http://127.0.0.1:8090/rollout
curl -fsS http://127.0.0.1:8080/version
curl -fsS --header @.leeway/auth-header $api | jq '{desired, confirmed}'
```

Then start a `v2` candidate using the confirmed revision.

```fish
set rev (curl -fsS --header @.leeway/auth-header $api | jq -er .confirmed.revision)
curl -fsS --header @.leeway/auth-header \
    --json (jq -nc --argjson rev $rev '{revision: $rev, version: "v2"}') $api/start | jq
```

Poll `GET /rollout` until the desired and confirmed revisions agree and the confirmed phase is `canary_10`. Sample `/version` to see requests reach both versions.

```fish
for request in (seq 100)
    curl -fsS http://127.0.0.1:8080/version
end | sort | uniq -c
```

To advance to 50%, read the current confirmed revision again and send it to the advance endpoint. Wait for confirmation before repeating the command to promote.

```fish
set rev (curl -fsS --header @.leeway/auth-header $api | jq -er .confirmed.revision)
curl -fsS --header @.leeway/auth-header \
    --json (jq -nc --argjson rev $rev '{revision: $rev}') $api/advance | jq
```

| API | Behavior |
| --- | --- |
| `GET /rollout` | Read desired and confirmed state, latest decision, and drain progress |
| `POST /rollout/start` | Start a candidate using `revision` and `version` |
| `POST /rollout/advance` | Move to 50% or promote using the current confirmed `revision` |
| `POST /rollout/abort` | Return traffic to stable using the current desired `revision` |
| `GET /rollout/history?rollout_id=…` | Read rollout commands, decisions, confirmations, and drains |

Mutations return HTTP 202 when the intent is saved. Check status to see when the route is confirmed. A stale revision returns HTTP 409.

Open Grafana at `http://127.0.0.1:3000/d/leeway-rollout`. Sign in as `admin` with the password in `.leeway/grafana.env`. Set **Rollout ID** to the value from the API to filter events.

When you finish, stop the controller with Ctrl+C in terminal 1. The controller creates candidate containers directly through Docker. Before taking Compose down, stop Traefik and identify any remaining controller-owned containers with `docker ps -a --filter network=leeway-manual_app --filter label=io.leeway.owner=leeway-manual`. Remove the demo containers you identified, then run the same Compose command with `down` and stop the temporary registry with `docker stop $registry_id` in terminal 1. Named volumes keep the demo state.

## Local benchmarks

Measured on December 11, 2026, on a single Linux laptop with an Intel Core i7-12650H, 16 logical CPUs, and 15 GiB of RAM. Vegeta and the full Docker Compose stack ran on the same host.

| Scenario | Load | Requests | Successful req/s | P95 | P99 | HTTP 5xx | Failed |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Healthy promotion | 700 req/s for 42 s | 29,400 | 700.00 | 1.03 ms | 1.33 ms | 0 | 0 |
| Candidate-only rollback | 700 req/s for 22 s | 15,400 | 655.53 | 0.98 ms | 1.25 ms | 979 | 979 |
| Sparse hold | 2 req/s for 17 s | 34 | 2.06 | 3.61 ms | 3.90 ms | 0 | 0 |

The rollback decision came **12.95 s** after Vegeta observed the first 5xx. Leeway confirmed stable-only traffic **2.00 s** after the decision. The sparse run held because neither version had enough requests to justify advancing.

Vegeta sent load through Traefik to `/work` with up to 96 workers and a 3-second request timeout. The controller used 12-second observation windows and a 45-second evaluation deadline. Healthy promotion and candidate-only rollback each offered 700 requests/s. The sparse hold offered 2 requests/s. Latencies are end-to-end client measurements over each whole run, including error responses. Successful throughput counts successful responses per second. These measurements come from one local run at fixed offered rates.

To repeat an individual load run, start the controller with `-evaluate -evaluation-window=12s -evaluation-deadline=45s`. Use a healthy image for promotion, or build a demo candidate with `ENV DEMO_FAIL=1` for rollback, push it to the loopback registry, and configure the resulting approved digest. Once the 10% route is confirmed, run the appropriate load from another terminal.

```fish
printf 'GET http://127.0.0.1:8080/work\n' | vegeta attack -rate=700/s -duration=42s -max-workers=96 -timeout=3s | vegeta report
```

Use 22 seconds for the rollback run or `-rate=2/s -duration=17s` for a sparse hold. Check `GET /rollout` and history for the controller's evidence and reason.

## Development

```fish
go test -race ./...
go vet ./...
```

The [GitHub Actions workflow](.github/workflows/verify.yml) runs the Go checks, builds the demo image, and validates Compose and Terraform. The [optional Terraform configuration](infra/terraform/) describes a private-access EC2 deployment.
