---
layout: default
title: Database
nav_order: 3
permalink: /database
---

# Database

`squelchbeat` uses **PostgreSQL 16+** for central metadata, full-text search, and the durable processing queue. Collectors use a separate local SQLite outbox solely for delivery durability. The central schema is normalized around explicit system scoping so identical talkgroup numbers and radio IDs from unrelated networks never collide.

## Entity Relationship Overview

```mermaid
erDiagram
    systems ||--o{ sites : "contains"
    sites |o--o{ calls : "receives"
    sites |o--o{ radio_events : "observes"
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

Registry of monitored and archived radio networks. Operators provision identities before authorizing collectors.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `slug` | `TEXT` | `UNIQUE NOT NULL` (e.g. `county_p25`, `metro_transit`, `plant_dmr`, `utility_nxdn`) |
| `display_name` | `TEXT` | `NOT NULL` |
| `protocol` | `TEXT` | `NOT NULL` (`p25`, `dmr`, `nxdn48`, `nxdn96`, `ysf`, `analog`, `mixed`) |
| `system_kind` | `TEXT` | `NOT NULL` (`trunked`, `conventional`) |
| `stt_prompt` | `TEXT` | Optional system-level vocabulary biasing prompt for STT |
| `metadata` | `JSONB` | `NOT NULL DEFAULT '{}'`; separate WACN, SysID, NAC, or network ID attributes |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `updated_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |

## Identity Scoping

A **system** is a radio network/identity namespace; a **site** is a reception location within that network. Sites share the system's talkgroup and unit directory. A **channel key** distinguishes conventional conversations that would otherwise all report TG `0`; configure it per frequency/slot/service as appropriate. Unknown numeric talkgroup `0` is permitted within that channel. Trunked conversations use an empty channel key. Changing receive frequency does not change a trunked talkgroup identity.

### `sites`

`id BIGINT` primary key, `system_id` foreign key, `slug TEXT`, `display_name TEXT`, `control_channel_hz BIGINT` nullable, `known_frequencies_hz BIGINT[]`, and `metadata JSONB`. Require unique `(system_id, slug)` and `(system_id, id)`. Store configured frequency roles in metadata and current channel observations in collector memberships; a heartbeat must not erase the configured inventory.

### `collectors` and `collector_systems`

Tracks active and historical SDR receiver instances and their instantaneous RF passbands.

**`collectors`**

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `TEXT` | `PRIMARY KEY` (stable collector ID, e.g. `edge-a:receiver-0`) |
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
| `status` | `TEXT` | `NOT NULL DEFAULT 'offline'` (`online`, `offline`, `degraded`) |
| `last_heartbeat_at` | `TIMESTAMPTZ` | Nullable until first heartbeat; server receipt time |
| `session_id`, `heartbeat_sequence` | `UUID`, `BIGINT` | Latest accepted heartbeat session/sequence |
| `outbox_metrics` | `JSONB` | Latest backlog, capacity, loss, and quarantine counters |

**`collector_systems`**

| Column | Type | Constraints / Notes |
|---|---|---|
| `collector_id` | `TEXT` | `REFERENCES collectors(id) ON DELETE CASCADE` |
| `system_id` | `BIGINT` | `REFERENCES systems(id) ON DELETE CASCADE` |
| `channels` | `JSONB` | `NOT NULL DEFAULT '[]'`; per-site arrays of current frequencies, roles, and decoder states; repeated system entries in a heartbeat merge by site |
| `PRIMARY KEY` | — | `(collector_id, system_id)` |

### `talkgroups`

