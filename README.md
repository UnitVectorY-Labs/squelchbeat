[![License](https://img.shields.io/badge/license-MIT-blue.svg)](https://opensource.org/licenses/MIT) [![Work In Progress](https://img.shields.io/badge/Status-Work%20In%20Progress-yellow)](https://guide.unitvectorylabs.com/bestpractices/status/#work-in-progress) 

# squelchbeat

Captures and transcribes digital radio transmissions (P25, DMR, NXDN) into an RF monitoring console and a chat-inspired talkgroup interface.

## Overview

`squelchbeat` separates hardware-bound SDR capture from durable ingestion, asynchronous audio/speech processing, and web presentation:

- **Collector-agnostic HTTP ingestion** for P25 (`trunk-recorder`), DMR/NXDN/YSF (`dsd-fme`), and custom SDR collectors across one or more hosts.
- **Normalized PostgreSQL schema** with system-scoped talkgroups and radio identities, native full-text search, and a transactional job queue (`FOR UPDATE SKIP LOCKED`) with no external message broker.
- **Swappable audio storage** supporting local filesystems and S3-compatible object stores with HTTP Range playback.
- **Independent runtime roles** (`ingest`, `worker`, `web`, `migrate`) shipped in a single Go binary and container image so each layer fails and scales independently.
- **Consistent `UnitVectorY-Labs` UI** built on [`uvy-design`](https://github.com/UnitVectorY-Labs/uvy-design) with an RF Monitoring Console and a Chat-Inspired Talkgroup Interface.

## Documentation

Full architecture and technical design documentation lives under [`docs/`](docs/README.md):

- [Architecture](docs/ARCHITECTURE.md) — System overview, component boundaries, single-image/multi-role container model, and failure domains.
- [Database](docs/DATABASE.md) — Normalized PostgreSQL schema, ER diagram, indexing strategy, full-text search, and transactional job queue.
- [Storage](docs/STORAGE.md) — Swappable audio blob storage layer (`local` filesystem and `s3`-compatible object storage), key layout, range playback, and retention.
- [Ingestion](docs/INGESTION.md) — Collector-agnostic HTTP ingest contract for P25, DMR, NXDN, and YSF receivers, multi-SDR support, spooling, and idempotency.
- [Processing](docs/PROCESSING.md) — Asynchronous worker pipeline for dead-air cropping, voice conditioning, OpenAI-compatible speech-to-text, and planned LLM story collation.
- [User Interface](docs/UI.md) — Web layer architecture, `uvy-design` adoption contract, RF Monitoring Console, and Chat-Inspired Talkgroup Interface.
- [Deployment](docs/DEPLOYMENT.md) — Binary subcommands, container roles, configuration contract, health probes, and reference deployment topologies.
