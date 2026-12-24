---
layout: default
title: Architecture
nav_order: 2
permalink: /architecture
---

# Architecture

`squelchbeat` is a multi-role Go application that decouples SDR radio reception from durable ingestion, asynchronous audio/AI processing, and web presentation. Every runtime role can fail, restart, and scale independently while sharing a single PostgreSQL database and a swappable audio blob store.

## System Overview

```mermaid
flowchart LR
    subgraph Edge["SDR Collectors (External, Hardware-Bound)"]
        TR["P25 Collector (trunk-recorder + shipper)"]
        DSD["DMR / NXDN / YSF Collector (dsd-fme + channelizer)"]
        Other["Future SDR Collectors"]
    end

    subgraph Core["squelchbeat Runtime Roles (Single Container Image)"]
        Ingest["squelchbeat ingest"]
        Worker["squelchbeat worker"]
        Web["squelchbeat web"]
    end

    subgraph State["Shared Stateful Services"]
        PG["PostgreSQL (Metadata, FTS, Job Queue)"]
        Blob["Audio Blob Store (Local FS or S3-Compatible)"]
    end

    subgraph AI["External Inference APIs"]
        STT["OpenAI-Compatible STT Server"]
        LLM["Future LLM Story Pipeline (Planned)"]
    end

    Browser["Browser (RF Console & Chat-Inspired UI)"]

    TR -->|"HTTP Push + Spool"| Ingest
    DSD -->|"HTTP Push + Spool"| Ingest
    Other -->|"HTTP Push + Spool"| Ingest

    Ingest -->|"Write Raw WAV"| Blob
    Ingest -->|"Persist Calls, Events, Jobs"| PG

    Worker -->|"Claim Jobs (SKIP LOCKED)"| PG
    Worker -->|"Read Raw / Write Cropped WAV"| Blob
    Worker -->|"Audio Transcriptions"| STT
    Worker -.->|"Future Story Collation"| LLM

    Browser -->|"HTTP / HTMX / Audio Range"| Web
    Web -->|"Read & Search Queries"| PG
    Web -->|"Stream or Presign Audio"| Blob
```

## Runtime Components

`squelchbeat` is divided into **external hardware-bound collectors** and **four internal runtime roles**:

| Component | Ownership | Responsibility | State Dependencies |
|---|---|---|---|
| **SDR Collectors** | External containers / hosts | Tune SDR hardware, demodulate P25/DMR/NXDN/YSF, spool recordings locally, and push calls, events, and heartbeats over HTTP. | USB SDR hardware, local disk spool |
| **`squelchbeat migrate`** | Built-in subcommand | Applies versioned PostgreSQL schema migrations idempotently and exits. | PostgreSQL |
| **`squelchbeat ingest`** | Built-in subcommand | Authenticated HTTP API receiving calls, raw WAVs, RF events, and collector heartbeats. Writes raw audio to blob storage, persists normalized rows, and enqueues processing jobs. | PostgreSQL, Blob Store |
| **`squelchbeat worker`** | Built-in subcommand | Claims background jobs from PostgreSQL (`FOR UPDATE SKIP LOCKED`), runs deterministic dead-air cropping and voice conditioning, invokes OpenAI-compatible STT, and updates transcripts. | PostgreSQL, Blob Store, STT API |
| **`squelchbeat web`** | Built-in subcommand | Serves the `uvy-design` RF Monitoring Console, Chat-Inspired Talkgroup Interface, read/search JSON APIs, and HTTP Range audio playback. | PostgreSQL, Blob Store |

### Why One Binary and One Container Image?

A core packaging decision for `squelchbeat` is **one Go binary and one distroless container image executed with explicit role subcommands** (`ingest`, `worker`, `web`, `migrate`), rather than separate container images per component:

- **Independent deployment and failure domains:** In Docker Compose or Kubernetes, each role runs as its own container with its own command (`["/squelchbeat", "ingest"]`, `["/squelchbeat", "worker"]`, `["/squelchbeat", "web"]`), resource limits, network exposure, and restart policy.
- **Zero schema/contract drift:** `ingest`, `worker`, `web`, and `migrate` share the same Go domain models, SQL queries, and blob-key conventions at the exact same version tag.
- **Simple supply chain and CI:** One Go build, one SBOM/vulnerability scan, and one multi-arch GHCR image (`linux/amd64` and `linux/arm64`).
- **Separate SDR collector containers:** Hardware-bound decoders (`trunk-recorder`, `dsd-fme`, `SoapySDR`, vendor USB drivers) carry heavy C/C++ and USB dependencies and stay completely outside the `squelchbeat` image.

