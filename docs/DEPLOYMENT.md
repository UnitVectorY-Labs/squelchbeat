---
layout: default
title: Deployment
nav_order: 8
permalink: /deployment
---

# Deployment

`squelchbeat` ships as a **single statically linked Go binary** packaged in a minimal distroless container image (`ghcr.io/unitvectory-labs/squelchbeat`, `linux/amd64` and `linux/arm64`). Operators run independent containers from the same image by selecting a subcommand, making the architecture portable across single-host Docker Compose, split Raspberry Pi + home-server setups, and Kubernetes.

{: .note }
This repository intentionally documents the container boundaries and configuration contract rather than hardcoding opinionated orchestration scripts, allowing deployments to mix Docker Compose, systemd, or Kubernetes freely.

## Binary Subcommands (Container Roles)

| Command | Role | Network Exposure | Scaling |
|---|---|---|---|
| `squelchbeat migrate` | Applies pending PostgreSQL schema migrations and exits `0`. | None (outbound to PostgreSQL) | One-shot init container / job |
| `squelchbeat ingest` | Bidirectional gRPC collector service (audio, events, heartbeats, receipts, reverse updates). | Internal / LAN port (default `:8082`) | Stateless; horizontally scalable |
| `squelchbeat worker` | Background DSP (`audio_crop`), STT (`stt_transcribe`), and `blob_gc` processor. | Internal metrics/health port (`:8083`) | Stateless; scale replicas or split by `--jobs` |
| `squelchbeat web` | RF Monitoring Console, Chat-Inspired UI, SSE live updates, internal UI actions, and audio playback. | LAN / reverse-proxy port (default `:8081`) | Stateless; horizontally scalable |
| `squelchbeat all` | Runs `ingest`, `worker`, and `web` in one process (local development / evaluation only). | `:8081` + `:8082` | Single instance |

## Configuration Contract

Configuration is supplied via environment variables (with matching CLI flags) following twelve-factor conventions. No secrets are committed to configuration files.

### Shared Core Settings

| Variable | Required | Default | Description |
|---|---|---|---|
| `SQUELCHBEAT_DATABASE_URL` | Yes | — | PostgreSQL connection URI (`postgres://user:pass@host:5432/squelchbeat?sslmode=require`). |
| `SQUELCHBEAT_STORAGE_BACKEND` | No | `local` | Default backend ID for new writes; all referenced backend IDs must remain readable. |
| `SQUELCHBEAT_LOG_LEVEL` | No | `info` | Structured JSON log level (`debug`, `info`, `warn`, `error`). |

### Storage Settings

| Variable | Applies When | Default | Description |
|---|---|---|---|
| `SQUELCHBEAT_STORAGE_LOCAL_DIR` | `backend=local` | `/data/audio` | Root directory for time-partitioned WAV blobs. |
| `SQUELCHBEAT_S3_ENDPOINT` | `backend=s3` | — | S3-compatible endpoint URL (e.g. MinIO, Garage, R2, AWS). |
| `SQUELCHBEAT_S3_BUCKET` | `backend=s3` | — | Target bucket name. |
| `SQUELCHBEAT_S3_REGION` | `backend=s3` | `us-east-1` | Bucket region. |
| `SQUELCHBEAT_S3_ACCESS_KEY_ID` | `backend=s3` | — | S3 access key (or workload identity / IAM role in cloud/K8s). |
| `SQUELCHBEAT_S3_SECRET_ACCESS_KEY` | `backend=s3` | — | S3 secret key. |
| `SQUELCHBEAT_S3_PATH_STYLE` | `backend=s3` | `false` | Set `true` for MinIO / self-hosted S3 endpoints without virtual-hosted DNS. |
| `SQUELCHBEAT_RAW_RETENTION_DAYS` | `worker` (`blob_gc`) | `14` | Days after successful DSP; dependency pins override expiry (`0` = indefinite). |
| `SQUELCHBEAT_STORAGE_REGISTRY_FILE` | All audio roles | — | Optional mounted JSON map of backend IDs to `{type, local_dir}` or `{type, endpoint, bucket, region, path_style}` plus credential-file references. Registers migration sources; default backend uses settings above. |

### Role-Specific Settings

