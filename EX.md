# Leeway milestone guide

Leeway deploys one trusted Dockerized app on one VM. The **stable** version is the release currently trusted to serve requests. The **candidate** is the new release being tried. Traefik sends the candidate 10%, then 50%, then all new traffic. The manual rollout is implemented through milestone 3. Milestones 4–6 describe the remaining work and the checks that will prove it.

## 1. Local lab

**What it proves.** Two instances of the same demo app can serve different versions, and you can tell which instance received a request. A request to Traefik's `/version` should return `v1` or `v2` according to the configured split.

**Where to read.** In [cmd/demo/main.go](cmd/demo/main.go), `/version` exposes `APP_VERSION`, `/ready` answers the readiness probe, and `/work` supplies the requests you will measure. `DEMO_FAIL` makes `/work` return HTTP 500, and `DEMO_DELAY` adds latency. `/slow` keeps a single request open for roughly five seconds so you can watch it finish during drain. [compose.yaml](compose.yaml) starts both versions on an internal Docker network. [infra/traefik/routes.yaml](infra/traefik/routes.yaml) holds the lab's hand-edited route. [infra/prometheus/prometheus.yml](infra/prometheus/prometheus.yml) scrapes the two Compose app instances directly.

**Hands-on check.** From the repository root in Fish, with the manual rollout stack stopped, run the commands below. Edit the two weights in the hand-operated route to `90` and `10` and allow Traefik time to reload. Repeat with `50` and `50`, then with candidate weight `100`. Around 18 v1 responses and 2 v2 responses in 20 requests demonstrate the first split. The checked-in hand-operated route has candidate weight `100`.

```fish
docker build -t leeway-demo:latest .
docker compose up -d
for i in (seq 20)
    curl -fsS http://127.0.0.1:8080/version
end | sort | uniq -c
```

