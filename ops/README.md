# omni on Docker Compose — operator page

Self-hosting and evaluation path. The appliance (RPM + systemd) never uses
this directory — see "Docker" in `docs/kb/deployment.md` for what the
Compose stack trades away.

Model: one process per systemd unit is one process per container.
`docker-compose.yml` **is** the plugin roster — one service per
`packaging/plugins.d/<name>.json` drop-in, named after the drop-in. The
image (`Dockerfile`) carries every binary; each service just picks its own.
There is no converger and no `dnf install` path: adding a plugin is adding
a service (plus its uid row in `Dockerfile`).

## Build

```sh
docker build -f ops/Dockerfile -t omni:compose .
```

The build compiles `cmd/omni` and every `plugins/<name>` module (search
with cgo, the rest without — same split as `build-rpm.sh` / the specs'
`%build` sections) and bakes the ONNX Runtime `.so` the search plugin
needs at `/usr/lib/omni-search`. Model files are deliberately NOT baked
(see below).

## First boot

1. Create the secrets file `ops/omni.env` (never committed — it holds
   secrets the way the appliance's `/etc/omni/*-plugin.secrets` files do):

   ```sh
   JWT_SECRET=<random>
   PGPASSWORD=postgres
   # + OAuth / storage / LLM secrets as needed
   ```

2. Fetch the model files into named volumes. The chat plugin's speech
   recogniser and the search embedder need files on disk that the image does not ship:

   - search: `model_quantized.onnx` + `tokenizer.json` from
     `huggingface.co/jinaai/jina-embeddings-v2-base-code` (`onnx/`
     directory) → `search-models` volume (mounted at
     `/usr/lib/omni-search/models`).
   - chat (the `transcribe` handler): `encoder.int8.onnx`,
     `decoder.int8.onnx`, `joiner.int8.onnx`, `tokens.txt` (the sherpa-onnx
     export of `nvidia/parakeet-tdt-0.6b-v3`) → `chat-models` volume
     (mounted at `/usr/lib/omni-chat/models`).

   Without the search model the search plugin still starts but registers as
   needs-configuration — the plugins page says so instead of crash-looping.
   Without the speech model chat serves as usual without `transcribe`, and
   `chat.models` reports `voice: false` with the reason.

3. Bring up the stack:

   ```sh
   docker compose -f ops/docker-compose.yml up -d --build
   ```

   The server self-migrates on boot (same as the appliance) and serves on
   `http://localhost:8080`.

## What lives where

| State | Volume | Path in container |
|---|---|---|
| Postgres data | `pgdata` | `/var/lib/postgresql/data` |
| Bootstrap socket dir (peer-checked plugin auth) | `run-omni` (shared by every service) | `/run/omni` |
| Server state | `omni-state` | `/var/lib/omni` |
| Plugin state | `<name>-state` (git: `git-cache`) | the unit's `StateDirectory` / `CacheDirectory` path (`/var/lib/omni-<x>`, git: `/var/cache/omni-git`) |
| Models | `search-models`, `chat-models` | `/usr/lib/omni-search/models`, `/usr/lib/omni-chat/models` |

## Upgrading

```sh
docker build -f ops/Dockerfile -t omni:compose .
docker compose -f ops/docker-compose.yml up -d
```

State survives in the named volumes; the server self-migrates to the new
schema on boot. Plugin `enabled` / `approved` decisions live in the
database, not the image, so they survive upgrades.

## What the plugin page actions do here

- **Enable / Disable** and **Approve / Reject** take effect at the
  register frame: the server registers a disabled plugin dark (resident,
  never routed) and reattaches the live session within a second. Disable
  is enforced by the server, not by stopping the container.
- **Restart / Kill** sends `shutdown`: the plugin process exits non-zero
  and Compose (`restart: unless-stopped`) brings it back.
- **Config saves** persist to the plugin's ini and apply on restart
  (restart-required keys) — same as the appliance.

## The one rule

The `user:` of each plugin service MUST match the uid table at the top of
`ops/Dockerfile` (10000 for `omni-app`, then 10001… in `plugins.d` name
order). The image's `/etc/passwd` maps those uids back to the plugin
users, which is what lets the server's peer-checked bootstrap socket hand
each plugin its key. A wrong uid reads as a foreign user and bootstrap is
refused. `cmd/omni/compose_test.go` guards the roster side of this (every
drop-in has a service, no two services share a user); the uid side is the
table in the Dockerfile — keep them in step by hand.
