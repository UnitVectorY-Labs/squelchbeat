---
layout: default
title: Processing
nav_order: 6
permalink: /processing
---

# Processing

`squelchbeat worker` runs all CPU-bound audio conditioning and latency-sensitive AI inference asynchronously outside the ingestion and web paths. Workers are stateless, horizontally scalable, and coordinate exclusively through PostgreSQL.

## Pipeline Overview

```mermaid
flowchart LR
    Ingest["squelchbeat ingest"] -->|"Enqueue audio_crop"| Crop["Stage 1: Audio Crop & Conditioning"]
    Crop -->|"Speech Detected (per turn)"| STT["Stage 2: OpenAI-Compatible STT"]
    Crop -->|"Dead Air Only"| Skip["Mark skipped_dead_air"]
    STT -->|"Update turn + roll up call"| Done["Transcript Ready"]
    Done -.->|"Planned Extension"| LLM["Stage 3 (Planned): LLM Story Collation"]
```

## PostgreSQL Job Queue Mechanics

Workers claim pending jobs using PostgreSQL's `FOR UPDATE SKIP LOCKED` with explicit lease timeouts:

```sql
UPDATE processing_jobs
SET status = 'leased',
    lease_owner = $1,
    lease_expires_at = now() + $2::interval,
    attempts = attempts + 1,
    updated_at = now()
WHERE id = (
    SELECT id
    FROM processing_jobs
    WHERE job_type = ANY($3::text[])
      AND (
          (status = 'queued' AND available_at <= now())
          OR (status = 'leased' AND lease_expires_at <= now())
      )
    ORDER BY priority DESC, available_at ASC, id ASC
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING *;
```

### Queue Guarantees

- **Live traffic ahead of backfill:** New live calls are enqueued with higher `priority` (for example, `100`) than bulk re-transcription or historical backfill jobs (`50`), ensuring live talkgroup chats stay responsive during large re-runs.
- **Automatic crash recovery:** If a worker container is killed mid-job, its lease expires (`lease_expires_at`) and another worker reclaims the job automatically — no startup reset hacks required.
- **Role specialization:** Operators can run a single worker handling all job types (`--jobs=audio_crop,stt_transcribe,blob_gc`) or split pools (for example, fast local CPU workers for `audio_crop` and concurrency-limited workers for `stt_transcribe`).
- **Bounded retries and dead-lettering:** Transient failures (network timeouts, HTTP `429`, HTTP `5xx`) re-queue with exponential backoff (`5s`, `15s`, `60s`, `5m`). Jobs exceeding `max_attempts` transition to `status = 'dead'` with `last_error` preserved for inspection and manual requeue from the RF Console.

## Stage 1: Deterministic Audio Conditioning and Dead-Air Cropping (`audio_crop`)

Every ingested call runs through pure-Go 16-bit PCM DSP before speech-to-text:

1. **Decode & Mix:** Reads `raw.wav` from `BlobStore` and mixes multi-channel PCM to mono.
2. **Adaptive Noise-Floor VAD:**
   - Computes 20 ms frame RMS values across the clip.
   - Estimates the adaptive noise floor at the 5th percentile of frame RMS.
   - Sets the speech energy threshold to `clamp(max(0.008 [-42 dBFS], noiseFloor * 2.2), max=0.020)`.
   - Applies morphological padding (`360 ms` pre-pad, `460 ms` post-pad) and bridges short intra-speech pauses (`<= 600 ms`).
3. **Splice & Condition:**
   - Splices retained speech segments with `150 ms` silence and `5 ms` cosine fade-in/fade-out ramps.
   - Applies a 1-pole DC-blocking high-pass filter (`alpha = 0.97`, ~76 Hz at 16 kHz), RMS normalization toward `-16 dBFS` (gain clamped to `0.5x–3.0x`), and `tanh` soft-clipping above `±0.85`.
4. **Per-Turn Slicing:**
   - For single-turn calls (`turn_count = 1`), the conditioned `cropped.wav` serves both the call and `turn_idx = 0`.
   - For multi-turn calls (`turn_count > 1`), each `call_turns` segment (`start_ms..end_ms`) is sliced, conditioned, and stored as `turns/{turn_idx}.wav`.
5. **Dead-Air Cutoff:**
   - Calls with `< 250 ms` of retained speech (or turns with `< 200 ms`) are marked `is_dead_air = true` and `stt_status = 'skipped_dead_air'` so silent carrier key-ups never waste STT capacity or clutter the chat feed.
6. **Enqueue STT:** For every non-dead-air turn, the worker commits `audio_blobs`, updates audio metrics (`rms_db`, `peak_db`, `cropped_duration_ms`, `dead_air_removed_ms`, `speech_segments`), updates `talkgroups.last_chat_at`, and enqueues an `stt_transcribe` job in the same transaction.

## Stage 2: OpenAI-Compatible Speech-to-Text (`stt_transcribe`)

`squelchbeat` delegates transcription to any external **OpenAI-compatible `/v1/audio/transcriptions`** server (such as `whisper.cpp`, `faster-whisper` / Speaches, `llama-swap` serving Qwen3-ASR, or cloud APIs):

- **Request:** `POST` `multipart/form-data` with `file` (conditioned WAV), `model`, `response_format=json`, optional `language`, and optional `prompt` resolved in precedence order: `talkgroups.stt_prompt` → `systems.stt_prompt` → global `SQUELCHBEAT_STT_PROMPT`.
- **Prompt-Echo Guard:** Radio ASR models occasionally echo the biasing prompt on noisy or brief audio. The worker checks for full prompt matches, 4-gram overlap, or distinctive 3-gram overlap (`>= 22 chars`). On detection, it retries once with an empty prompt; if still echoed, it records an empty transcript rather than polluting the feed.
- **Artifact Cleanup:** Strips non-speech bracketed markers (such as `[BLANK_AUDIO]` or `(silence)`).
- **Parent Rollup:** After updating `call_turns.transcript` and `call_turns.stt_status = 'done'`, the worker recalculates the parent `calls.transcript` (joining non-empty turns with speaker tags when `turn_count > 1`), sums `stt_ms`, and marks `calls.stt_status = 'done'` once all turns reach a terminal state.
- **Manual & Bulk Re-transcription:** Operators can requeue individual calls, individual turns, failed jobs, or calls transcribed by an older `stt_model` via the admin API without re-ingesting audio.

## Stage 3: Planned LLM Story Collation (Future Extension)

{: .note }
LLM-curated stories are **not** part of the day-one scope. The architecture reserves clean boundaries so this capability can be added later without refactoring ingestion, storage, or the core UI.

When introduced, story collation will run as an isolated worker job type (`llm_digest`) that:

- Reads completed transcripts across talkgroups within sliding time windows directly from PostgreSQL.
- Filters out routine status checks and collates related multi-talkgroup transmissions into concise incident summaries referencing the underlying `call_id` rows.
- Writes derived story records to dedicated tables (`stories`, `story_calls`) so failures, latency, or disabling the LLM provider never affects radio capture, chat transcripts, or audio playback.