System-scoped conversation directory with maintained encryption classification.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id) ON DELETE CASCADE` |
| `talkgroup_num` | `INTEGER` | `NOT NULL CHECK (talkgroup_num >= 0)` |
| `channel_key` | `TEXT` | `NOT NULL DEFAULT ''`; nonempty for conventional conversations |
| `alpha_tag` | `TEXT` | `NOT NULL DEFAULT ''` |
| `description` | `TEXT` | `NOT NULL DEFAULT ''` |
| `category` | `TEXT` | `NOT NULL DEFAULT ''` |
| `crypto_class` | `TEXT` | `NOT NULL DEFAULT 'unknown'` (`clear`, `encrypted`, `mixed`, `unknown`) |
| `clear_call_count` | `BIGINT` | `NOT NULL DEFAULT 0` |
| `encrypted_event_count` | `BIGINT` | `NOT NULL DEFAULT 0` |
| `last_call_at` | `TIMESTAMPTZ` | Last clear call timestamp (for fast chat sidebar sorting) |
| `last_chat_at` | `TIMESTAMPTZ` | Latest playable turn timestamp |
| `stt_prompt` | `TEXT` | Optional talkgroup-specific STT vocabulary override |
| `UNIQUE` | — | `(system_id, channel_key, talkgroup_num)` and `(system_id, id)` |

### `units`

System-scoped numeric radio and callsign identities.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id) ON DELETE CASCADE` |
| `identity_kind` | `TEXT` | `NOT NULL` (`radio_id`, `callsign`) |
| `identity_value` | `TEXT` | `NOT NULL`; canonical positive decimal radio ID or uppercase callsign |
| `alias_observed_at` | `TIMESTAMPTZ` | Timestamp used to order equal-provenance alias updates |
| `alias` | `TEXT` | `NOT NULL DEFAULT ''` (OTA alias, callsign, or operator label) |
| `alias_source` | `TEXT` | `NOT NULL DEFAULT 'auto'` (`manual`, `ota`, `collector`, `auto`) |
| `first_seen_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `last_seen_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `UNIQUE` | — | `(system_id, identity_kind, identity_value)` and `(system_id, id)` |

{: .note }
Alias precedence is `manual > ota > collector > auto`; equal-precedence updates use observation time. Unknown speakers have no unit row; never create a shared radio ID zero. Observed labels remain on individual turns.

### `calls`

One row per ingested clear audio transmission.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `UUID` | `PRIMARY KEY` (UUIDv7) |
| `transmission_id` | `UUID` | `NOT NULL`; collector-assigned identity shared with RF observations |
| `ingest_fingerprint` | `BYTEA` | `NOT NULL`; normalized metadata and raw-audio digest |
| `UNIQUE` | — | `(collector_id, transmission_id)` |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id)` |
| `talkgroup_id` | `BIGINT` | `NOT NULL REFERENCES talkgroups(id)` |
| `collector_id` | `TEXT` | `NOT NULL REFERENCES collectors(id)`; archive identity survives collector retirement |
| `protocol` | `TEXT` | `NOT NULL` (`p25`, `dmr`, `nxdn48`, `nxdn96`, `ysf`, `analog`) |
| `external_call_num` | `BIGINT` | Optional trunker call number (e.g. `trunk-recorder` `call_num`) |
| `site_id` | `BIGINT` | Required for trunked reception; nullable for conventional calls |
| `started_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `ended_at` | `TIMESTAMPTZ` | `NOT NULL CHECK (ended_at > started_at)` |
| `freq_hz` | `BIGINT` | `NOT NULL` |
| `freq_error_hz` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `emergency` | `BOOLEAN` | `NOT NULL DEFAULT false` |
| `color_code`, `ran`, `dg_id` | `SMALLINT` | Separate nullable protocol attributes with ingest range checks |
| `timeslot` | `SMALLINT` | Optional TDMA timeslot (`1` or `2`) |
| `raw_duration_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `cropped_duration_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `dead_air_removed_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `speech_segments` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `rms_db` | `REAL` | `NOT NULL DEFAULT -96` |
| `peak_db` | `REAL` | `NOT NULL DEFAULT -96` |
| `is_dead_air` | `BOOLEAN` | `NOT NULL DEFAULT false` |
| `turn_count` | `INTEGER` | `NOT NULL DEFAULT 1` |
| `processing_generation` | `BIGINT` | `NOT NULL DEFAULT 1`; current requested audio generation |
| `dsp_version` | `TEXT` | Algorithm/configuration identifier for published audio |
| `audio_status` | `TEXT` | `NOT NULL DEFAULT 'pending'` (`pending`, `done`, `dead_air`, `error`) |
| `stt_status` | `TEXT` | `NOT NULL DEFAULT 'pending'` (`pending`, `done`, `skipped_dead_air`, `error`) |
| `stt_model` | `TEXT` | `NOT NULL DEFAULT ''` |
| `stt_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `transcript` | `TEXT` | `NOT NULL DEFAULT ''` (full call transcript or assembled turn summary) |
| `search_tsv` | `TSVECTOR` | `GENERATED ALWAYS AS (to_tsvector('english', coalesce(transcript, ''))) STORED` |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |

