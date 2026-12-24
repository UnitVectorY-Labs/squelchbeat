---
layout: default
title: Database
nav_order: 3
permalink: /database
---

# Database

`squelchbeat` uses **PostgreSQL 16+** as its sole relational data store, full-text search engine, and durable job queue. The schema is normalized around explicit system scoping so identical talkgroup numbers and radio IDs from unrelated networks never collide.

## Entity Relationship Overview

```mermaid
erDiagram
    systems ||--o{ talkgroups : "scopes"
    systems ||--o{ units : "scopes"
    systems ||--o{ calls : "records"
    systems ||--o{ radio_events : "logs"
    systems ||--o{ collector_systems : "monitored_by"

    collectors ||--o{ collector_systems : "reports"
    collectors ||--o{ calls : "ingests"

    talkgroups ||--o{ calls : "contains"
    talkgroups ||--o{ radio_events : "targets"

    calls ||--o{ call_turns : "splits_into"
    calls ||--o{ audio_blobs : "owns"
    calls ||--o{ radio_events : "correlates"

    units ||--o{ call_turns : "speaks_in"
    units ||--o{ radio_events : "initiates"

    calls ||--o{ processing_jobs : "triggers"
    call_turns ||--o{ processing_jobs : "triggers"
```

## Core Tables

All timestamps use `TIMESTAMPTZ` (UTC). Primary keys use `BIGINT GENERATED ALWAYS AS IDENTITY` or `UUID` (UUIDv7 recommended for `calls` and `audio_blobs` to keep storage keys globally unique and time-ordered).

### `systems`

First-class registry of monitored and archived radio systems (replaces hardcoded site maps).

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `slug` | `TEXT` | `UNIQUE NOT NULL` (e.g. `metrosafe`, `oldham`, `ford_ktp`, `lge_dmr`) |
| `display_name` | `TEXT` | `NOT NULL` |
| `protocol` | `TEXT` | `NOT NULL` (`p25`, `dmr`, `nxdn48`, `nxdn96`, `ysf`, `analog`, `mixed`) |
| `system_kind` | `TEXT` | `NOT NULL` (`trunked`, `conventional`) |
| `sysid` | `TEXT` | Optional P25 SysID / WACN / NAC or DMR network ID |
| `control_channel_hz` | `BIGINT` | Last observed active control channel frequency |
| `known_frequencies_hz` | `BIGINT[]` | Known/observed RF frequencies for coverage views |
| `stt_prompt` | `TEXT` | Optional system-level vocabulary biasing prompt for STT |
| `metadata` | `JSONB` | `NOT NULL DEFAULT '{}'` (extensible protocol attributes) |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `updated_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |

### `collectors` and `collector_systems`

Tracks active and historical SDR receiver instances and their instantaneous RF passbands.

**`collectors`**

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `TEXT` | `PRIMARY KEY` (stable collector ID, e.g. `pisdr:rsp1b-wideband`) |
| `name` | `TEXT` | `NOT NULL` |
| `host` | `TEXT` | `NOT NULL` |
| `device` | `TEXT` | `NOT NULL` (e.g. `SDRplay RSP1B`, `RTL-SDR R820T`) |
| `collector_type` | `TEXT` | `NOT NULL` (`trunk_recorder`, `dsd_fme`, `custom`) |
| `mode` | `TEXT` | `NOT NULL` (`trunk`, `multichannel`, `scan`, `direct`) |
| `center_hz` | `BIGINT` | `NOT NULL DEFAULT 0` |
| `sample_rate_hz` | `BIGINT` | `NOT NULL DEFAULT 0` |
| `min_hz` | `BIGINT` | `NOT NULL DEFAULT 0` (usable passband low edge) |
| `max_hz` | `BIGINT` | `NOT NULL DEFAULT 0` (usable passband high edge) |
| `profile_name` | `TEXT` | `NOT NULL DEFAULT ''` |
| `status` | `TEXT` | `NOT NULL DEFAULT 'online'` (`online`, `offline`) |
| `last_heartbeat_at` | `TIMESTAMPTZ` | `NOT NULL` |

**`collector_systems`**

| Column | Type | Constraints / Notes |
|---|---|---|
| `collector_id` | `TEXT` | `REFERENCES collectors(id) ON DELETE CASCADE` |
| `system_id` | `BIGINT` | `REFERENCES systems(id) ON DELETE CASCADE` |
| `channels` | `JSONB` | `NOT NULL DEFAULT '[]'` (configured frequencies/aliases for this collector) |
| `PRIMARY KEY` | — | `(collector_id, system_id)` |

### `talkgroups`

System-scoped talkgroup directory with maintained encryption classification (eliminates repeated full-table classification scans).

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id) ON DELETE CASCADE` |
| `talkgroup_num` | `INTEGER` | `NOT NULL` (`>= 0`, allowing `0` for conventional channels) |
| `alpha_tag` | `TEXT` | `NOT NULL DEFAULT ''` |
| `description` | `TEXT` | `NOT NULL DEFAULT ''` |
| `category` | `TEXT` | `NOT NULL DEFAULT ''` |
| `crypto_class` | `TEXT` | `NOT NULL DEFAULT 'unknown'` (`clear`, `encrypted`, `mixed`, `unknown`) |
| `clear_call_count` | `BIGINT` | `NOT NULL DEFAULT 0` |
| `encrypted_event_count` | `BIGINT` | `NOT NULL DEFAULT 0` |
| `last_call_at` | `TIMESTAMPTZ` | Last clear call timestamp (for fast chat sidebar sorting) |
| `last_chat_at` | `TIMESTAMPTZ` | Last non-dead-air playable call timestamp |
| `stt_prompt` | `TEXT` | Optional talkgroup-specific STT vocabulary override |
| `UNIQUE` | — | `(system_id, talkgroup_num)` |

