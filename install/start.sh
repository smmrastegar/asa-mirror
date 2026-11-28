#!/bin/sh
# Start the mirror without systemd (WSL on Windows): Docker in the background, then the
# mirror page in the foreground, so the Windows task that runs this keeps the WSL
# distribution alive. With --docker-only it returns once Docker answers.
export PATH=/opt/asa-mirror/docker:$PATH DOCKER_HOST=unix:///run/asa-mirror/docker.sock
mkdir -p /run/asa-mirror /var/log/asa-mirror
if ! docker version >/dev/null 2>&1; then
  # same flags as asa-mirror-docker.service
  dockerd --host unix:///run/asa-mirror/docker.sock --data-root /var/lib/asa-mirror/docker \
    --exec-root /run/asa-mirror/exec --pidfile /run/asa-mirror/docker.pid \
    --iptables=false --ip6tables=false --ip-forward=false --bridge=none \
    --log-driver local --log-opt max-size=20m >> /var/log/asa-mirror/docker.log 2>&1 &
  i=0
  until docker version >/dev/null 2>&1; do i=$((i + 1)); [ $i -lt 60 ] || exit 1; sleep 1; done
fi
[ "${1:-}" = --docker-only ] && exit 0
exec /opt/asa-mirror/bin/asa-mirror serve >> /var/log/asa-mirror/serve.log 2>&1
