---
layout: default
title: Architecture
nav_order: 2
permalink: /architecture
---

# Architecture

`squelchbeat` is a multi-role Go application that decouples SDR radio reception from durable ingestion, asynchronous audio/AI processing, and web presentation. Central runtime roles share PostgreSQL and an audio blob store; hardware-bound collectors retain their own SQLite outbox and local WAV store. These durable boundaries allow capture and processing to recover independently after outages.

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

    TR -->|"Bidirectional gRPC + Outbox"| Ingest
    DSD -->|"Bidirectional gRPC + Outbox"| Ingest
    Other -->|"Bidirectional gRPC + Outbox"| Ingest

    Ingest -->|"Receipts + Processing Updates"| TR
    Ingest -->|"Receipts + Processing Updates"| DSD
    Ingest -->|"Write Raw WAV"| Blob
    Ingest -->|"Persist Calls, Events, Jobs"| PG

    Worker -->|"Claim Jobs (SKIP LOCKED)"| PG
    Worker -->|"Read Raw / Write Cropped WAV"| Blob
    Worker -->|"Audio Transcriptions"| STT
    Worker -.->|"Future Story Collation"| LLM

    Browser -->|"HTML / Navigation / Audio Range"| Web
    Web -->|"SSE Live Updates"| Browser
    Web -->|"Queries + Durable Feed Tail"| PG
    Web -->|"Stream or Presign Audio"| Blob