| Variable | Role | Default | Description |
|---|---|---|---|
| `SQUELCHBEAT_INGEST_ADDR` | `ingest` | `:8082` | gRPC listen address for collector streams. |
| `SQUELCHBEAT_INGEST_TOKENS_FILE` | `ingest` | Required | Mounted JSON credential registry: token SHA-256 digest, collector ID, allowed system slugs. No shared unrestricted token. |
| `SQUELCHBEAT_INGEST_MAX_AUDIO_MB` | `ingest` | `32` | Maximum WAV bytes per call; chunks use a separate 64 KiB limit. |
| `SQUELCHBEAT_WORKER_JOBS` | `worker` | `audio_crop,stt_transcribe,blob_gc,reconcile,stt_bulk` | Enabled job types for this worker replica. |
| `SQUELCHBEAT_WORKER_CONCURRENCY` | `worker` | `2` | Concurrent jobs per worker process. |
| `SQUELCHBEAT_WORKER_STT_CONCURRENCY` | `worker` | `1` | STT subset of total concurrency; reject values above total. |
| `SQUELCHBEAT_WORKER_STT_REQUESTS_PER_MINUTE` | `worker` | `30` | Per-replica catch-up limit; `0` disables rate limiting while concurrency remains bounded. Size replicas to provider quota. |
| `SQUELCHBEAT_WORKER_ADDR` | `worker` | `:8083` | Internal health/metrics listener. |
| `SQUELCHBEAT_STT_LANGUAGE` | `worker` | — | Optional transcription language code. |
| `SQUELCHBEAT_WORKER_LEASE_SEC` | `worker` | `120` | Renewable job lease; renew at most every quarter lease duration. |
| `SQUELCHBEAT_WEB_ADMIN_ENABLED` | `web` | `false` | Enable operator UI actions only with a trusted authenticated proxy identity. |
| `SQUELCHBEAT_WEB_TRUSTED_PROXY_CIDRS` | `web` | — | Proxies permitted to supply authenticated identity/role; reject forged identity headers from other peers. |
| `SQUELCHBEAT_WEB_SESSION_KEY_FILE` | `web` | — | Required for protected UI actions; mounted secret for signed sessions and CSRF protection. |
| `SQUELCHBEAT_STT_API_URL` | `worker` | — | OpenAI-compatible `/v1/audio/transcriptions` URL (if unset, STT jobs stay queued). |
| `SQUELCHBEAT_STT_API_KEY` | `worker` | — | Optional bearer token for the STT server. |
| `SQUELCHBEAT_STT_MODEL` | `worker` | — | Model identifier passed in STT requests. |
| `SQUELCHBEAT_STT_PROMPT` | `worker` | — | Optional global vocabulary biasing prompt. |
| `SQUELCHBEAT_STT_TIMEOUT_SEC` | `worker` | `60` | Per-request STT HTTP timeout. |
| `SQUELCHBEAT_WEB_ADDR` | `web` | `:8081` | HTTP listen address for pages, internal browser interactions, SSE, and audio. |
| `SQUELCHBEAT_WEB_AUDIO_MODE` | `web` | `proxy` | `proxy` (range-stream via `web`) or `presign` (307 redirect for S3). |

### Provisioning

`migrate --registry /run/config/radio-registry.json` applies schema migrations and idempotently provisions configured systems, sites, and collectors in one registry transaction. Re-running does not delete absent archive records or overwrite operator labels. The registry contains `systems` (slug, display name, protocol, kind, sites, conventional channel keys) and `collectors` (ID, name, host, device, type, mode). Ingest validates against these records; heartbeat observation updates do not create networks. Configure any required private-reader authentication at the reverse proxy and prevent direct access around it.

Credential registry files use `[{"token_sha256":"<64 lowercase hex characters>","collector_id":"edge-a:receiver-0","system_slugs":["county-radio"]}]`. Support multiple active credentials for rotation, reject duplicate digests, and reload atomically on `SIGHUP`. Removal revokes subsequent RPCs and closes active streams for that credential. Registry files contain credential digests, never plaintext collector tokens. Mounted collector token files contain one plaintext bearer token with a trailing newline permitted; restrict their filesystem permissions.

## Collector Deployment Contract

Collector images include their decoder, adapter, and outbox sender; these hardware-dependent images are separate from the central Go image. Mount a dedicated persistent local `/var/lib/squelchbeat-collector` containing SQLite, staging metadata/WAVs, and finalized audio. Provision central systems/sites, collector identity, and scoped credentials before capture. Keep credentials in mounted secret files. Configure TLS trust and server name for collector connections; reverse proxies must support bidirectional gRPC without buffering uploads and with suitable stream idle timeouts.

Every adapter must expose equivalent configuration, regardless of decoder packaging:

| Setting | Default / Requirement |
|---|---|
| `COLLECTOR_ID`, `INGEST_TARGET`, `INGEST_TOKEN_FILE` | Required stable identity, gRPC host:port target, and secret file |
| `COLLECTOR_STATE_DIR` | `/var/lib/squelchbeat-collector`; persistent local disk |
| `COLLECTOR_OUTBOX_MAX_BYTES` | Required deployment budget, including staging/quarantine/SQLite overhead |
| `COLLECTOR_MIN_FREE_BYTES` | `1073741824` (1 GiB reserve) |
| `COLLECTOR_OVERFLOW_POLICY` | `stop_capture`; explicit alternative `drop_oldest` reports loss |
| `COLLECTOR_ACKED_RETENTION_HOURS` | `0`; retain pending/quarantined data regardless |
| `COLLECTOR_UPLOAD_CONCURRENCY` | `2`; bounded independently of decoder and event delivery |

