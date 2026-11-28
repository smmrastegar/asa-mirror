#!/bin/sh
# asa-mirror installer for Linux (x86_64). Offline: everything it needs is in this folder.
#
#   tar -xzf asa-mirror-linux-x64.tar.gz && sudo ./asa-mirror/install.sh
#
# Online, the same in one line (downloads the bundle from GitHub first):
#   curl -fsSL https://github.com/smmrastegar/asa-mirror/releases/latest/download/install.sh | sudo sh
#
# What it does:
#   - copies the mirror to /opt/asa-mirror, data goes to /var/lib/asa-mirror
#   - its own Docker (static binaries, own socket /run/asa-mirror/docker.sock and data dir),
#     so an existing Docker on this machine is never touched; it does not change iptables
#   - loads Postgres 17 from the bundle, starts the mirror page on https://<this box>:8090
# Running it again upgrades in place and keeps every loaded project.
#
# To remove: systemctl disable --now asa-mirror asa-mirror-docker; rm -rf /opt/asa-mirror
#            /etc/systemd/system/asa-mirror*.service   (and /var/lib/asa-mirror = all mirror data)
set -eu

REPO_URL="https://github.com/smmrastegar/asa-mirror/releases/latest/download/asa-mirror-linux-x64.tar.gz"
OPT=/opt/asa-mirror
STATE=/var/lib/asa-mirror
SOCK=unix:///run/asa-mirror/docker.sock

say() { printf '\033[36m%s\033[0m\n' "$*"; }
die() { printf '\033[31m%s\033[0m\n' "$*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || die "run as root: sudo $0"
[ "$(uname -m)" = x86_64 ] || die "x86_64 only (this is $(uname -m))"

HERE=""
case "$0" in */*) HERE=$(cd "$(dirname "$0")" && pwd) ;; esac
if [ -z "$HERE" ] || [ ! -x "$HERE/bin/asa-mirror" ]; then
  # started as "curl ... | sh": fetch the bundle, then run its own installer
  command -v curl >/dev/null || die "no bundle next to this script and no curl to fetch it"
  T=$(mktemp -d)
  say "downloading the bundle from GitHub"
  curl -fL --retry 3 -o "$T/b.tgz" "$REPO_URL"
  tar -xzf "$T/b.tgz" -C "$T"
  exec sh "$T/asa-mirror/install.sh"
fi

say "1/5 checking this machine"
for m in overlay br_netfilter veth bridge; do modprobe "$m" 2>/dev/null || true; done
grep -qw overlay /proc/filesystems || die "the kernel has no overlay filesystem (needed by Docker)"
[ -d /sys/fs/cgroup ] || die "no cgroups at /sys/fs/cgroup"
free_kb=$(df -Pk /var/lib 2>/dev/null | awk 'NR==2 {print $4}')
[ "${free_kb:-0}" -gt 5242880 ] || say "warning: less than 5 GB free under /var/lib; a project backup needs a few GB"

say "2/5 copying to $OPT"
if [ -d /run/systemd/system ]; then systemctl stop asa-mirror 2>/dev/null || true; fi
mkdir -p "$OPT" "$STATE"
chmod 700 "$STATE"
for d in bin docker images; do rm -rf "${OPT:?}/$d.new"; cp -a "$HERE/$d" "$OPT/$d.new"; rm -rf "${OPT:?}/$d"; mv "$OPT/$d.new" "$OPT/$d"; done
cp "$HERE/start.sh" "$HERE/VERSION" "$OPT/"
chmod 755 "$OPT/start.sh" "$OPT/bin/asa-mirror" "$OPT"/docker/*
ln -sf "$OPT/bin/asa-mirror" /usr/local/bin/asa-mirror

# ports: 80/443 may already be taken (a web server); then 8080/8443
busy() { (ss -Hltn 2>/dev/null || netstat -ltn 2>/dev/null) | awk '{print $4}' | grep -Eq "[:.]$1\$"; }
if [ ! -f "$STATE/conf.json" ]; then
  http=80; https=443
  if busy 80 || busy 443; then http=8080; https=8443; say "80/443 are in use here: projects will be on 8080/8443"; fi
  printf '{"ui":8090,"http":%s,"https":%s,"sitePorts":{}}\n' "$http" "$https" > "$STATE/conf.json"
  chmod 600 "$STATE/conf.json"
fi

say "3/5 starting the mirror's Docker"
if [ -d /run/systemd/system ]; then
  cp "$HERE/asa-mirror-docker.service" "$HERE/asa-mirror.service" /etc/systemd/system/
  systemctl daemon-reload
  systemctl enable --now asa-mirror-docker >/dev/null
else
  # no systemd (WSL): start.sh brings Docker up; the Windows task keeps start.sh running
  "$OPT/start.sh" --docker-only
fi
i=0
until DOCKER_HOST=$SOCK "$OPT/docker/docker" version >/dev/null 2>&1; do
  i=$((i + 1)); [ $i -lt 60 ] || die "the mirror's Docker did not start (journalctl -u asa-mirror-docker, or /var/log/asa-mirror/docker.log)"
  sleep 1
done

say "4/5 loading Postgres 17"
for img in "$OPT"/images/*.tar; do DOCKER_HOST=$SOCK "$OPT/docker/docker" load -q -i "$img"; done

say "5/5 the mirror page"
if [ ! -f "$STATE/ui.pass" ]; then
  if [ -t 0 ]; then
    asa-mirror set-password
  else
    pw=$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')
    printf '%s\n' "$pw" | asa-mirror set-password >/dev/null
    say "page password (shown once; change it with: sudo asa-mirror set-password):  $pw"
  fi
fi
if [ -d /run/systemd/system ]; then
  systemctl enable asa-mirror >/dev/null
  systemctl restart asa-mirror
fi

ip=$(hostname -I 2>/dev/null | awk '{print $1}')
say "done: asa-mirror $(cat "$OPT/VERSION")"
echo "  mirror page:  https://${ip:-<this box>}:8090/   (the browser warns until the mirror's certificate is installed)"
echo "  load a backup there, or:  sudo asa-mirror load <file>.asamirror"