### `call_turns`

Per-speaker transmission segments within a call. Every call has at least one turn (`turn_idx = 0`), providing a single uniform model for both single-speaker calls (DMR/NXDN/single-turn P25) and multi-speaker P25 calls.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `call_id` | `UUID` | `NOT NULL REFERENCES calls(id) ON DELETE CASCADE` |
| `system_id`, `talkgroup_id` | `BIGINT` | `NOT NULL`; constrained to match parent call |
| `turn_idx` | `INTEGER` | `NOT NULL` (`0..N`) |
| `observed_alias`, `alias_source` | `TEXT` | Label/provenance supplied with this turn; empty when absent |
| `processing_generation` | `BIGINT` | `NOT NULL DEFAULT 1`; incremented when replacing DSP/STT results |
| `turn_started_at` | `TIMESTAMPTZ` | `NOT NULL`; call start plus raw start offset, used for indexed timeline order |
| `unit_id` | `BIGINT` | `REFERENCES units(id)` (nullable when identity is unknown) |
| `start_ms` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `end_ms` | `INTEGER` | `NOT NULL`; validated against the raw WAV |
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
STT always runs at the **`call_turns`** level (even for single-turn calls where `turn_idx = 0` shares the call's cropped audio blob). `calls.transcript` and `calls.stt_status` are deterministically rolled up from `call_turns`, using the state and concurrency rules in [Processing](PROCESSING.md).

### `audio_blobs`

Normalized pointer table decoupling audio objects from call/turn rows and enabling independent retention policies across `raw`, `cropped`, and `turn` variants.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `UUID` | `PRIMARY KEY` |
| `call_id` | `UUID` | `NOT NULL REFERENCES calls(id) ON DELETE CASCADE` |
| `turn_id` | `BIGINT` | `REFERENCES call_turns(id) ON DELETE CASCADE` (nullable for call-level blobs) |
| `variant` | `TEXT` | `NOT NULL` (`raw`, `cropped`, `turn`) |
| `storage_backend` | `TEXT` | `NOT NULL`; configured backend ID (`local`, `s3`, or named migration source) |
| `generation` | `BIGINT` | `NOT NULL`; immutable processing version |
| `dsp_version` | `TEXT` | DSP implementation/configuration used, empty for raw input |
| `is_current` | `BOOLEAN` | `NOT NULL DEFAULT true`; only current versions are selected by convenience routes |
| `object_key` | `TEXT` | `NOT NULL` |
| `content_type` | `TEXT` | `NOT NULL DEFAULT 'audio/wav'` |
| `size_bytes` | `BIGINT` | `NOT NULL` |
| `sha256` | `BYTEA` | `NOT NULL`; integrity digest |
| `expires_at` | `TIMESTAMPTZ` | Optional retention deadline (e.g. expire `raw` after 14 days) |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `UNIQUE` | — | Partial unique indexes on current `(call_id, variant)` for call blobs and `(turn_id, variant)` for turn blobs; unique `(storage_backend, object_key)` |

### `radio_events`

RF control-channel grants, encrypted attempts, out-of-band misses, and DMR/NXDN signal telemetry.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `transmission_id` | `UUID` | `NOT NULL`; shared call/event identity |
| `revision` | `BIGINT` | `NOT NULL CHECK (revision > 0)` |
| `snapshot_fingerprint` | `BYTEA` | `NOT NULL`; normalized cumulative snapshot digest |
| `UNIQUE` | — | `(collector_id, transmission_id)` |
| `site_id` | `BIGINT` | System-scoped reception site, nullable for conventional events |
| `system_id` | `BIGINT` | `NOT NULL REFERENCES systems(id)` |
| `talkgroup_id` | `BIGINT` | `NOT NULL REFERENCES talkgroups(id)` |
| `unit_id` | `BIGINT` | `REFERENCES units(id)` (nullable) |
| `call_id` | `UUID` | `REFERENCES calls(id) ON DELETE SET NULL` (linked when a grant results in a recorded call) |
| `collector_id` | `TEXT` | `NOT NULL REFERENCES collectors(id)`; archive identity survives collector retirement |
| `protocol` | `TEXT` | `NOT NULL` (`p25`, `dmr`, `nxdn48`, `nxdn96`, `ysf`, `analog`) |
| `occurred_at` | `TIMESTAMPTZ` | `NOT NULL` |
| `external_call_num` | `BIGINT` | Optional trunker call number |
| `freq_hz` | `BIGINT` | `NOT NULL` |
| `in_window` | `BOOLEAN` | `NOT NULL DEFAULT false` |
| `clear_observed`, `encrypted_observed`, `recording_expected` | `BOOLEAN` | `NOT NULL`; cumulative evidence |
| `capture_state` | `TEXT` | `NOT NULL` (`observing`, `complete`, `unavailable`) |
| `ended_at`, `updated_at` | `TIMESTAMPTZ` | RF end (nullable while observing) and latest accepted update receipt |
| `color_code`, `ran`, `dg_id`, `timeslot` | `SMALLINT` | Optional validated protocol attributes |
| `encryption_alg` | `TEXT` | `NOT NULL DEFAULT ''` (e.g. `0x84` AES-256 — never overloaded with protocol name) |
| `encryption_key_id` | `TEXT` | `NOT NULL DEFAULT ''` |

### `processing_jobs`

Transactional work queue powering `squelchbeat worker`.

| Column | Type | Constraints / Notes |
|---|---|---|
| `id` | `BIGINT` | `PRIMARY KEY GENERATED ALWAYS AS IDENTITY` |
| `job_type` | `TEXT` | `NOT NULL` (`audio_crop`, `stt_transcribe`, `blob_gc`, `reconcile`, `stt_bulk`, future `llm_digest`) |
| `dedupe_key` | `TEXT` | `NOT NULL`; partial unique index only `WHERE status IN ('queued', 'leased')` |
| `call_id` | `UUID` | `REFERENCES calls(id) ON DELETE CASCADE` |
| `turn_id` | `BIGINT` | `REFERENCES call_turns(id) ON DELETE CASCADE` |
| `priority` | `SMALLINT` | `NOT NULL DEFAULT 100` (higher = newer live traffic prioritized ahead of backfill) |
| `status` | `TEXT` | `NOT NULL DEFAULT 'queued'` (`queued`, `leased`, `done`, `dead`) |
| `abandoned_at` | `TIMESTAMPTZ` | Nullable; explicit operator abandonment of a dead job releases input pins |
| `attempts` | `INTEGER` | `NOT NULL DEFAULT 0` |
| `max_attempts` | `INTEGER` | `NOT NULL DEFAULT 5` |
| `available_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `lease_owner` | `TEXT` | Worker instance ID holding the lease |
| `lease_token` | `UUID` | Fresh token on every claim; fences stale completion/renewal |
| `generation` | `BIGINT` | Requested processing generation; stale generations cannot publish |
| `lease_expires_at` | `TIMESTAMPTZ` | Lease expiration for automatic crash recovery |
| `last_error` | `TEXT` | `NOT NULL DEFAULT ''` |
| `payload` | `JSONB` | `NOT NULL DEFAULT '{}'` |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |
| `updated_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT now()` |

## Indexing & Query Strategy

Indexes support the product read paths; validate query plans and capacity with synthetic workloads before release:

| Query Pattern | Supporting Index / Technique |
|---|---|
| Recordings list (scoped or unscoped, newest first) | `calls(system_id, started_at DESC, id DESC)` and `calls(started_at DESC, id DESC)` with partial index `WHERE NOT is_dead_air` |
| Talkgroup chat timeline (`chat_only`, chronological) | `call_turns(talkgroup_id, turn_started_at, id) WHERE NOT is_dead_air` + `radio_events(talkgroup_id, occurred_at, id) WHERE call_id IS NULL`; SQL `UNION ALL` with typed keyset cursor |
| Full-text transcript search (`q=...`) | `GIN` index on `calls(search_tsv)` and `call_turns(search_tsv)` using `websearch_to_tsquery('english', $1)` |
| Batch turn loading | `call_turns(call_id, turn_idx)` queried with `WHERE call_id = ANY($1::uuid[])` |
| Speaker directory & speaker history | `call_turns(unit_id, call_id)` and `radio_events(unit_id, occurred_at DESC)` |
| Activity / grant log filtering | `radio_events(system_id, capture_state, occurred_at DESC)` and `radio_events(system_id, talkgroup_id, occurred_at DESC)` |
| Coverage & grant volume histograms | `radio_events(system_id, occurred_at DESC, freq_hz)` + `date_bin()` aggregation in SQL |
| Worker job claiming | Partial index `processing_jobs(job_type, priority DESC, available_at ASC) WHERE status = 'queued'` plus expired-lease index `WHERE status = 'leased'` |

## Integrity and Derived State

Foreign keys must enforce same-system relationships, not just existence: use composite keys for calls/events to talkgroups, units, and sites. Turns carry `system_id` and `talkgroup_id` copied from their parent with a composite foreign key to the call; this supports indexed per-turn timelines without permitting scope drift. Enforce blob turn/call ownership and job turn/call ownership with composite foreign keys. Add positive duration/size checks, nonnegative counters, allowed enums, and interval checks in migrations. Cross-row interval ordering is validated transactionally by ingestion.

RF display statuses are derived from evidence and correlation using [Ingestion](INGESTION.md#correlation-and-missed-transmissions), not a destructive status precedence. Counters/classification update transactionally on evidence changes; exact replay is a no-op. `last_call_at` and `last_chat_at` advance with `GREATEST` so backfill cannot move them backwards. Administrative deletion or reprocessing recomputes affected aggregates.

Call ingest identities and fingerprints are retained as tombstones if metadata is purged, so later replay cannot recreate deleted calls. Apply the same rule to purged event identities/revisions. Collector records are retired rather than deleted while archive identities depend on them.

### Blob Publication Ledger

`blob_uploads` records an attempt UUID, backend ID, object key, expected digest/size (filled before publication when initially unknown), owner token, lease expiry, and state (`writing`, `published`, `abandoned`, `deleting`) before a write starts. Publication links its resulting `audio_blobs.id` in the same transaction that publishes processing/call state. GC locks the ledger row and claims only expired, unreferenced attempts; publishers must hold a valid write lease. This ledger makes crash orphans discoverable without bucket listing and fences cleanup against late publishers. Keep deletion tombstones until physical deletion succeeds. Never cascade away the only object locator before scheduling deletion.

### Dependency and Administration Records

`worker_dependencies` holds provider ID, pause deadline/reason, and recovery-probe token/expiry for the shared STT dependency gate. `operator_actions` holds action nonce, authenticated actor, normalized request fingerprint, committed result/job IDs, and expiry. Jobs with `abandoned_at` cannot be reclaimed; explicit requeue clears it and verifies required inputs still exist. Operational audit rows record admin actions independently of job retention.

### Durable Update Feed

A small `feed_changes` table contains `id BIGINT` primary key, optional system/talkgroup/call/collector IDs, stable entity type/identity, operation (`upsert`, `remove`, `refresh`), and creation time. Allocate IDs while holding a transaction-scoped advisory lock shared by all feed publishers, then hold that lock through commit, so committed cursors cannot skip a late commit with a lower ID. Insert changes in the same transaction as call/turn, transcript, event-correlation, collector status, or operator-visible job changes. Store entity IDs/scope and operation, not duplicate complete audio/transcript archives. The shared web dispatcher tails this commit-ordered cursor for SSE delivery independently of RF chronology; retained-history expiry requires clients to re-bootstrap their visible timeline. Index `(talkgroup_id, id)` and bound feed retention to seven days.

### Collector Connections and Reverse Delivery

`collector_connections` stores collector ID (primary key), active connection UUID/token, session UUID, and renewable expiry. A new authenticated connection atomically supersedes the old token; every ingest transaction checks its token so a displaced stream cannot publish. Renew every 10 seconds with a 30-second lease; failure cancels the stream. Process loss leaves only a bounded stale connection, never a lost outbox.

`collector_updates` stores collector ID, update sequence, transmission/call IDs, and immutable protobuf result payload/parts. Allocate each collector's sequence under a locked collector counter row in the same transaction as the result; locks are held through commit. Scope reverse updates strictly to the originating collector. Retain an acknowledged cursor per collector; acknowledgement cannot exceed the highest contiguous sequence sent on that connection. Garbage-collect acknowledged payloads, retaining the cursor/counter. Unacknowledged updates remain durable while the collector is offline; central archive deletion must retain their payloads. Use outbox metrics/alerts for growing reverse backlog and explicit operator abandonment on collector retirement.