### `units`

System-scoped radio identities (fixes cross-system unit ID collisions).

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id) ON DELETE CASCADE` |
| `radio_id` | `BIGINT` | `NOT NULL` |
| `alias` | `TEXT` | `NOT NULL DEFAULT ''` (OTA alias, callsign, or operator label) |
| `alias_source` | `TEXT` | `NOT NULL DEFAULT 'auto'` (`manual`, `ota`, `collector`, `auto`) |
| `first_seen_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `last_seen_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `UNIQUE` | — | `(system_id, radio_id)` |

{: .note }
Because `alias_source` tracks provenance, manual or callsign labels are never overwritten by generic collector defaults (such as `"Radio 1234"`).

### `calls`

One row per ingested clear audio transmission.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `UUID` | `PRIMARY KEY` (UUIDv7) |
| `idempotency_key` | `TEXT` | `UNIQUE NOT NULL` (collector-supplied stable key preventing duplicate ingests) |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id)` |
| `talkgroup_id` | `BIGINT` | `NOT NULL REFERENCES talkgroups(id)` |
| `collector_id` | `TEXT` | `REFERENCES collectors(id) ON DELETE SET NULL` |
| `protocol` | `TEXT` | `NOT NULL` (`p25`, `dmr`, `nxdn48`, `nxdn96`, `ysf`, `analog`) |
| `external_call_num` | `BIGINT` | Optional trunker call number (e.g. `trunk-recorder` `call_num`) |
| `started_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `ended_at` | `TIMESTAMPTZ` | Optional end timestamp |
| `freq_hz` | `BIGINT` | `NOT NULL` |
| `freq_error_hz` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `emergency` | `BOOLEAN` | `NOT NULL DEFAULT false` |
| `color_code` | `SMALLINT` | Optional DMR color code / NXDN RAN / YSF DG-ID |
| `timeslot` | `SMALLINT` | Optional TDMA timeslot (`1` or `2`) |
| `raw_duration_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `cropped_duration_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `dead_air_removed_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `speech_segments` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `rms_db` | `REAL` | `NOT NULL DEFAULT -96` |
| `peak_db` | `REAL` | `NOT NULL DEFAULT -96` |
| `is_dead_air` | `BOOLEAN` | `NOT NULL DEFAULT false` |
| `turn_count` | `INTEGER` | `NOT NULL DEFAULT 1` |
| `audio_status` | `TEXT` | `NOT NULL DEFAULT 'pending'` (`pending`, `done`, `dead_air`, `error`) |
| `stt_status` | `TEXT` | `NOT NULL DEFAULT 'pending'` (`pending`, `done`, `skipped_dead_air`, `error`) |
| `stt_model` | `TEXT` | `NOT NULL DEFAULT ''` |
| `stt_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `transcript` | `TEXT` | `NOT NULL DEFAULT ''` (full call transcript or assembled turn summary) |
| `search_tsv` | `TSVECTOR` | `GENERATED ALWAYS AS (...) STORED` (weighted FTS vector) |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |

### `call_turns`

Per-speaker transmission segments within a call. Every call has at least one turn (`turn_idx = 0`), providing a single uniform model for both single-speaker calls (DMR/NXDN/single-turn P25) and multi-speaker P25 calls.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `call_id` | `UUID` | `NOT NULL REFERENCES calls(id) ON DELETE CASCADE` |
| `turn_idx` | `INTEGER` | `NOT NULL` (`0..N`) |
| `unit_id` | `BIGINT` | `REFERENCES units(id)` (nullable when radio ID is unknown) |
| `start_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `end_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `raw_duration_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `cropped_duration_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `rms_db` | `REAL` | `NOT NULL DEFAULT -96` |
| `is_dead_air` | `BOOLEAN` | `NOT NULL DEFAULT false` |
| `stt_status` | `TEXT` | `NOT NULL DEFAULT 'pending'` (`pending`, `done`, `skipped_dead_air`, `error`) |
| `stt_model` | `TEXT` | `NOT NULL DEFAULT ''` |
| `stt_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `transcript` | `TEXT` | `NOT NULL DEFAULT ''` |
| `search_tsv` | `TSVECTOR` | `GENERATED ALWAYS AS (to_tsvector('english', coalesce(transcript, ''))) STORED` |
| `UNIQUE` | — | `(call_id, turn_idx)` |

