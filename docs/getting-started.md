# Run the Leeway controller locally

Use Linux with Go 1.27+, Docker Engine and the Compose v2 CLI, `curl`, `jq`, and OpenSSL. These are Fish commands. Run them from the repository root on a fresh demo project. Ports 3000, 5433, 8080, 8081, 8090, and 9090 should be available.

## 1. Build the app and pin a candidate digest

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

## 2. Start Compose and the controller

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

## 3. Try the rollout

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