Store canonical system/site/channel mapping in decoder adapter configuration. Back up local state consistently and monitor capacity for the intended outage window. See [Collector Durability](COLLECTORS.md).

## Health Probes and Graceful Shutdown

`ingest` exposes standard `grpc.health.v1.Health` on its gRPC listener. Use separate service names for liveness and collector-service readiness; readiness requires PostgreSQL and configured blob backends. The collector service exposes no REST/HTTP data or probe endpoint. `worker` and `web` expose HTTP operational probes:

- `GET /healthz` — Liveness probe; returns `200 OK` when the process loop is healthy.
- `GET /readyz` — Readiness probe; verifies PostgreSQL connectivity (and `BlobStore` reachability for `web`) before accepting traffic.

Use separate least-privilege PostgreSQL credentials for ingest, worker, web, and migrations. Workers have central queue/result and blob permissions; collectors receive neither database nor blob-store credentials. Keep operator UI writes narrower than migration privileges.

Worker readiness requires PostgreSQL and configured blob backends; STT unavailability is a degraded dependency, not a liveness failure. Workers with no STT endpoint do not claim STT jobs. Expose queue age/depth, dead jobs, paused provider gates, lease failures, pinned retention bytes, and integrity errors as operational metrics. Set an explicit worker probe listener (`:8083` by default).

On `SIGTERM` / `SIGINT`, stop accepting new streams/uploads or claiming jobs and drain for at most 30 seconds, renewing active leases until cancellation. Cancel unfinished work and allow lease reclamation as described in [Processing](PROCESSING.md). Collectors persist pending local state and send a best-effort offline heartbeat; shutdown delivery is never required for recovery.

Migrations run once before dependents and take a database advisory lock against concurrent migration commands. Use expand/contract schema changes compatible with the rolling release window; each role rejects an unsupported schema version at startup. Back up PostgreSQL and blob storage as a consistent archive; collector buffering does not replace central backups.

Web proxies must flush SSE and disable buffering/cache on event streams; use HTTP/2 toward browsers and allow 15-second SSE keepalives. Every web replica runs one durable-feed dispatcher/listener and catches up once per second if notifications are missed. Size connection/subscriber limits and monitor fan-out latency, slow-client resets, database query rate, and resident memory. No sticky routing is required: reconnect uses the durable cursor. Internal browser handlers are UI implementation details, not a supported public REST API.

## Reference Deployment Topologies

### 1. Single-Host Docker Compose (Home Server / Raspberry Pi 5)

All services run on one host via Docker Compose:

- `postgres` (PostgreSQL 16 with persistent volume)
- `squelchbeat-migrate` (`squelchbeat migrate`, one-shot before dependents)
- `squelchbeat-ingest` (`squelchbeat ingest`, mounted `/data/audio` volume)
- `squelchbeat-worker` (`squelchbeat worker`, mounted `/data/audio` volume, pointing to LAN STT server)
- `squelchbeat-web` (`squelchbeat web`, mounted `/data/audio` volume, exposed on `:8081`)
- External SDR collector container(s) (`trunk-recorder`, `dsd-fme`) with dedicated local SQLite/WAV volumes connecting to gRPC target `squelchbeat-ingest:8082`

### 2. Split Edge + Server (Pi SDR Nodes + Server/NAS)

```mermaid
flowchart LR
    subgraph Pi1["Edge Node 1 (Pi 5 + RSP1B)"]
        C1["P25 Collector + SQLite/WAV Outbox"]
    end

    subgraph Pi2["Edge Node 2 (Pi + RTL-SDR)"]
        C2["DMR / NXDN Collector + SQLite/WAV Outbox"]
    end

    subgraph Server["Home Server / Kubernetes Cluster"]
        Ingest["squelchbeat ingest"]
        Worker["squelchbeat worker (1..N)"]
        Web["squelchbeat web (1..N)"]
        PG["PostgreSQL"]
        S3["S3 / MinIO"]
    end

    C1 -->|"Bidirectional gRPC"| Ingest
    C2 -->|"Bidirectional gRPC"| Ingest
    Ingest --> PG
    Ingest --> S3
    Worker --> PG
    Worker --> S3
    Web --> PG
    Web --> S3
```

In this topology, edge Raspberry Pi nodes only run lightweight USB SDR collectors with a durable local SQLite outbox and WAV store. The server or Kubernetes cluster runs stateless `ingest`, `worker`, and `web` deployments backed by PostgreSQL and S3-compatible object storage (eliminating shared filesystem mounts across nodes).