{: .important }
STT always runs at the **`call_turns`** level (even for single-turn calls where `turn_idx = 0` shares the call's cropped audio blob). `calls.transcript` and `calls.stt_status` are deterministically rolled up from `call_turns`, eliminating the double-pending STT state bug from earlier single-file designs.

### `audio_blobs`

Normalized pointer table decoupling audio objects from call/turn rows and enabling independent retention policies across `raw`, `cropped`, and `turn` variants.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `UUID` | `PRIMARY KEY` |
| `call_id` | `UUID` | `NOT NULL REFERENCES calls(id) ON DELETE CASCADE` |
| `turn_id` | `BIGINT` | `REFERENCES call_turns(id) ON DELETE CASCADE` (nullable for call-level blobs) |
| `variant` | `TEXT` | `NOT NULL` (`raw`, `cropped`, `turn`) |
| `storage_backend` | `TEXT` | `NOT NULL` (`local`, `s3`) |
| `object_key` | `TEXT` | `NOT NULL` |
| `content_type` | `TEXT` | `NOT NULL DEFAULT 'audio/wav'` |
| `size_bytes` | `BIGINT` | `NOT NULL` |
| `sha256` | `BYTEA` | Optional integrity digest |
| `expires_at` | `TIMESTAMPTZ` | Optional retention deadline (e.g. expire `raw` after 14 days) |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `UNIQUE` | — | `(call_id, variant)` where `turn_id IS NULL`; `(turn_id, variant)` where `turn_id IS NOT NULL` |

### `radio_events`

RF control-channel grants, encrypted attempts, out-of-band misses, and DMR/NXDN signal telemetry.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `event_key` | `TEXT` | `UNIQUE NOT NULL` (deterministic deduplication key) |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id)` |
| `talkgroup_id` | `BIGINT` | `NOT NULL REFERENCES talkgroups(id)` |
| `unit_id` | `BIGINT` | `REFERENCES units(id)` (nullable) |
| `call_id` | `UUID` | `REFERENCES calls(id) ON DELETE SET NULL` (linked when a grant results in a recorded call) |
| `collector_id` | `TEXT` | `REFERENCES collectors(id) ON DELETE SET NULL` |
| `protocol` | `TEXT` | `NOT NULL` (`p25`, `dmr`, `nxdn48`, `nxdn96`, `ysf`) |
| `occurred_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `external_call_num` | `BIGINT` | Optional trunker call number |
| `freq_hz` | `BIGINT` | `NOT NULL` |
| `in_window` | `BOOLEAN` | `NOT NULL DEFAULT false` |
| `status` | `TEXT` | `NOT NULL` (`recorded_clear`, `encrypted`, `out_of_band`, `in_window_started`, `missed_clear`, `missed_encrypted`, `missed_unknown`) |
| `encryption_alg` | `TEXT` | `NOT NULL DEFAULT ''` (e.g. `0x84` AES-256 — never overloaded with protocol name) |
| `encryption_key_id` | `TEXT` | `NOT NULL DEFAULT ''` |

