#!/bin/bash
# Google runs this as root on every boot, so each step must be safe to repeat.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive

# Docker settings, written before the install so the first start uses them.
# Logs: at most 3 files of 10 MB per container, so they can't fill the disk.
# live-restore: containers keep running while Docker itself restarts.
mkdir -p /etc/docker
cat > /etc/docker/daemon.json <<'EOF'
{
  "log-driver": "json-file",
  "log-opts": { "max-size": "10m", "max-file": "3" },
  "live-restore": true
}
EOF

# Install Docker from Docker's own package source, only if something is missing.
if ! docker compose version >/dev/null 2>&1; then
  # Debian's automatic updates may be using apt at boot; wait up to 5 minutes.
  apt="apt-get -y -o DPkg::Lock::Timeout=300"

  $apt update
  $apt install ca-certificates curl

  # The key lets apt check that packages really come from Docker.
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL --retry 5 https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc
  chmod a+r /etc/apt/keyrings/docker.asc

  cat > /etc/apt/sources.list.d/docker.sources <<EOF
Types: deb
URIs: https://download.docker.com/linux/debian
Suites: $(. /etc/os-release && echo "$VERSION_CODENAME")
Components: stable
Architectures: $(dpkg --print-architecture)
Signed-By: /etc/apt/keyrings/docker.asc
EOF

  $apt update
  $apt install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
fi

# Start Docker now and after every reboot.
systemctl enable --now docker

# The app's files and secrets live here. Other users on the VM can't read it.
install -d -m 750 /opt/tomato
