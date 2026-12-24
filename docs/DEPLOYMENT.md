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
| `squelchbeat ingest` | Authenticated HTTP ingest API for SDR collectors (`calls`, `events`, `heartbeat`). | Internal / LAN port (default `:8082`) | Stateless; horizontally scalable |
| `squelchbeat worker` | Background DSP (`audio_crop`), STT (`stt_transcribe`), and `blob_gc` processor. | Optional metrics/health port (`:8083`) | Stateless; scale replicas or split by `--jobs` |
| `squelchbeat web` | RF Monitoring Console, Chat-Inspired UI, JSON read APIs, and audio playback. | LAN / reverse-proxy port (default `:8081`) | Stateless; horizontally scalable |
| `squelchbeat all` | Runs `ingest`, `worker`, and `web` in one process (local development / evaluation only). | `:8081` + `:8082` | Single instance |

## Configuration Contract

Configuration is supplied via environment variables (with matching CLI flags) following twelve-factor conventions. No secrets are committed to configuration files.

### Shared Core Settings

| Variable | Required | Default | Description |
|---|---|---|---|
| `SQUELCHBEAT_DATABASE_URL` | Yes | — | PostgreSQL connection URI (`postgres://user:pass@host:5432/squelchbeat?sslmode=require`). |
| `SQUELCHBEAT_STORAGE_BACKEND` | Yes | `local` | Audio blob backend: `local` or `s3`. |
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
| `SQUELCHBEAT_RAW_RETENTION_DAYS` | `worker` (`blob_gc`) | `14` | Days to retain `raw` WAV blobs (`0` = keep indefinitely). |

### Role-Specific Settings

| Variable | Role | Default | Description |
|---|---|---|---|
| `SQUELCHBEAT_INGEST_ADDR` | `ingest` | `:8082` | HTTP listen address for collector ingestion. |
| `SQUELCHBEAT_INGEST_TOKENS` | `ingest` | — | Comma-separated bearer tokens (or path via `SQUELCHBEAT_INGEST_TOKENS_FILE`). |
| `SQUELCHBEAT_INGEST_MAX_BODY_MB` | `ingest` | `32` | Maximum multipart audio upload size. |
| `SQUELCHBEAT_WORKER_JOBS` | `worker` | `audio_crop,stt_transcribe,blob_gc` | Enabled job types for this worker replica. |
| `SQUELCHBEAT_WORKER_CONCURRENCY` | `worker` | `2` | Concurrent jobs per worker process. |
| `SQUELCHBEAT_STT_API_URL` | `worker` | — | OpenAI-compatible `/v1/audio/transcriptions` URL (if unset, STT jobs stay queued). |
| `SQUELCHBEAT_STT_API_KEY` | `worker` | — | Optional bearer token for the STT server. |
| `SQUELCHBEAT_STT_MODEL` | `worker` | — | Model identifier passed in STT requests. |
| `SQUELCHBEAT_STT_PROMPT` | `worker` | — | Optional global vocabulary biasing prompt. |
| `SQUELCHBEAT_STT_TIMEOUT_SEC` | `worker` | `60` | Per-request STT HTTP timeout. |
| `SQUELCHBEAT_WEB_ADDR` | `web` | `:8081` | HTTP listen address for UI and read APIs. |
| `SQUELCHBEAT_WEB_AUDIO_MODE` | `web` | `proxy` | `proxy` (range-stream via `web`) or `presign` (307 redirect for S3). |

## Health Probes and Graceful Shutdown

Every long-running role (`ingest`, `worker`, `web`) exposes standardized endpoints for Docker healthchecks and Kubernetes probes:

- `GET /healthz` — Liveness probe; returns `200 OK` when the process loop is healthy.
- `GET /readyz` — Readiness probe; verifies PostgreSQL connectivity (and `BlobStore` reachability for `ingest`/`web`) before accepting traffic.

On `SIGTERM` / `SIGINT`, each role drains in-flight HTTP requests or finishes the active job lease cleanly before exiting.

## Reference Deployment Topologies

### 1. Single-Host Docker Compose (Home Server / Raspberry Pi 5)

All services run on one host via Docker Compose:

- `postgres` (PostgreSQL 16 with persistent volume)
- `squelchbeat-migrate` (`squelchbeat migrate`, one-shot before dependents)
- `squelchbeat-ingest` (`squelchbeat ingest`, mounted `/data/audio` volume)
- `squelchbeat-worker` (`squelchbeat worker`, mounted `/data/audio` volume, pointing to LAN STT server)
- `squelchbeat-web` (`squelchbeat web`, mounted `/data/audio` volume, exposed on `:8081`)
- External SDR collector container(s) (`trunk-recorder`, `dsd-fme`) pushing to `http://squelchbeat-ingest:8082`

### 2. Split Edge + Server (Pi SDR Nodes + Server/NAS)

```mermaid
flowchart LR
    subgraph Pi1["Edge Node 1 (Pi 5 + RSP1B)"]
        C1["P25 Collector + Local Spool"]
    end

    subgraph Pi2["Edge Node 2 (Pi + RTL-SDR)"]
        C2["DMR / NXDN Collector + Local Spool"]
    end

    subgraph Server["Home Server / Kubernetes Cluster"]
        Ingest["squelchbeat ingest"]
        Worker["squelchbeat worker (1..N)"]
        Web["squelchbeat web (1..N)"]
        PG["PostgreSQL"]
        S3["S3 / MinIO"]
    end

    C1 -->|"HTTPS Push"| Ingest
    C2 -->|"HTTPS Push"| Ingest
    Ingest --> PG
    Ingest --> S3
    Worker --> PG
    Worker --> S3
    Web --> PG
    Web --> S3
```

In this topology, edge Raspberry Pi nodes only run lightweight USB SDR collectors with a local disk spool. The server or Kubernetes cluster runs stateless `ingest`, `worker`, and `web` deployments backed by PostgreSQL and S3-compatible object storage (eliminating shared filesystem mounts across nodes).