### `processing_jobs`

Transactional work queue powering `squelchbeat worker`.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `job_type` | `TEXT` | `NOT NULL` (`audio_crop`, `stt_transcribe`, `blob_gc`, future `llm_digest`) |
| `dedupe_key` | `TEXT` | `UNIQUE` (partial unique index on active states prevents duplicate queuing) |
| `call_id` | `UUID` | `REFERENCES calls(id) ON DELETE CASCADE` |
| `turn_id` | `BIGINT` | `REFERENCES call_turns(id) ON DELETE CASCADE` |
| `priority` | `SMALLINT` | `NOT NULL DEFAULT 100` (higher = newer live traffic prioritized ahead of backfill) |
| `status` | `TEXT` | `NOT NULL DEFAULT 'queued'` (`queued`, `leased`, `done`, `dead`) |
| `attempts` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `max_attempts` | `INTEGER` | `NOT NULL DEFAULT 5` |
| `available_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `lease_owner` | `TEXT` | Worker instance ID holding the lease |
| `lease_expires_at` | `TIMESTAMPTZ` | Lease expiration for automatic crash recovery |
| `last_error` | `TEXT` | `NOT NULL DEFAULT ''` |
| `payload` | `JSONB` | `NOT NULL DEFAULT '{}'` |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `updated_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |

## Indexing & Query Strategy

The index set directly targets the dominant query patterns observed in production:

| Query Pattern | Supporting Index / Technique |
|---|---|
| Recordings list (scoped or unscoped, newest first) | `calls(system_id, started_at DESC, id DESC)` and `calls(started_at DESC, id DESC)` with partial index `WHERE NOT is_dead_air` |
| Talkgroup chat timeline (`chat_only`, chronological) | `calls(talkgroup_id, started_at DESC, id DESC) WHERE NOT is_dead_air` + `radio_events(talkgroup_id, occurred_at DESC) WHERE call_id IS NULL` — merged in SQL via `UNION ALL` + keyset pagination instead of loading full history into RAM |
| Full-text transcript search (`q=...`) | `GIN` index on `calls(search_tsv)` and `call_turns(search_tsv)` using `websearch_to_tsquery('english', $1)` |
| Batch turn loading (eliminating N+1 queries) | `call_turns(call_id, turn_idx)` queried with `WHERE call_id = ANY($1::uuid[])` |
| Speaker directory & speaker history | `call_turns(unit_id, call_id)` and `radio_events(unit_id, occurred_at DESC)` |
| Activity / grant log filtering | `radio_events(system_id, status, occurred_at DESC)` and `radio_events(system_id, talkgroup_id, occurred_at DESC)` |
| Coverage & grant volume histograms | `radio_events(system_id, occurred_at DESC, freq_hz)` + `date_bin()` aggregation in SQL |
| Worker job claiming | Partial index `processing_jobs(job_type, priority DESC, available_at ASC) WHERE status = 'queued'` plus expired-lease index `WHERE status = 'leased'` |

## Improvements Over the Prototype SQLite Schema

| Prototype Limitation | `squelchbeat` PostgreSQL Solution |
|---|---|
| Single serialized SQLite writer (`MaxOpenConns(1)`) | Concurrent PostgreSQL connection pools per role (`ingest`, `worker`, `web`). |
| Unscoped `units` and `classifyTalkgroups()` cross-contaminating IDs across systems | Strict `(system_id, talkgroup_num)` and `(system_id, radio_id)` composite keys with maintained `talkgroups.crypto_class`. |
| In-memory O(N) timeline merge loading all history for a talkgroup | Direct `radio_events.call_id` correlation + SQL `UNION ALL` with cursor/keyset pagination. |
| `%LIKE%` full-table scans across 6 columns | Generated `TSVECTOR` + `GIN` indexes. |
| N+1 `recording_turns` queries per page | Batched `WHERE call_id = ANY($1)` queries. |
| Double-pending STT rows and orphaned external raw WAVs | Uniform `call_turns`-level STT + normalized `audio_blobs` table. |
| Overloading `algid` with protocol names | Separate `protocol` and `encryption_alg` columns. |
| Startup `stt_status = 'running'` reset hack | Lease-based `processing_jobs` with `lease_expires_at` automatic reclamation. |
