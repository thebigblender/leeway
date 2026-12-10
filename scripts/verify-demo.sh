#!/usr/bin/env bash
# Runs a disposable lab on the local Docker daemon. Only loopback is targeted.
set -euo pipefail

cd "$(dirname "$0")/.."
root=$PWD
for tool in curl docker go jq openssl python3 vegeta; do
    command -v "$tool" >/dev/null || { echo "Missing prerequisite: $tool" >&2; exit 1; }
done
for url in http://127.0.0.1:8080 http://127.0.0.1:8090 http://127.0.0.1:9090 http://127.0.0.1:3000; do
    if curl -sS --max-time 1 -o /dev/null "$url" 2>/dev/null; then
        echo "Stop the service at $url before running the isolated demo." >&2
        exit 1
    fi
done

mkdir -p .leeway/reports
reports=$(mktemp -d "$root/.leeway/reports/demo.XXXXXX")
lab=$(mktemp -d)
project="leeway-demo-${lab##*.}"
project=${project,,}
base="leeway-demo:$project"
controller=
registry=
load=
declare -a images=("$base")
api=http://127.0.0.1:8090/rollout
web=http://127.0.0.1:8080
grafana=http://127.0.0.1:3000

compose() { docker compose -p "$project" -f compose.yaml -f compose.rollout.yaml -f compose.demo.yaml "$@"; }
stop_controller() {
    if [[ -n $controller ]]; then kill "$controller" 2>/dev/null || true; wait "$controller" 2>/dev/null || true; controller=; fi
}
cleanup() {
    local result=$?
    trap - EXIT
    if [[ -n $load ]]; then kill "$load" 2>/dev/null || true; wait "$load" 2>/dev/null || true; fi
    stop_controller
    if [[ $result != 0 ]]; then
        for file in "$reports"/*.log; do [[ -f $file ]] && tail -n 10 "$file"; done
        compose ps || true
    fi
    while read -r container; do
        [[ -z $container ]] || docker rm -f "$container" >/dev/null
    done < <(docker ps -aq --filter "network=${project}_app" --filter label=io.leeway.owner=leeway-manual 2>/dev/null)
    compose down -v >/dev/null 2>&1 || true
    if [[ -n $registry ]]; then docker stop -t 2 "$registry" >/dev/null || true; fi
    for image in "${images[@]}"; do docker image rm "$image" >/dev/null 2>&1 || true; done
    rm -rf -- "$lab"
    echo "Reports: $reports"
    exit "$result"
}

cp compose.yaml compose.rollout.yaml compose.demo.yaml "$lab"
mkdir -p "$lab/infra"
cp -r infra/prometheus infra/observability infra/traefik "$lab/infra/"
sed -i "s|leeway-demo:latest|$base|" "$lab/compose.yaml"
go build -o "$lab/controller" ./cmd/controller
cd "$lab"
trap cleanup EXIT
mkdir -p .leeway/{routes,metrics,logs}
(
    umask 077
    openssl rand -hex 32 >.leeway/token
    printf 'Authorization: Bearer %s\n' "$(cat .leeway/token)" >.leeway/auth-header
    password=$(openssl rand -hex 32)
    printf 'GF_SECURITY_ADMIN_PASSWORD=%s\n' "$password" >.leeway/grafana.env
    printf 'user = "admin:%s"\n' "$password" >.leeway/grafana-curl
)
LEEWAY_DB_PASSWORD=$(openssl rand -hex 24)
export LEEWAY_DB_PASSWORD
export LEEWAY_DATABASE_URL="postgres://leeway:$LEEWAY_DB_PASSWORD@127.0.0.1:5433/leeway?sslmode=disable"
export LEEWAY_MAINTAINER_TOKEN_FILE="$lab/.leeway/token"
export LEEWAY_APP_NETWORK="${project}_app"

docker build -t "$base" "$root"
compose up -d --wait
registry=$(docker run -d --rm -p 127.0.0.1::5000 registry:3.1.2)
registry_address=$(docker port "$registry" 5000/tcp)
curl -fsS --retry 10 --retry-all-errors --retry-delay 1 "http://$registry_address/v2/" >/dev/null
repository="$registry_address/leeway-demo"
images+=("$repository:healthy" "$repository:failing")
docker tag "$base" "$repository:healthy"
printf 'FROM %s\nENV DEMO_FAIL=1\n' "$base" | docker build -f - -t "$repository:failing" .
push_digest() {
    local digest
    digest=$(docker push "$repository:$1" | awk '/digest:/ { print $(NF-2) }')
    [[ $digest == sha256:* ]]
    printf '%s@%s\n' "$repository" "$digest"
}
healthy=$(push_digest healthy)
failing=$(push_digest failing)

wait_for() {
    local timeout=$1; shift
    local until=$((SECONDS + timeout))
    while (( SECONDS < until )); do
        if "$@"; then return; fi
        sleep .2
    done
    echo "Timed out: $*" >&2
    status >&2 || true
    return 1
}
operator() { curl --max-time 3 -fsS --header @.leeway/auth-header "$@"; }
status() { operator "$api" 2>/dev/null; }
settled() {
    status | jq -e '.desired.revision == .confirmed.revision and (.drain == null or .drain.completed_at != null)' >/dev/null
}
confirmed() { status | jq -e --argjson rev "$1" '.confirmed.revision == $rev' >/dev/null; }
decision() {
    status | jq -e --arg id "$id" --arg reason "$1" '.decision | select(.rollout_id == $id and .reason == $reason)'
}
launch() {
    local image=$1 label=$2; shift 2
    stop_controller
    LEEWAY_CANDIDATE_IMAGE="$image" ./controller "$@" >"$reports/$label.log" 2>&1 &
    controller=$!
    wait_for 20 status >/dev/null
}
action() {
    local revision=$1 name=$2; shift 2
    operator --json "$(jq -nc --argjson rev "$revision" "$@")" "$api/$name"
}
start() {
    local revision
    revision=$(status | jq -er .desired.revision)
    accepted=$(action "$revision" start --arg version "$1" '{revision:$rev, version:$version}')
    id=$(jq -er .rollout_id <<<"$accepted")
    canary=$(jq -er .revision <<<"$accepted")
    wait_for 25 confirmed "$canary"
}
transition() { action "$1" "$2" '{revision:$rev}' >/dev/null; }
sample() {
    local scenario=$1 rate=$2 duration=$3
    printf 'GET %s/work\n' "$web" |
        vegeta attack -rate="$rate/s" -duration="$duration" -timeout=3s -max-workers=96 >"$reports/$scenario.bin" &
    load=$!
}
report() {
    local scenario=$1
    wait "$load"
    load=
    vegeta report -type=json "$reports/$scenario.bin" >"$reports/$scenario.vegeta.json"
    jq '{
        requests, throughput, p95_ns: .latencies["95th"], p99_ns: .latencies["99th"],
        http_5xx: ([.status_codes | to_entries[] | select(.key | test("^5[0-9][0-9]$")) | .value] | add // 0),
        failed_requests: (.requests - (.requests * .success | round))
    }' "$reports/$scenario.vegeta.json" >"$reports/$scenario.summary.json"
}
auto=(-evaluate -evaluation-window=12s -evaluation-deadline=45s)

launch "$failing" rollback "${auto[@]}"
wait_for 15 settled
test "$(curl -sS -o /dev/null -w '%{http_code}' "$api")" = 401
test "$(curl -sS -o /dev/null -w '%{http_code}' --json '{"revision":1,"version":"denied"}' "$api/start")" = 401
start v2
rollback_id=$id
sample rollback 700 22s
wait_for 40 decision candidate_error_regression >"$reports/rollback.decision.json"
wait_for 20 confirmed "$((canary+1))"
status | jq -e '.confirmed.phase == "aborted" and .confirmed.weights.stable == 100' >/dev/null
status >"$reports/rollback.confirmed.json"
report rollback
wait_for 20 settled
vegeta encode -to=json "$reports/rollback.bin" | python3 "$root/scripts/report-rollback.py" "$reports" >"$reports/rollback.timing.json"
echo "Verified candidate-only rollback and recorded Vegeta metrics and rollback timing"

launch "$healthy" hold "${auto[@]}"
start v3
sample hold 2 17s
wait_for 25 decision insufficient_requests >"$reports/hold.decision.json"
report hold
compose stop prometheus
wait_for 25 decision measurements_unavailable >"$reports/telemetry-outage.decision.json"
transition "$canary" abort
wait_for 20 settled
compose up -d --wait prometheus
echo "Verified low-volume and Prometheus-outage holds"

launch "$healthy" recovery-start
start v4
mid=$((canary+1))
launch "$healthy" recovery-pause -pause-before-confirming "$mid"
pending_on_proxy() {
    status | jq -e --argjson mid "$mid" '.desired.revision == $mid and .confirmed.revision == ($mid-1)' >/dev/null &&
        curl -fsSD - -o /dev/null "$web/version" | tr -d '\r' | grep -iq "^X-Leeway-Revision: $mid$"
}
transition "$canary" advance
wait_for 20 pending_on_proxy
kill -KILL "$controller"
wait "$controller" 2>/dev/null || true
controller=
launch "$healthy" recovery-restart
wait_for 15 confirmed "$mid"
status >"$reports/recovery.confirmed.json"
echo "Verified restart after route application and before confirmation"

candidate_ip=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$id")
slow_seen() {
    curl -fsS --max-time 1 "http://$candidate_ip:8000/metrics" | grep '^demo_in_flight_requests [1-9]' >/dev/null
}
curl -fsS --max-time 10 "$web/slow" >"$reports/drain-slow-a.txt" & slow_a=$!
curl -fsS --max-time 10 "$web/slow" >"$reports/drain-slow-b.txt" & slow_b=$!
wait_for 3 slow_seen
transition "$mid" abort
wait_for 15 confirmed "$((mid+1))"
for _ in {1..20}; do test "$(curl -fsS "$web/version")" = v1; done
wait "$slow_a"; wait "$slow_b"
grep -qx 'slow work complete' "$reports/drain-slow-a.txt"
grep -qx 'slow work complete' "$reports/drain-slow-b.txt"
wait_for 20 settled
status | jq -e '.drain.outcome == "drained"' >"$reports/drain.outcome.json"
echo "Verified drain while new requests stayed on stable"

launch "$healthy" promotion "${auto[@]}"
start v5
sample promotion 700 42s
wait_for 60 confirmed "$((canary+2))"
status | jq -e '.confirmed.phase == "promoted" and .confirmed.candidate.version == "v5"' >/dev/null
report promotion
wait_for 25 settled
echo "Verified healthy automatic promotion"

operator "$api/history?rollout_id=$rollback_id" >"$reports/rollback.history.json"
jq -e 'any(.[]; .kind == "command" and .actor == "maintainer") and
       any(.[]; .kind == "decision" and .action == "rollback") and
       any(.[]; .kind == "route_confirmed" and .action == "aborted")' "$reports/rollback.history.json" >/dev/null

dashboard_ready() {
    curl -fsS --max-time 2 --config .leeway/grafana-curl "$grafana/api/dashboards/uid/leeway-rollout" |
        jq -e '.dashboard.panels | length == 5'
}
logs_ready() {
    curl -fsS --max-time 3 --config .leeway/grafana-curl -G "$grafana/api/datasources/proxy/uid/leeway-loki/loki/api/v1/query_range"         --data-urlencode "query={job=\"leeway-controller\"} | json | rollout_id=\"$rollback_id\"" --data-urlencode 'limit=30'         >"$reports/rollback.loki.json" &&
        jq -e '[.data.result[].values[][1] | fromjson] | any(.rollout_id == $id and .action == "rollback")'             --arg id "$rollback_id" "$reports/rollback.loki.json" >/dev/null
}
wait_for 25 dashboard_ready >/dev/null
curl -fsS --config .leeway/grafana-curl "$grafana/api/dashboards/uid/leeway-rollout" >"$reports/dashboard.json"
metric_ready() {
    curl -fsS --max-time 3 --config .leeway/grafana-curl -G \
        "$grafana/api/datasources/proxy/uid/leeway-prometheus/api/v1/query" --data-urlencode "query=$1" |
        jq -e '.status == "success" and (.data.result | length > 0)' >/dev/null
}
while IFS= read -r query; do
    wait_for 15 metric_ready "$query"
done < <(jq -er '.dashboard.panels[] | select(.type == "timeseries") | .targets[0].expr' "$reports/dashboard.json")
wait_for 30 logs_ready
for service in postgres traefik prometheus grafana; do
    docker inspect --format '{{json .HostConfig.PortBindings}}' "$(compose ps -q "$service")" |
        jq -e 'length > 0 and ([.[][] | .HostIp] | all(. == "127.0.0.1"))' >/dev/null
done
for service in loki alloy; do
    docker inspect --format '{{json .HostConfig.PortBindings}}' "$(compose ps -q "$service")" |
        jq -e 'length == 0' >/dev/null
done
for secret in "$(cat .leeway/token)" "$LEEWAY_DB_PASSWORD" "$(cut -d= -f2 .leeway/grafana.env)"; do
    if grep -Fq "$secret" .leeway/logs/rollouts.jsonl "$reports"/*.log; then
        echo "A demo secret appeared in logs" >&2
        exit 1
    fi
done
echo "Verified maintainer authentication, audit history, the Grafana dashboard, Loki lookup, and loopback port bindings"