{: .important }
An optional `squelchbeat all` mode may be provided for local development or single-process evaluation, but production deployments should run `ingest`, `worker`, and `web` as separate containers so each layer fails and scales independently.

## Independent Failure Domains

Each boundary is designed so a failure in one layer does not cascade into data loss or total outage:

| Failure Scenario | System Behavior | Recovery |
|---|---|---|
| **Web UI crashes or is redeploying** | `ingest` continues accepting calls and events; `worker` continues cropping and transcribing. | Restart `web`; zero radio data lost. |
| **STT server is offline or slow** | `ingest` remains fast and unaffected; audio cropping still completes; `stt_transcribe` jobs back off and retry in PostgreSQL while calls remain immediately playable in the UI. | Workers drain the backlog automatically when STT returns. |
| **Worker container is stopped or crashing** | `ingest` persists raw audio and enqueues jobs; `web` serves historical data and raw/cropped playback. Leased jobs expire after their lease timeout and are reclaimed. | Restart `worker`; expired leases are retried cleanly. |
| **Ingest or PostgreSQL is briefly unavailable** | Collectors buffer calls and events in their local disk spool and retry with deterministic idempotency keys. | Collectors drain spooled files when `ingest` returns; duplicates are ignored safely. |
| **Single SDR collector loses USB or restarts** | Other collectors on the same or different hosts continue reporting; the offline collector marks itself offline (or ages out after the heartbeat TTL). | Hardware/collector recovers independently without affecting archived data. |

## Why PostgreSQL Job Queues Instead of MQTT or a Broker?

Rather than introducing MQTT, Redis, or RabbitMQ between ingestion and processing, `squelchbeat` uses **PostgreSQL as both the system of record and the durable work queue**:

1. **Transactional enqueueing:** `ingest` writes the call metadata and enqueues the `audio_crop` job in the same PostgreSQL transaction — eliminating dual-write race conditions between a database and an external broker.
2. **Fewer moving parts:** Home-server Docker Compose deployments only need PostgreSQL (plus optional S3/MinIO), keeping operations simple while remaining Kubernetes-ready.
3. **Horizontal worker scaling:** Multiple `worker` replicas safely claim work concurrently via `SELECT ... FOR UPDATE SKIP LOCKED` with explicit lease timestamps and bounded retry policies.
4. **Built-in observability:** Queue depth, active leases, retry counts, and failed dead-letter jobs are directly queryable in SQL and surfaced in the RF Monitoring Console.

## Three-View Product Architecture

`squelchbeat` is designed around three distinct views over the same normalized data model:

1. **RF Monitoring Console (Day One):** Technical visibility into SDR collectors, monitored vs. inactive systems, RF passband coverage, talkgroup directories, radio speaker histories, searchable recordings, and signal-event activity logs.
2. **Chat-Inspired Talkgroup Interface (Day One):** A read-only, Slack-inspired chronological view of talkgroup conversations with inline audio playback, missed-transmission gap markers, and speaker profiles.
3. **AI-Curated Story Feed (Planned Future Extension):** A downstream worker stage that consumes completed transcripts across talkgroups to collate related incidents, filter routine chatter, and surface concise briefings. The database and job pipeline reserve clean extension points for this without coupling day-one ingestion or web delivery to an LLM.

## Design Goals and Non-Goals

### Goals

- Clean separation between radio capture, HTTP ingestion, background DSP/STT processing, and web UI.
- First-class multi-system and multi-SDR support across P25, DMR, NXDN, and YSF without cross-system talkgroup or unit ID collisions.
- Portable deployment across Docker Compose (single-node or split edge/server) and Kubernetes without baking orchestration scripts into the application.
- Zero external frontend build pipeline; consistent `UnitVectorY-Labs` visual design via `uvy-design`.

### Non-Goals

- **No RF demodulation inside `squelchbeat`:** Decoding remains the job of specialized SDR tools (`trunk-recorder`, `dsd-fme`, etc.).
- **No radio transmission or two-way chat:** The interface is strictly passive and read/listen-only.
- **No built-in speech-to-text or LLM inference runtime:** Inference is delegated to external OpenAI-compatible HTTP endpoints.
- **No decryption:** Encrypted transmissions are recorded strictly as metadata/activity events for RF coverage analysis.
