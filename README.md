[![License](https://img.shields.io/badge/license-MIT-blue.svg)](https://opensource.org/licenses/MIT) [![Work In Progress](https://img.shields.io/badge/Status-Work%20In%20Progress-yellow)](https://guide.unitvectorylabs.com/bestpractices/status/#work-in-progress) 

# squelchbeat

Captures and transcribes digital radio transmissions (P25, DMR, NXDN) into an RF monitoring console and a chat-inspired talkgroup interface.

## Overview

`squelchbeat` separates hardware-bound SDR capture from durable ingestion, asynchronous audio/speech processing, and web presentation:

- **Durable edge capture** with a local SQLite outbox and WAV store, retained until central acknowledgement and replayed after outages.
- **Collector-agnostic bidirectional gRPC ingestion** for P25 (`trunk-recorder`), DMR/NXDN/YSF (`dsd-fme`), and custom SDR collectors across one or more hosts.
- **Normalized PostgreSQL schema** with system-scoped talkgroups and radio identities, native full-text search, and a transactional job queue (`FOR UPDATE SKIP LOCKED`) with no external message broker.
- **Swappable audio storage** supporting local filesystems and S3-compatible object stores with HTTP Range playback.
- **Independent runtime roles** (`ingest`, `worker`, `web`, `migrate`) shipped in a single Go binary and container image so each layer fails and scales independently.
- **Consistent `UnitVectorY-Labs` UI** built on [`uvy-design`](https://github.com/UnitVectorY-Labs/uvy-design) with an RF Monitoring Console and live Chat-Inspired Talkgroup Interface using SSE and bounded browser state.

## Documentation

Full architecture and technical design documentation lives under [`docs/`](docs/README.md):

- [Architecture](docs/ARCHITECTURE.md) — System overview, component boundaries, single-image/multi-role container model, and failure domains.
- [Database](docs/DATABASE.md) — Normalized PostgreSQL schema, ER diagram, indexing strategy, full-text search, and transactional job queue.
- [Storage](docs/STORAGE.md) — Swappable audio blob storage layer (`local` filesystem and `s3`-compatible object storage), key layout, range playback, and retention.
- [Collector Durability](docs/COLLECTORS.md) — Local buffering, capacity policy, acknowledgements, and restart recovery.
- [Ingestion](docs/INGESTION.md) — Bidirectional gRPC collector contract for P25, DMR, NXDN, and YSF receivers, multi-SDR support, delivery acknowledgements, and idempotency.
- [Processing](docs/PROCESSING.md) — Asynchronous worker pipeline for dead-air cropping, voice conditioning, OpenAI-compatible speech-to-text, and planned LLM story collation.
- [User Interface](docs/UI.md) — Web layer architecture, `uvy-design` adoption contract, RF Monitoring Console, and Chat-Inspired Talkgroup Interface.
- [Deployment](docs/DEPLOYMENT.md) — Binary subcommands, container roles, configuration contract, health probes, and reference deployment topologies.

### Monitor options

Chat keeps the player and channel list mounted during navigation. Monitor groups receiver health, observed coverage, the site directory, recordings and RF activity. Column controls sort and filter the loaded page. The system selector and archive search query the server.

- Set `SQUELCHBEAT_RECORDER_SLOTS` on the web service for deployments where each receiver has the same recording limit. Receiver load estimates five-minute peaks from overlapping completed calls. It excludes unfinished calls and unrecorded grants.
- Mount Trunk Recorder’s plain text logs read-only on the P25 shipper and set `TRUNK_LOG_DIR`, `TRUNK_LOG_ZONE` (IANA name, default UTC) and optionally `TRUNK_LOG_HOURS` (startup lookback, default 24). Set both `SYSTEM_MAP` and `SITE_MAP`. Explicit encrypted refusals add point events even when no audio file exists. Use only with recorders that omit call files for these refusals. Logs contain local wall time, so a repeated daylight-saving hour is ambiguous.
- For an optional FCC directory, download the [ULS private land mobile archive](https://data.fcc.gov/download/pub/uls/complete/l_LMpriv.zip) and run `python3 scripts/fcc_sites.py l_LMpriv.zip > sites.csv`. Mount the CSV read-only and set `SQUELCHBEAT_FCC_SITES` to its container path. Recreate the web service after refreshing the extract. It covers active SY, YE, YF, YP and YW licenses with fixed FB stations in 769–776 or 851–862 MHz. Overlap with configured channels does not establish site identity.
- For optional talkgroup names, descriptions, and sub-system groups in Chat and Monitor views, mount a JSON catalog file read-only on the web service and set `SQUELCHBEAT_TALKGROUPS_FILE` to its container path. Each entry under `systems` accepts `slug` or `slugs` and an ordered list of `groups` (`name` + `talkgroups` matched by `num` or `channel_key`). Recreate the web service after editing the file.
