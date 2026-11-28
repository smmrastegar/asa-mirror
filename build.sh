#!/usr/bin/env bash
# Build the release bundle HERE (owner's choice: not in GitHub Actions).
#
#   ./build.sh 0.1.0
#
# Inputs, kept in ../vendor-dl/ (outside the repo):
#   docker-29.10.1.tgz       https://download.docker.com/linux/static/stable/x86_64/ (sha256 checked below)
#   postgres-17-alpine.tar   docker save postgres:17-alpine  (the same version the factory runs)
# Output: ../dist/asa-mirror-linux-x64.tar.gz (+ .sha256) and ../dist/install.sh (the online one-liner).
set -euo pipefail
cd "$(dirname "$0")"
VER="${1:?usage: build.sh <version>}"
export PATH="$HOME/tools/go/bin:$PATH" GOPATH="$HOME/tools/gopath"

V=../vendor-dl
DOCKER_TGZ=$V/docker-29.10.1.tgz
echo "061642059fa7f2ed9b2f04a327a951cff4249585cf04b2661c2a6539197c9962  $DOCKER_TGZ" | sha256sum -c --quiet -
PG_TAR=$V/postgres-17-alpine.tar
[ -s "$PG_TAR" ] || { echo "missing $PG_TAR: docker save postgres:17-alpine > $PG_TAR"; exit 1; }

(cd src && go vet ./... && GOOS=linux go vet ./... && go test ./... >/dev/null \
  && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VER" -o ../../dist/asa-mirror .)

# python tarfile: Windows loses the executable bits, so modes and owners are set here
python - "$VER" <<'EOF'
import io, os, sys, tarfile, hashlib
ver = sys.argv[1]
out = "../dist/asa-mirror-linux-x64.tar.gz"
def add(t, src, name, mode):
    ti = t.gettarinfo(src, name); ti.mode = mode; ti.uid = ti.gid = 0; ti.uname = ti.gname = "root"
    with open(src, "rb") as f: t.addfile(ti, f)
with tarfile.open(out, "w:gz", compresslevel=6) as t:
    add(t, "../dist/asa-mirror", "asa-mirror/bin/asa-mirror", 0o755)
    with tarfile.open("../vendor-dl/docker-29.10.1.tgz") as d:
        for m in d.getmembers():
            if m.isfile():
                m.name = "asa-mirror/docker/" + os.path.basename(m.name); m.mode = 0o755; m.uid = m.gid = 0
                t.addfile(m, d.extractfile(m))
    add(t, "../vendor-dl/postgres-17-alpine.tar", "asa-mirror/images/postgres-17-alpine.tar", 0o644)
    for f, mode in [("install.sh", 0o755), ("start.sh", 0o755), ("asa-mirror-docker.service", 0o644), ("asa-mirror.service", 0o644)]:
        add(t, "install/" + f, "asa-mirror/" + f, mode)
    v = tarfile.TarInfo("asa-mirror/VERSION"); b = (ver + "\n").encode(); v.size = len(b); v.mode = 0o644
    t.addfile(v, io.BytesIO(b))
h = hashlib.sha256(open(out, "rb").read()).hexdigest()
open(out + ".sha256", "w").write(f"{h}  {os.path.basename(out)}\n")
print(out, os.path.getsize(out) >> 20, "MB", h)
EOF
cp install/install.sh ../dist/install.sh
