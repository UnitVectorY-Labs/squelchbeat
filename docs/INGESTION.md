---
layout: default
title: Ingestion
nav_order: 5
permalink: /ingestion
---

# Ingestion

`squelchbeat ingest` provides a single, collector-agnostic HTTP(S) ingestion API for all digital radio protocols (P25, DMR, NXDN, YSF, and conventional analog). Every collector — regardless of SDR hardware or decoder software — pushes structured metadata, raw WAV audio, RF events, and heartbeats through the same contract.

{: .important }
`squelchbeat ingest` never mounts local decoder directories or tails raw `trunk-recorder` log files. Decoupling ingestion onto HTTP allows collectors to run on remote Raspberry Pi nodes or multi-SDR hosts without shared filesystems.

## Collector Architecture

```mermaid
sequenceDiagram
    participant SDR as SDR Collector (P25 / DMR / NXDN)
    participant Spool as Collector Disk Spool
    participant Ingest as squelchbeat ingest
    participant Blob as Blob Store
    participant PG as PostgreSQL

    SDR->>Spool: Save WAV + metadata JSON
    Spool->>Ingest: POST /ingest/v1/calls (Idempotency-Key)
    Ingest->>Blob: Put raw.wav
    Ingest->>PG: Tx: upsert system/tg/unit, insert call + turns + blob + audio_crop job
    Ingest-->>Spool: 201 Created (or 200 OK if duplicate)
    Spool->>Spool: Delete spooled call
```

### Adapting Existing Radio Decoders

1. **P25 (`trunk-recorder`):** A lightweight shipper plugin or sidecar watches `trunk-recorder`'s local output directory and structured status/event stream, translates `call.json` + `srcList`/`freqList` into `POST /ingest/v1/calls`, batches trunking grant/encrypted/out-of-band events to `POST /ingest/v1/events`, and sends periodic heartbeats to `POST /ingest/v1/collectors/heartbeat` (including an explicit `offline` heartbeat on `SIGTERM`).
2. **DMR / NXDN / YSF (`dsd-fme` + Go wideband channelizer):** The receiver ships completed WAVs and parsed channel/slot/color-code/talkgroup/unit metadata to `POST /ingest/v1/calls`, streams non-voice/encrypted/call-start events from `dsd-fme` to `POST /ingest/v1/events`, and sends `online`/`offline` heartbeats to `POST /ingest/v1/collectors/heartbeat`.
3. **Multi-SDR and Multi-Host:** Multiple collectors can monitor different bands, sites, or protocols simultaneously. Each collector identifies itself with a stable `collector_id` (for example, `pisdr:rsp1b-wideband` or `pi-uhf:rtlsdr-0`) and declares its active RF passband (`min_hz`–`max_hz`) and monitored systems.

## Authentication and Security

- `squelchbeat ingest` binds to its own listener port (separate from `squelchbeat web`) so it can remain on an internal/LAN network or behind mTLS/reverse-proxy authentication.
- Collector requests authenticate via `Authorization: Bearer <token>` using configured per-collector or shared ingest tokens (hashed/constant-time compared in memory).
- Request bodies enforce explicit size limits (default `32 MiB` for multipart audio uploads; `1 MiB` for event batches and heartbeats).

## HTTP Endpoints

### 1. Ingest Recorded Call — `POST /ingest/v1/calls`

Accepts `multipart/form-data` with two parts:

- `meta`: JSON object describing the transmission.
- `audio`: Raw 16-bit PCM WAV bytes.

**Example `meta` payload:**

```json
{
  "idempotency_key": "metrosafe:20261224T013012Z:c4812:tg1411",
  "collector_id": "pisdr:rsp1b-wideband",
  "system": {
    "slug": "metrosafe",
    "display_name": "Louisville MetroSafe",
    "protocol": "p25",
    "kind": "trunked"
  },
  "protocol": "p25",
  "external_call_num": 4812,
  "started_at": "2026-12-24T01:30:12.420Z",
  "ended_at": "2026-12-24T01:30:19.110Z",
  "freq_hz": 857487500,
  "freq_error_hz": -120,
  "emergency": false,
  "talkgroup": {
    "num": 1411,
    "alpha_tag": "EMS Disp 1",
    "description": "Metro EMS Dispatch 1",
    "category": "EMS"
  },
  "turns": [
    {
      "turn_idx": 0,
      "radio_id": 10421,
      "unit_alias": "Medic 7",
      "start_ms": 0,
      "end_ms": 3400
    },
    {
      "turn_idx": 1,
      "radio_id": 102,
      "unit_alias": "Dispatch 2",
      "start_ms": 3400,
      "end_ms": 6690
    }
  ]
}
```

