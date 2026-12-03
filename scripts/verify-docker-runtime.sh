#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
unset DOCKER_CONTEXT DOCKER_TLS_VERIFY DOCKER_CERT_PATH
export DOCKER_HOST=unix:///var/run/docker.sock

registry_id=
image_tag=
cleanup() {
    if [ -n "$image_tag" ]; then
        docker image rm "$image_tag" >/dev/null 2>&1 || true
    fi
    if [ -n "$registry_id" ]; then
        docker stop -t 3 "$registry_id" >/dev/null || true
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

docker version --format '{{.Server.APIVersion}}' >/dev/null
socket_mode=$(stat -c '%a' /var/run/docker.sock)
case "$socket_mode" in
    *[2367]) printf 'Docker socket permits writes by other users\n' >&2; exit 1 ;;
esac
stat -c 'Docker socket owner/group: %U/%G, permissions: %a' /var/run/docker.sock
if ! docker image inspect leeway-demo:latest >/dev/null 2>&1; then
    docker build -t leeway-demo:latest .
fi
docker compose up -d

for service in stable candidate traefik prometheus; do
    container_id=$(docker compose ps -q "$service")
    [ -n "$container_id" ]
    if docker inspect --format '{{.HostConfig.Privileged}}' "$container_id" | grep -qx true; then
        printf 'Unexpected privileged mode on %s\n' "$service" >&2
        exit 1
    fi
    mounts=$(docker inspect --format '{{range .Mounts}}{{println .Source}}{{println .Destination}}{{end}}' "$container_id")
    if printf '%s\n' "$mounts" | grep -Eq '(^(/|/var|/run|/var/run)$|docker[.]sock)'; then
        printf 'Unexpected Docker socket or parent mount on %s\n' "$service" >&2
        exit 1
    fi
done
printf 'Compose services have no Docker socket mount\n'

stable_id=$(docker compose ps -q stable)
network=$(docker inspect --format '{{range $name, $endpoint := .NetworkSettings.Networks}}{{$name}}{{end}}' "$stable_id")
registry_id=$(docker run -d --rm -p 127.0.0.1::5000 registry:3.1.2)
registry=$(docker port "$registry_id" 5000/tcp)
curl -fsS --retry 15 --retry-connrefused --retry-delay 1 --retry-max-time 20 --max-time 2 "http://$registry/v2/" >/dev/null

repository="$registry/leeway-demo"
image_tag="$repository:runtime-check"
docker build -t "$image_tag" .
push_output=$(docker push "$image_tag")
digest=$(printf '%s\n' "$push_output" | awk '{for (i = 1; i < NF; i++) if ($i == "digest:") print $(i + 1)}' | tail -n 1)
case "$digest" in
    sha256:*) ;;
    *) printf 'Registry push did not report a SHA-256 digest\n' >&2; exit 1 ;;
esac

go run ./cmd/docker-check check-candidate "$repository@$digest" "$network"
