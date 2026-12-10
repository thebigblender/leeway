#!/bin/bash
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y ca-certificates curl git jq openssl python3 snapd tmux fish

install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
cat >/etc/apt/sources.list.d/docker.sources <<'SOURCE'
Types: deb
URIs: https://download.docker.com/linux/ubuntu
Suites: noble
Components: stable
Signed-By: /etc/apt/keyrings/docker.asc
SOURCE
apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
systemctl enable --now docker
usermod -aG docker ubuntu

if ! snap list amazon-ssm-agent >/dev/null 2>&1; then
    snap install amazon-ssm-agent --classic
fi
snap start --enable amazon-ssm-agent

go_archive=$(mktemp)
trap 'rm -f "$go_archive"' EXIT
curl -fsSL https://go.dev/dl/go1.27.5.linux-amd64.tar.gz -o "$go_archive"
printf '174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91  %s\n' "$go_archive" | sha256sum -c -
install -d -m 0755 /opt/leeway-go
tar -xzf "$go_archive" -C /opt/leeway-go --strip-components=1
ln -sf /opt/leeway-go/bin/go /usr/local/bin/go
runuser -u ubuntu -- /usr/local/bin/go install github.com/tsenart/vegeta/v12@v12.13.0