Send requests to `/work` and check Prometheus on `127.0.0.1:9090` for separate versions and response statuses. Readiness and version probes bypass the `/work` counters and histogram, so they leave the rollout sample intact. The lab publishes Traefik on host loopback and puts the apps on an internal network. `docker compose ps` should show host port mappings for Traefik and Prometheus only. [Docker port publishing](https://docs.docker.com/engine/network/port-publishing/)

## 2. Docker runtime adapter

**What it proves.** The controller can bring up an approved candidate and observe readiness from Docker. A smoke candidate should become healthy, respond on the app network, and be safe to remove twice.

**Where to read.** [internal/rollout/runtime.go](internal/rollout/runtime.go) defines what the controller needs from a container runtime. [internal/dockerruntime/candidate.go](internal/dockerruntime/candidate.go) implements that contract using the Docker Engine SDK. The runtime checks that the image is on the operator's digest allowlist, requires an internal bridge, and creates a non-root container with bounded CPU, memory, PIDs and logs. Its health command calls the app's readiness endpoint. Ownership and rollout labels allow the controller to check that a recovered candidate belongs to the expected rollout. The log helper in [internal/dockerruntime/logs.go](internal/dockerruntime/logs.go) bounds the output and redacts sensitive-looking data.

**Hands-on check.** Run `sh scripts/verify-docker-runtime.sh` from the repository root with Docker socket access. The script uses a local registry, creates an isolated smoke container, checks health and internal reachability, and removes the same container twice. From Docker inspection, verify that the app has an empty port binding and mount list.

The socket is a privileged boundary. A process controlling the standard Docker daemon can create containers with host mounts and can change other workloads. The trusted host controller uses the socket. App containers run without that access. Rootless Docker reduces the daemon's host privileges and would require adapting the socket configuration and validating networking and resource limits. An isolated worker can move the Docker privileges off the controller host, at the cost of a worker protocol and another failure boundary. For this single-VM lab, one local controller is the smaller setup. The digest pins image content, and the operator still has to trust the source of that digest. [Docker daemon security](https://docs.docker.com/engine/security/) · [Docker rootless mode](https://docs.docker.com/engine/security/rootless/)

## 3. Manual rollout and controller restart recovery

**What it proves.** An operator can start, advance, abort, and inspect one rollout. If the controller dies while Traefik is serving 50% candidate traffic and Postgres still records 10% as confirmed, restarting the controller should confirm the existing 50% route at the same revision.

### Where each part belongs

| File | Responsibility |
| --- | --- |
| [cmd/controller/http.go](cmd/controller/http.go) | Validates local HTTP requests, accepts mutations with HTTP 202, and reports revision or transition conflicts with HTTP 409 |
| [internal/rollout/manual.go](internal/rollout/manual.go) | Decides legal manual transitions, puts Docker readiness before new candidate traffic, and reconciles desired state with the proxy |
| [internal/postgresstore/manual.go](internal/postgresstore/manual.go) | Stores the desired and last confirmed plans and timestamp in a singleton row. Compares the expected revision before every update |
| [internal/traefikroute/file.go](internal/traefikroute/file.go) | Atomically replaces the generated route and verifies the active router, service weights, destinations, and serving revision |
| [cmd/controller/main.go](cmd/controller/main.go) | Holds the local writer lock, starts the HTTP API and retry worker, and provides the demo pause |
| [compose.rollout.yaml](compose.rollout.yaml) | Adds Postgres and separates Traefik's generated route directory and management endpoint from the hand-operated lab |

### What changes when you issue a command

A **revision** is a number that increases for every accepted command. The desired plan records the requested weights, the stable and candidate destinations, and the revision before the worker touches the proxy. The confirmed plan records the last revision the worker observed serving. Compare the two in `GET /rollout` to tell whether the current command is pending.

| Operator action | Required state | New desired stable/candidate split |
| --- | --- | --- |
| Start | Confirmed idle, aborted, or promoted | 90/10 after Docker reports the new container healthy |
| Advance | Confirmed 10% canary | 50/50 |
| Advance | Confirmed 50% canary | 0/100 |
| Abort | Active canary or an unconfirmed promotion | 100/0 |

1. The API checks the revision you supplied against the current desired revision. It writes the new intent with a conditional Postgres update before returning HTTP 202.
2. The worker checks whether Traefik is already serving that exact route. If a pending route would send traffic to the candidate, it prepares the candidate first. The container name and its rollout label are derived from the ID recorded in Postgres, so a restart after Docker creates the container can find it again.
3. The controller rechecks the revision under the same lock used for commands before writing the route. An abort can commit while a candidate check is running. The worker then sees the changed revision and discards the older write. An operator retry with the old revision gets HTTP 409.
4. The route file contains absolute weights. For example, retrying a 50/50 plan keeps the split at 50/50. Traefik watches the directory, and the controller publishes a complete file with an atomic rename. Its administrative API reports the enabled router and its backends, and a successful proxied `/version` carrying `X-Leeway-Revision` confirms the serving handler switched. Zero-weight destinations are omitted from the generated route. [Traefik file provider](https://doc.traefik.io/traefik/reference/install-configuration/providers/others/file/) · [Traefik API](https://doc.traefik.io/traefik/reference/install-configuration/api-dashboard/)
5. The worker records confirmation only after observation. On restart it reads Postgres and repeats that observation. If the same revision is already serving, it confirms directly. Otherwise, it works toward the same saved desired plan. After promotion, `v2` becomes the stable backend for the next rollout.

**Tradeoffs and failure checks.** A singleton row keeps the current desired and confirmed views together and fits one active rollout. An append-only history would retain every decision for audit and reporting, which is useful when adding the demo history. A local file lock protects the route directory from a second controller process on this host, and conditional writes protect the state row from stale edits. If you run a second copy from the same directory while the first is running, it should fail to acquire the lock. Start the controller from the repository root so it uses the directory Traefik watches. Keep Postgres and that directory together. The management listener uses a separate Docker bridge at `172.31.254.0/29`, and Postgres, the controller API, and the published Traefik management port bind to host loopback. This setup assumes a trusted local operator and the demo password shown below. Authentication and secret management are part of milestone 6. [PostgreSQL transaction isolation](https://www.postgresql.org/docs/18/transaction-iso.html) · [Traefik API security](https://doc.traefik.io/traefik/reference/install-configuration/api-dashboard/#security)

### Run the restart demo in two Fish terminals

Use Linux with Go, Docker Compose, `curl`, and `jq`. Start from a fresh rollout volume for the example revision numbers. Stop the hand-operated stack with `docker compose stop` if it is using port 8080. Keep the local registry up while the walkthrough may still pull a candidate.

**Terminal 1, repository root.** Build once, publish the lab candidate image to a loopback registry, and start the controller with revision 3 paused. The image is the same demo binary, and `APP_VERSION` gives each instance its visible version.

```fish
docker build -t leeway-demo:latest .
mkdir -p .leeway/routes
docker compose -p leeway-manual -f compose.yaml -f compose.rollout.yaml up -d --wait

set registry_id (docker run -d --rm -p 127.0.0.1::5000 registry:3.1.2)
set registry (docker port $registry_id 5000/tcp)
set repository "$registry/leeway-demo"
curl -fsS --retry 10 --retry-all-errors --retry-delay 1 "http://$registry/v2/"
docker tag leeway-demo:latest "$repository:manual"
set digest (docker push "$repository:manual" | awk '/digest:/ {print $(NF-2)}')
echo $digest
set -gx LEEWAY_CANDIDATE_IMAGE "$repository@$digest"
set -gx LEEWAY_APP_NETWORK leeway-manual_app
set -gx LEEWAY_DATABASE_URL 'postgres://leeway:leeway-local@127.0.0.1:5433/leeway?sslmode=disable'

go build -o .leeway/controller ./cmd/controller
.leeway/controller -pause-before-confirming 3
```

The digest should start with `sha256:`. If you set `LEEWAY_DB_PASSWORD` when creating the volume, use that password in the URL.

**Terminal 2, repository root.** Wait for desired and confirmed revision 1, then request a canary.

```fish
set api http://127.0.0.1:8090/rollout
curl -fsS $api | jq
curl -fsS --json '{"revision":1,"version":"v2"}' $api/start | jq
curl -fsS $api | jq
```

Poll the status until both revisions are 2 and the confirmed weights are 90/10. Then request 50/50 and wait for the pause message in terminal 1.

```fish
curl -fsS --json '{"revision":2}' $api/advance | jq
curl -fsS $api | jq '{desired: .desired.revision, confirmed: .confirmed.revision}'
curl -fsSi http://127.0.0.1:8080/version
for i in (seq 20)
    curl -fsS http://127.0.0.1:8080/version
end | sort | uniq -c
```

The status should show desired 3 and confirmed 2. The proxied response should carry `X-Leeway-Revision: 3`, and the sample should show about 10 responses from each version. To simulate process death from terminal 2, list the process and send SIGKILL to its PID. Replace `PID` with the PID for `.leeway/controller -pause-before-confirming 3`.

```fish
ps -eo pid,args | rg '[.]leeway/controller'
kill -KILL PID
curl -fsSi http://127.0.0.1:8080/version
```

Traefik continues to serve revision 3 with the controller down. In terminal 1 run `.leeway/controller` without the pause flag. In terminal 2 repeat the status command. Both revisions should become 3 with the same 50/50 split. The database row still carries the same rollout ID and candidate name.

To exercise abort, send an abort using revision 3, then repeat an advance that still references 3. The second call returns 409. Wait for revision 4 to confirm, then sample `/version` again. All responses should come from `v1`.

```fish
curl -fsS --json '{"revision":3}' $api/abort | jq
curl -si --json '{"revision":3}' $api/advance
curl -fsS $api | jq
```

To see healthy promotion after that abort, start again using revision 4. Wait for each revision to confirm before advancing at 5 and then 6. Revision 7 should show `promoted` and 100% candidate traffic. A subsequent rollout uses the promoted backend as stable. The rollout overlay uses the real Docker adapter, and the original Prometheus scrape file still belongs to the fixed-name hand-operated lab. Dynamic scrape discovery is needed in milestone 5.

In the live verification run, 20-request samples came back 18 v1 and 2 v2 at 90/10, 10 of each at 50/50 both before the controller died and after it restarted, 20 v1 after abort, and 20 v2 after promotion. Starting a subsequent rollout produced 18 v2 and 2 v3. The advance submitted with the pre-abort revision returned HTTP 409.

Stopping the controller leaves Traefik, Postgres, and the app containers running, which is what the restart demonstration needs. For teardown, stop the controller first and identify candidate containers by the `io.leeway.owner=leeway-manual` label and their app network. Those containers were created through Docker by the controller, so remove them after the demonstration when they are no longer serving. Then run `docker compose -p leeway-manual -f compose.yaml -f compose.rollout.yaml down`. This preserves the Postgres volume for another session. A fresh demo requires resetting both saved state and the generated route together. You can stop the temporary registry with `docker stop $registry_id` in terminal 1 when finished pulling images.

## 4. Graceful drain · planned

**What it proves.** A retired container gets no new requests after a confirmed route switch, and a request already running gets time to finish. The app's five-second `/slow` endpoint supplies a visible in-flight request.

On abort, retire the candidate. On promotion, retire the previous stable. First confirm the proxy stopped selecting that backend. Then wait for its in-flight count to reach zero or for a persisted deadline to expire. **Drain** means waiting for requests already in progress before teardown. A deadline gives the operation a finite upper bound and lets the controller resume the same wait after a restart. Go's HTTP server should shut down gracefully so the app handles termination consistently with that policy. Cleanup should recheck ownership and tolerate a previous attempt having completed.

**Demo check.** Begin `/slow` on the version you will retire and confirm it is in flight before switching traffic. New version probes should go to the surviving backend. The original request should complete before container removal. Repeat with a drain deadline shorter than the request duration to show the timeout, the recorded reason, and the cleanup outcome.

**Decision for this milestone.** Retaining the previous stable container gives a faster return path and consumes VM resources. Keeping its pinned image and recreating the container saves memory and CPU and requires startup and readiness checks during a rollback. Keeping the container during the campus demo gives a predictable return path if the VM has room. Revisit that choice when measuring resource use. Milestone 3 leaves retired containers available while this policy and its cleanup checks are developed.

## 5. Regression detection · planned

**What it proves.** Leeway can roll back a candidate-only regression and hold when the evidence is insufficient. For the demo, `v2` should return HTTP 500s from `/work` while `v1` stays healthy. A separate low-volume run should hold.

1. Discover and scrape the actual stable and candidate containers. Keep readiness probes outside the `/work` sample, and bind the sample to the intended rollout and versions.
2. At each checkpoint, take aligned rolling windows entirely after the last confirmed split. For example, after moving to 50/50, exclude requests from the previous 90/10 phase. Require a minimum number of requests on both sides so that a handful of responses cannot decide the rollout.
3. Calculate an interval for candidate minus stable error rate using integer 5xx counts and denominators. Record counts, time bounds, thresholds, and the reason for the decision. Counter resets, scrape gaps, and stale series need explicit handling.
4. Estimate P95 and P99 from histogram buckets per version. P95 is the latency at or below which about 95% of observations fall. A P99 from 100 observations depends on roughly one request in the upper tail, and histogram bucket estimates introduce additional uncertainty. Gate on P95 only after choosing a latency margin and a defensible sample size. Display P99 for diagnosis. [Prometheus histograms](https://prometheus.io/docs/practices/histograms/)
5. Hold on sparse, missing, or inconclusive data and on a shared incident affecting both versions. After a hold, wait for fresh evidence and pause at a deadline. A candidate that fails its own health check can roll back independently of the comparative sample.

Keep the policy in a pure function that receives measurements and thresholds, and put the Prometheus query details behind an adapter. Fakes can exercise decision boundaries and telemetry failures before load testing. A shared incident is a good check that a high absolute error rate on both sides does not by itself attribute the fault to the candidate. A candidate-only latency increase needs enough traffic on each side to make the latency gate meaningful.

## 6. Demo and deployment · planned

**What it proves.** Someone can reproduce the rollout on a single EC2 demo VM and explain the result using version responses, metrics, and decision logs. The demo should cover healthy promotion, candidate-only rollback, low-volume hold, drain completion, and controller restart recovery.

- Use Vegeta to send a steady, bounded rate to an endpoint you control. Change one condition at a time, such as enabling errors on candidate `/work` or killing only the controller. Record throughput, HTTP 5xx, failed requests, and P95/P99. Keep fault-to-decision time separate from decision-to-stable-only time so you can tell whether measurements or route application accounted for a delay.
- Use Grafana to show stable and candidate by version, annotate confirmed route changes, and show counts alongside percentiles. Add Loki logs searchable by rollout ID and keep secrets out of logs. A rollout history should let the maintainer see who issued a manual command and why an automated decision fired.
- Use GitHub Actions to verify Go code and image builds. Terraform should describe one VM and restricted access. Keep database, Docker socket, dashboard, and management endpoints private. Require maintainer authentication for rollout mutations and manage production secrets outside the repository. Use trusted digests and pin or review external dependencies.
- Agree on paid resources and public exposure before provisioning. A private demo reached over an SSH tunnel keeps administrative ports private. A public app endpoint makes live audience testing easier and needs a narrower public route, TLS, and explicit authorization. Verify any public exposure from a separate client and verify only the intended endpoint responds.
- Deploy schema-compatible versions. Both versions can read and write during a rollout, and abort needs the old code to be able to continue using data written by the candidate. Confirm a telemetry failure produces the expected hold before relying on automatic promotion.

A cohesive milestone commit after the restart demo is `feat: add manual rollouts and restart recovery`.