```

## Runtime Components

`squelchbeat` is divided into **external hardware-bound collectors** and **four internal runtime roles**:

| Component | Ownership | Responsibility | State Dependencies |
|---|---|---|---|
| **SDR Collectors** | External containers / hosts | Tune SDR hardware, demodulate P25/DMR/NXDN/YSF, persist calls/events in a local SQLite outbox and WAV store, replay them over gRPC, and send current heartbeats. | USB SDR hardware, local SQLite outbox + WAV volume |
| **`squelchbeat migrate`** | Built-in subcommand | Applies versioned PostgreSQL schema migrations idempotently and exits. | PostgreSQL |
| **`squelchbeat ingest`** | Built-in subcommand | Authenticated bidirectional gRPC service receiving calls, raw WAVs, RF events, and collector heartbeats. Writes raw audio to blob storage, persists normalized rows, and enqueues processing jobs. | PostgreSQL, Blob Store |
| **`squelchbeat worker`** | Built-in subcommand | Claims background jobs from PostgreSQL (`FOR UPDATE SKIP LOCKED`), runs deterministic dead-air cropping and voice conditioning, invokes OpenAI-compatible STT, and updates transcripts. | PostgreSQL, Blob Store, STT API |
| **`squelchbeat web`** | Built-in subcommand | Serves the `uvy-design` RF Monitoring Console, Chat-Inspired Talkgroup Interface, live SSE updates, internal UI handlers, and HTTP Range audio playback. | PostgreSQL, Blob Store |

### Why One Binary and One Container Image?

A core packaging decision for `squelchbeat` is **one Go binary and one distroless container image executed with explicit role subcommands** (`ingest`, `worker`, `web`, `migrate`), rather than separate container images per component:

- **Independent deployment and failure domains:** In Docker Compose or Kubernetes, each role runs as its own container with its own command (`["/squelchbeat", "ingest"]`, `["/squelchbeat", "worker"]`, `["/squelchbeat", "web"]`), resource limits, network exposure, and restart policy.
- **Shared versioned contracts:** `ingest`, `worker`, `web`, and `migrate` share the same Go domain models, SQL queries, and blob-key conventions at a common release tag. Migrations must remain compatible with overlapping releases during rolling upgrades; packaging alone does not guarantee compatibility.
- **Simple supply chain and CI:** One Go build, one SBOM/vulnerability scan, and one multi-arch GHCR image (`linux/amd64` and `linux/arm64`).
- **Separate SDR collector containers:** Hardware-bound decoders (`trunk-recorder`, `dsd-fme`, `SoapySDR`, vendor USB drivers) carry heavy C/C++ and USB dependencies and stay completely outside the `squelchbeat` image.

{: .important }
An optional `squelchbeat all` mode may be provided for local development or single-process evaluation, but production deployments should run `ingest`, `worker`, and `web` as separate containers so each layer fails and scales independently.

## Independent Failure Domains

Each boundary is designed so a failure in one layer does not cascade into data loss or total outage:

| Failure Scenario | System Behavior | Recovery |
|---|---|---|
| **Web UI crashes or is redeploying** | `ingest` continues accepting calls and events; `worker` continues cropping and transcribing. | Restart `web`; capture and processing continue independently. |
| **STT server is offline or slow** | `ingest` remains fast and unaffected; audio cropping still completes; a shared dependency gate pauses STT claims without exhausting queued jobs while raw/cropped calls remain playable in the UI. | Workers drain the backlog automatically when STT returns. |
| **Worker container is stopped or crashing** | `ingest` persists raw audio and enqueues jobs; `web` serves historical data and raw/cropped playback. Leased jobs expire after their lease timeout and are reclaimed. | Restart `worker`; expired leases are retried cleanly. |
| **Ingest, PostgreSQL, or central blob storage is unavailable** | Collectors continue local capture into SQLite plus WAV storage within configured disk capacity, retrying stable transmission identities. | Collectors replay until durable central acknowledgement; identical duplicates are accepted without duplicate archival rows. |
| **Single SDR collector loses USB or restarts** | Other collectors on the same or different hosts continue reporting; the offline collector marks itself offline (or ages out after the heartbeat TTL). | Hardware/collector recovers independently without affecting archived data. |

## Durability Boundaries

1. **Captured locally:** The collector durably finalizes WAV/metadata and commits its SQLite outbox. Network delivery never blocks the decoder. Retain payloads until a central acknowledgement is durably recorded locally.
2. **Accepted centrally:** Ingest acknowledges only after audio storage and the PostgreSQL call/event transaction (including jobs) succeed. Lost acknowledgements cause safe replay, not data deletion.
3. **Processed:** Workers publish results under renewable fenced leases. Worker/STT outages accumulate durable work; recovery drains it with bounded concurrency while preserving live-traffic capacity.

Delivery is at-least-once with idempotent publication, not distributed exactly-once execution. Guarantees depend on healthy persistent media and available capacity. Full collector disks, quarantine, and dropped captures are explicit operational states; no unbounded outage guarantee is possible. See [Collector Durability](COLLECTORS.md), [Ingestion](INGESTION.md), and [Processing](PROCESSING.md).

Collectors communicate exclusively over a bidirectional gRPC stream carrying metadata, chunked WAV bytes, durable receipts, and server-to-collector processing updates. SQLite outboxes and a PostgreSQL reverse-delivery mailbox make both directions recoverable across disconnects. See the [stream contract](INGESTION.md).

## Why PostgreSQL Job Queues Instead of MQTT or a Broker?

Rather than introducing MQTT, Redis, or RabbitMQ between ingestion and processing, `squelchbeat` uses **PostgreSQL as both the system of record and the durable work queue**:

1. **Transactional enqueueing:** `ingest` writes the call metadata and enqueues the `audio_crop` job in the same PostgreSQL transaction — eliminating dual-write race conditions between a database and an external broker.
2. **Fewer moving parts:** Home-server Docker Compose deployments only need PostgreSQL (plus optional S3/MinIO), keeping operations simple while remaining Kubernetes-ready.
3. **Horizontal worker scaling:** Multiple `worker` replicas safely claim work concurrently via `SELECT ... FOR UPDATE SKIP LOCKED` with explicit lease timestamps and bounded retry policies.
4. **Built-in observability:** Queue depth, active leases, retry counts, and failed dead-letter jobs are directly queryable in SQL and surfaced in the RF Monitoring Console.

## Component Communication Decisions

| Boundary | Choice | Reason |
|---|---|---|
| Collector ↔ ingest | Bidirectional gRPC with WAV chunks and durable receipts/updates | Remote edge nodes need typed duplex communication, scoped identity, and replay without database access. |
| Worker ↔ PostgreSQL/blob store | Direct SQL and storage interface | Workers are trusted central roles. Job claims, fencing, results, and downstream enqueueing remain atomic without another internal RPC coordinator. |
| Web ↔ PostgreSQL/blob store | Direct read queries, operator transactions, shared feed dispatcher | Keeps UI independent of ingest availability and avoids RPC hops for archive reads. |
| Browser ↔ web | Go-rendered HTML, internal UI requests, SSE push, audio ranges | Lightweight live state and persistent playback; no public REST API or browser gRPC requirement. |
| Worker ↔ external inference | Provider's OpenAI-compatible HTTP contract | Integrates independently deployed STT without hosting inference in this application. |

A gRPC worker service would require moving job ownership, lease renewal, and transactional publication behind a coordinator, making its availability another processing dependency. That is not warranted for the initial trusted central deployment. Revisit only if workers must run outside database/storage trust boundaries; do not add parallel SQL and RPC worker paths preemptively. Separate containers alone do not require RPC between every role.

The UI uses frameworkless browser modules with a bounded in-memory working set. SSE pushes committed changes; one dispatcher per web replica tails the durable feed and fans out to browsers. [UI](UI.md) defines bootstrap, reconnection, cache bounds, and performance checks. No supported public data REST API is in scope.

## Three-View Product Architecture

`squelchbeat` is designed around three distinct views over the same normalized data model:

1. **RF Monitoring Console (Day One):** Technical visibility into SDR collectors, monitored vs. inactive systems, RF passband coverage, talkgroup directories, radio speaker histories, searchable recordings, and signal-event activity logs.
2. **Chat-Inspired Talkgroup Interface (Day One):** A read-only, Slack-inspired chronological view of talkgroup conversations with inline audio playback, missed-transmission gap markers, and speaker profiles.
3. **AI-Curated Story Feed (Planned Future Extension):** A downstream worker stage that consumes completed transcripts across talkgroups to collate related incidents, filter routine chatter, and surface concise briefings. The database and job pipeline reserve clean extension points for this without coupling day-one ingestion or web delivery to an LLM.

## Design Goals and Non-Goals

### Goals

- Clean separation between radio capture, gRPC ingestion, background DSP/STT processing, and web UI.
- First-class multi-system and multi-SDR support across P25, DMR, NXDN, and YSF without cross-system talkgroup or unit ID collisions.
- Portable deployment across Docker Compose (single-node or split edge/server) and Kubernetes without baking orchestration scripts into the application.
- Zero external frontend build pipeline; consistent `UnitVectorY-Labs` visual design via `uvy-design`.

### Non-Goals

- **No RF demodulation inside `squelchbeat`:** Decoding remains the job of specialized SDR tools (`trunk-recorder`, `dsd-fme`, etc.).
- **No radio transmission or two-way chat:** The interface is strictly passive and read/listen-only.
- **No built-in speech-to-text or LLM inference runtime:** Inference is delegated to external OpenAI-compatible HTTP endpoints.
- **No decryption:** Encrypted transmissions are recorded strictly as metadata/activity events for RF coverage analysis.
