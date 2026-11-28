# asa-mirror

An offline recovery mirror: a machine with **no internet** that brings a project back
from its latest encrypted backup — the same built program, its full database and its
uploaded files — and keeps it running there until the main servers are back.

آینهٔ ریکاوری آفلاین: روی ماشینی بدون اینترنت، آخرین بکاپ رمزشدهٔ پروژه را با رمزش
بارگذاری می‌کند و همان برنامه را با دیتابیس و فایل‌هایش کامل بالا می‌آورد.

## Install (Linux x86_64 with systemd, e.g. Ubuntu 20.04+)

Download `asa-mirror-linux-x64.tar.gz` from the [latest release](https://github.com/smmrastegar/asa-mirror/releases/latest)
on any computer, copy it to the mirror (USB), then:

```bash
tar -xzf asa-mirror-linux-x64.tar.gz && sudo ./asa-mirror/install.sh
```

Nothing is downloaded: Docker (static, its own socket and data directory, never touching
another Docker on the machine) and PostgreSQL 17 are inside the bundle. If the machine
does have internet, one line does the same:

```bash
curl -fsSL https://github.com/smmrastegar/asa-mirror/releases/latest/download/install.sh | sudo sh
```

Windows (WSL2) bundle: coming next.

## Recover

1. Open `https://<mirror>:8090/` and log in with the page password set at install.
2. Pick the `.asamirror` file (USB stick, or upload it) and type **the backup's password**.
3. The mirror decrypts, loads the program, restores the database (checked table by table)
   and starts it. Users reach it by its own domain once DNS / `hosts` points the domain to
   the mirror and the mirror's certificate (`/ca.crt`) is installed.

Command line: `sudo asa-mirror load <file>.asamirror`, `asa-mirror status`, `asa-mirror inspect <file>`.

## Safety

- The backup's private key is sealed with its password (age, scrypt); the server that makes
  backups only holds the public key. A lost password cannot be recovered.
- Projects run on an internal Docker network with no route out: even if the mirror is ever
  plugged into a network, they cannot send SMS, payments or messages.
- Loading a newer backup keeps the current copy running until the new one answers, saves the
  database the mirror had (`before-*.dump`, what users entered on the mirror), and puts the
  previous copy back if the new one does not come up.
- Use full-disk encryption on the mirror: restored data and settings live in `/var/lib/asa-mirror`.

## Build

`./build.sh <version>` (Go 1.27+, bash, python3). Needs `../vendor-dl/docker-29.10.1.tgz` and
`../vendor-dl/postgres-17-alpine.tar`; writes `../dist/`.

## Third-party components in the bundle

Docker Engine static binaries (Apache-2.0, https://github.com/moby/moby), the official
`postgres:17-alpine` image (PostgreSQL License; Alpine Linux packages under their own licenses,
sources at https://github.com/docker-library/postgres and https://gitlab.alpinelinux.org),
age (BSD-3-Clause), klauspost/compress (BSD-3-Clause / Apache-2.0).