**Ingest behavior:**

- **Idempotent:** If `idempotency_key` already exists in `calls`, returns `200 OK` with the existing `call_id` without writing a duplicate blob or enqueueing duplicate work.
- **Uniform turns:** If `turns` is omitted (typical for single-speaker DMR/NXDN calls), `ingest` synthesizes a single `turn_idx = 0` row from top-level `radio_id` / `unit_alias`.
- **Unit alias preservation:** Collector-provided `unit_alias` values (such as amateur callsigns or OTA aliases) are always stored on `units` with `alias_source = 'collector'` or `'ota'` — even when `radio_id > 0` — without overwriting `manual` aliases.
- **Immediate durability, async DSP:** `ingest` writes `raw.wav` to `BlobStore`, commits `calls`, `call_turns`, `audio_blobs`, and a queued `audio_crop` row in `processing_jobs`, correlates any matching `radio_events` row (`call_id`), and returns `201 Created`. It **never** blocks on dead-air cropping or STT.

### 2. Ingest RF Events — `POST /ingest/v1/events`

Accepts a JSON batch of up to 500 control-channel grants, encrypted attempts, out-of-band misses, or DMR/NXDN signal events.

```json
{
  "collector_id": "pisdr:rsp1b-wideband",
  "events": [
    {
      "event_key": "metrosafe:29967270:4813:1420:858962500",
      "system_slug": "metrosafe",
      "protocol": "p25",
      "occurred_at": "2026-12-24T01:30:22.100Z",
      "external_call_num": 4813,
      "talkgroup_num": 1420,
      "radio_id": 10884,
      "freq_hz": 858962500,
      "in_window": true,
      "status": "encrypted",
      "encryption_alg": "0x84",
      "encryption_key_id": "0x0102"
    }
  ]
}
```

**Upsert precedence:** Duplicate `event_key` submissions merge using deterministic status precedence (`encrypted > recorded_clear > in_window_started > out_of_band`) and incrementally update `talkgroups.crypto_class`, `clear_call_count`, and `encrypted_event_count`.

### 3. Collector Heartbeat — `POST /ingest/v1/collectors/heartbeat`

Sent every 5 seconds while running and once with `"status": "offline"` on graceful shutdown.

```json
{
  "collector_id": "pisdr:rsp1b-wideband",
  "name": "Pi 5 Wideband P25",
  "host": "pisdr",
  "device": "SDRplay RSP1B",
  "collector_type": "trunk_recorder",
  "mode": "trunk",
  "center_hz": 855525000,
  "sample_rate_hz": 8640000,
  "min_hz": 851253000,
  "max_hz": 859797000,
  "profile_name": "rsp1b-wideband",
  "status": "online",
  "systems": [
    {
      "slug": "metrosafe",
      "display_name": "Louisville MetroSafe",
      "protocol": "p25",
      "kind": "trunked",
      "sysid": "0x3A1",
      "control_channel_hz": 857487500,
      "channels": [
        { "freq_hz": 857487500, "role": "control" },
        { "freq_hz": 858487500, "role": "voice" }
      ]
    }
  ]
}
```

## Collector-Side Resilience

Collectors are expected to implement a simple **local disk spool** (bounded by disk cap or age) with exponential backoff on network or `5xx` responses:

- Brief `ingest` restarts or PostgreSQL maintenance windows cause zero dropped transmissions.
- `4xx` responses (malformed metadata or invalid WAV) are quarantined locally rather than retried indefinitely.
- Heartbeats are fire-and-forget and never spooled.
