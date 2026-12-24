---
layout: default
title: Home
nav_order: 1
permalink: /
---

# squelchbeat

Captures and transcribes digital radio transmissions (P25, DMR, NXDN) into an RF monitoring console and a chat-inspired talkgroup interface.

{: .note }
This documentation defines the target architecture, data model, component boundaries, and interface contracts for `squelchbeat` prior to implementation.

## Overview

`squelchbeat` separates hardware-bound SDR capture from durable ingestion, asynchronous audio/speech processing, and web presentation:

- **Collector durability** — Each edge collector retains a local SQLite outbox and WAV store until central acknowledgement, allowing replay after outages.
- **Collector-agnostic ingestion** — Accepts audio calls, trunking/signal events, and receiver heartbeats over bidirectional gRPC from independent SDR collectors (`trunk-recorder` for P25, `dsd-fme` for DMR/NXDN/YSF, or custom collectors) running on one or more hosts.
- **Normalized PostgreSQL data model** — Scopes systems, talkgroups, radio units, calls, speaker turns, and RF events cleanly in PostgreSQL with native full-text search and transactional job queuing (`FOR UPDATE SKIP LOCKED`), avoiding external message brokers.
- **Swappable audio storage** — Stores raw, conditioned, and per-turn WAV files behind a storage abstraction supporting both local filesystems and S3-compatible object stores.
- **Independent failure domains** — Runs ingestion, asynchronous processing (dead-air cropping, speech-to-text, and future LLM story collation), and the web UI as separate runtime roles from a single container image.
- **Consistent `UnitVectorY-Labs` interface** — Adopts `uvy-design` for both the RF Monitoring Console and the Chat-Inspired Talkgroup Interface, with Go-rendered HTML, frameworkless browser state, SSE live updates, and persistent audio playback.

## Documentation

- [Architecture](ARCHITECTURE.md) — System overview, component boundaries, single-image/multi-role container model, failure domains, and design non-goals.
- [Database](DATABASE.md) — Normalized PostgreSQL schema, ER diagram, indexing strategy, full-text search, and transactional job queue.
- [Storage](STORAGE.md) — Swappable audio blob storage layer (local filesystem and S3-compatible object storage), key layout, range playback, and retention.
- [Collector Durability](COLLECTORS.md) — Local persistence, delivery acknowledgements, capacity policy, and restart recovery.
- [Ingestion](INGESTION.md) — Bidirectional gRPC collector contract for P25, DMR, NXDN, and YSF receivers, multi-SDR support, durable delivery in both directions, and idempotency.
- [Processing](PROCESSING.md) — Asynchronous worker pipeline for dead-air cropping, voice conditioning, OpenAI-compatible speech-to-text, and planned LLM story collation.
- [User Interface](UI.md) — Web layer architecture, `uvy-design` adoption contract, RF Monitoring Console, and Chat-Inspired Talkgroup Interface.
- [Deployment](DEPLOYMENT.md) — Binary subcommands, container roles, configuration contract, health probes, and reference deployment topologies.
