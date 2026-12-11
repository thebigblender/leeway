# Leeway

Leeway is a Go canary deployment controller for one Dockerized app on a Linux host. It checks a new release's readiness, shifts traffic through **10% → 50% → 100%**, and can roll back to the stable release.

- **Rollouts** — Advance or abort through an authenticated API, or enable automatic decisions based on health, HTTP 5xx rates, and P95 latency.
- **Recovery** — Resume a rollout after a controller restart using PostgreSQL state. Let in-flight requests finish before retiring a backend.
- **Observability** — Inspect rollout history in the API, per-version metrics in Grafana, and events in Loki.

## Quick start

With Docker and Compose installed, run the two-version Traefik demo from the repository root:

```fish
docker build -t leeway-demo:latest .
docker compose up -d --wait
curl -fsS --retry 10 --retry-all-errors http://127.0.0.1:8080/version
```

The demo returns `v2`. Stop it with `docker compose down`. To start, advance, or abort a rollout, follow the [controller quick start](docs/getting-started.md).

## Local benchmarks

One Vegeta run on a Linux laptop with the full stack running locally.

| Scenario | Offered req/s | Successful req/s | P95 | HTTP 5xx |
| --- | ---: | ---: | ---: | ---: |
| Healthy promotion | 700 | 700.00 | 1.03 ms | 0 |
| Candidate rollback | 700 | 655.53 | 0.98 ms | 979 |
| Low-traffic hold | 2 | 2.06 | 3.61 ms | 0 |

Stable-only traffic was confirmed **14.95 s** after the first observed 5xx, including **12.95 s** to make the rollback decision.

## Development

Use Go 1.27 or newer. Run `go test -race ./...` and `go vet ./...`. See the [CI workflow](.github/workflows/verify.yml) for build and configuration checks.
