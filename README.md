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
   A backup that came over Telegram is split into `.asamirror.001`, `.002`, ... (50 MB per file
   there): keep all parts in one folder (or upload them together) and pick `.001`; a missing
   part is named before anything is loaded.
   Since 0.4.0 a project comes as two files: its **program** (`<project>-app-<key>.asamirror`, the
   Docker images, ~99% of the size, made once per deploy) and the **nightly** file
   (`<project>-<day>.asamirror`: database, settings, uploaded files; usually a few MB). Pick the
   nightly file; the mirror takes the program from the same folder, or skips it when this mirror
   already runs that program (a new night then loads in seconds). Both open with the same password.
3. The mirror decrypts, loads the program, restores the database (checked table by table)
   and starts it. Users reach it by its own domain once DNS / `hosts` points the domain to
   the mirror and the mirror's certificate (`/ca.crt`) is installed.

Command line: `sudo asa-mirror load <file>.asamirror`, `asa-mirror status`, `asa-mirror inspect <file>`.

## Any project, not only one kind

- **Factory sites** (one container + Postgres): the built image, last night's checked `pg_dump`,
  settings and uploaded files.
- **Systems** (docker compose stacks or plain containers): captured from the running containers
  themselves (same images, environment, command, user and folders), described by a `mirror.json`
  next to the project's key on the server:

```json
{
  "kind": "system",
  "containers": ["shop-backend-1", "shop-frontend-1"],
  "entry": { "container": "shop-frontend-1", "port": 80, "health": "/" },
  "domains": ["shop.example.com"],
  "routes": [{ "domain": "api.shop.example.com", "container": "shop-backend-1", "port": 3000 }],
  "empty": ["/var/log/nginx"],
  "pause": ["shop-backend-1"],
  "telegram": { "webhookPath": "/api/telegram/webhook", "secretEnv": "TELEGRAM_WEBHOOK_SECRET" }
}
```

`pause` freezes a container for the instant its folders are copied (SQLite and other file
databases stay consistent); `empty` folders start empty (logs, caches); `routes` send other
domains to other containers; `telegram` enables Telegram login on the mirror (below).

## Logging in on the mirror (outbox)

The mirror is for people to see their own data, not a service. Logins that need SMS or Telegram
still work:

- The mirror's DNS answers every outside name with the mirror itself and the projects trust the
  mirror's certificate, so an SMS gateway or Telegram call reaches the mirror instead of the
  internet. The mirror answers like the real service (Kavenegar, Telegram; others get a generic
  success) and shows the message on the page under **Outbox**: number and code.
- Bots that log people in through Telegram: on the page, the user's Telegram id and `/start login`
  go to the bot the way Telegram would deliver them; the bot's reply (code or one-time link)
  appears in the Outbox.
- A project calling its own domain (or another loaded project's) reaches that project, not the outbox.

## Safety

- The backup's private key is sealed with its password (age, scrypt); the server that makes
  backups only holds the public key. A lost password cannot be recovered.
- Projects run on internal Docker networks with no route out: even if the mirror is ever
  plugged into a network, they cannot send SMS, payments or messages; those land in the Outbox.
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
