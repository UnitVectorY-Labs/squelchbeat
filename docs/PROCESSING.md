---
layout: default
title: Processing
nav_order: 6
permalink: /processing
---

# Processing

`squelchbeat worker` performs audio DSP and external speech-to-text asynchronously. PostgreSQL owns all queued work and results; workers need no persistent local queue. Stopping every worker leaves ingestion and playback available. Restarting workers drains the stored backlog without re-ingesting calls.

```mermaid
flowchart LR
    Ingest["Durable call + audio_crop job"] --> Crop["Raw audio → call and turn DSP"]
    Crop --> STT["Playable turn → stt_transcribe"]
    Crop --> Skip["Dead air → skipped_dead_air"]
    STT --> Done["Publish turn + roll up call"]
    Done -.-> Future["News queue"]
```

## Queue and Lease Protocol

Jobs are `queued`, `leased`, `done`, or `dead`. Claim work in a short transaction; never hold a database transaction open during DSP, object upload, or HTTP inference. Claim only supported job types whose dependencies are available.

```sql
UPDATE processing_jobs
SET status = 'leased', lease_owner = $1, lease_token = $2,
    lease_expires_at = now() + $3::interval,
    attempts = attempts + 1, updated_at = now()
WHERE id = (
    SELECT id FROM processing_jobs
    WHERE job_type = ANY($4::text[])
      AND attempts < max_attempts
      AND ((status = 'queued' AND available_at <= now())
        OR (status = 'leased' AND lease_expires_at <= now()))
    ORDER BY priority DESC, available_at, id
    FOR UPDATE SKIP LOCKED LIMIT 1
)
RETURNING *;
```

- Generate a fresh lease token on **every claim**, including reclamation by the same worker. Default lease is 120 seconds, renewed every 30 seconds while running, including during STT. Renewal requires matching ID/token, `status=leased`, and an unexpired lease. Failed renewal cancels work; a stale worker cannot publish.
- Publication takes locks in the order parent call (when applicable), job, then upload ledger, and verifies the job token and target generation before any result update. All publication, reprocessing, recovery, and GC paths follow this order; acquire the feed-publication lock last. In one transaction, publish blob pointers/results, rollups, downstream jobs, and feed changes, then mark the job done. Reject expired/mismatched tokens and obsolete generations. Blob writes use attempt-specific keys and the [publication ledger](DATABASE.md#blob-publication-ledger), so stale work cannot replace winning output.
- A recovery sweep marks expired leases at `attempts >= max_attempts` dead and updates the target error state. Otherwise expired leases can be reclaimed. Queue-state transitions and result changes must be atomic. Jobs are at-least-once: duplicate external inference can incur cost after an uncertain response, but only the current claim can publish.
- Per-item transient errors retry with jittered backoff (5 seconds to 5 minutes), honoring `Retry-After`; default five attempts. Invalid audio/unsupported input and permanent STT rejection dead-letter immediately with a bounded diagnostic. Admin requeue resets attempts explicitly.
- A missing STT configuration or known provider outage pauses STT claiming without exhausting each queued item. Use a shared PostgreSQL provider gate (`worker_dependencies`: provider ID, pause deadline/reason, probe token/expiry) so replicas allow one recovery probe at a time. Transport failures, `429`, or `5xx` open the gate; return the affected job to queued and restore the claim's attempt increment for this dependency failure. Authentication failures pause until configuration repair. Half-open probes have leases and capped backoff; success resumes normal draining. Individual malformed-response/content failures remain bounded by `max_attempts`.
- Live jobs use priority `100`, historical/re-run jobs `50`. Reserve at least one in ten claims for eligible lower-priority work when both exist; strict priority must not starve backfill. Limit STT concurrency separately from DSP, and bound catch-up request rates to provider capacity.
- A scheduler transaction inserts due `blob_gc` and `reconcile` jobs with active-state dedupe keys. Multiple workers may schedule safely. Job dedupe includes type, target, and generation; uniqueness applies only to queued/leased jobs.

On shutdown, stop claiming, renew active leases while draining for at most 30 seconds, then cancel unfinished work. Release a job only after local execution has stopped; otherwise let its lease expire. A database outage prevents publication, not central queue durability.

## Audio Crop and Conditioning

1. Read and validate the raw PCM WAV. Mix stereo to mono. All turn offsets are half-open raw-sample intervals `[start_ms, end_ms)`; never apply raw offsets to spliced/conditioned audio. Convert offsets consistently to sample boundaries and clamp the final endpoint to the sample count.
2. Produce call-level cropped audio from the raw waveform. For multi-turn calls, independently slice each turn from **raw audio**, then run the same DSP on that slice. Single-turn calls can share the call blob only when the turn covers the entire raw recording; otherwise produce a separate turn blob.
3. Analyze 20 ms frames. Estimate the noise floor from the 5th percentile of RMS; energy threshold is `min(0.020, max(0.008, noiseFloor * 2.2))`. Pad active frames by 360 ms before/460 ms after, then bridge remaining gaps up to 600 ms. Splice regions with 150 ms silence and 5 ms cosine edge fades.
4. Apply a DC-blocking high-pass filter, RMS normalization toward -16 dBFS (gain 0.5–3.0), and soft limiting above ±0.85. Derive filter coefficients from sample rate for a consistent approximately 76 Hz cutoff; do not use a fixed 16 kHz coefficient on every input rate.
5. Dead-air eligibility uses **cropped output duration**, including retained padding and separators: less than 250 ms for a call or 200 ms for a turn, or no active frames. This is an energy gate, not proof of human speech. Measure thresholds with synthetic noise, impulses, quiet speech-like envelopes, and boundaries before release. Retain a `dsp_version` with results for reproducibility.
6. Publish call/turn blobs and metrics atomically with downstream STT jobs. `rms_db`/`peak_db` measure raw input, `cropped_duration_ms` measures output, `dead_air_removed_ms=max(0, raw_duration_ms-cropped_duration_ms)`, and `speech_segments` counts retained regions. A call is playable if any turn is playable; exclude dead turns from chat and STT. If all turns are dead, set call audio status `dead_air`; otherwise `done`. Do not suppress a playable turn solely because the whole-call threshold differed.

DSP failure sets `audio_status=error` and, after retries are exhausted, `stt_status=error`; raw playback stays available. Successful dead-air processing sets `stt_status=skipped_dead_air`. Publish `talkgroups.last_chat_at` using the latest playable turn time with `GREATEST`, so out-of-order processing cannot regress it.

## Speech-to-Text

A `stt_bulk` selection job records a stable target-ID snapshot and queues generations in bounded batches; its checkpoints prevent duplicate increments after retries. `reconcile` handles expired claims, unmatched call/event pairs, and stale RF observations. These maintenance jobs use the same lease/fencing protocol.

STT always operates on playable turns. Send multipart `file`, configured `model`, `response_format=json`, and optional `language`/`prompt` to an OpenAI-compatible `/v1/audio/transcriptions` endpoint. Prompt precedence is talkgroup → system → global; null inherits, an explicit empty string disables prompting. Bound request time (default 60 seconds) and response size (1 MiB); require a JSON object with string `text`.

Strip recognized non-speech markers such as `[BLANK_AUDIO]` and `(silence)` without removing arbitrary bracketed spoken content. Detect prompt echoes using full prompt matches, 4-gram overlap, or distinctive 3-gram overlap of at least 22 characters. Retry once without a prompt and compare the result with the original prompt; persistent echo yields empty text with a recorded diagnostic. This content retry is part of the same leased job.

### Rollup and Reprocessing

Lock the parent call **before updating any turn result**, then lock/check the job and target generation in the order above. Update the turn, recompute the ordered parent transcript and statuses, enqueue feed changes, and complete the job in one transaction. Renewals touch only their job rows. This serializes concurrent turn completions without long-running inference locks.

| Turn states | Parent STT state |
|---|---|
| Any current-generation turn is pending | `pending` (partial text may be shown) |
| No pending turns and any turn is error | `error` (retain successful partial text) |
| All turns skipped | `skipped_dead_air` |
| Otherwise | `done` |

Assemble nonempty transcripts in turn order, adding speaker labels for multi-turn calls; sum current turn `stt_ms`. A parent has a model only when all transcribed turns used that model; mixed models leave it empty and are shown per turn. Record generation/model per turn and DSP version per call/blob.

Admin re-transcription increments the selected turn generations, resets their state to pending, and enqueues jobs transactionally. Call-wide re-transcription does this for all playable turns. DSP reprocessing increments the call audio generation and all dependent turn generations; superseded jobs cannot publish or enqueue STT. Serialize these operations under the same parent lock. Preserve published audio/text until replacements commit, visibly indicating pending/error replacement. Re-cropping requires retained raw audio; return `409 input_expired` if it has been removed. STT re-runs use retained current turn/call audio, never double-condition a cropped recording.

## News

Follow-ups include the current account and up to three distinct earlier summaries (the first and two recent drafts). These provide context for a cumulative update. Only messages in the incoming batch can be cited as new evidence.

News selects meaningful changes for the audience of each radio network, including decisions, milestones and outcomes. Severity reflects consequences for that audience. Routine exchanges are skipped.

Set both `SQUELCHBEAT_NEWS_API_URL` (full OpenAI-compatible chat completions endpoint) and `SQUELCHBEAT_NEWS_MODEL` on every worker to enable News. An optional `SQUELCHBEAT_NEWS_API_KEY` supplies bearer authentication. Set `SQUELCHBEAT_NEWS_REASONING_EFFORT` to send a provider-supported reasoning level, or leave unset to omit it. The endpoint must support strict JSON Schema structured outputs. The provider receives transcript excerpts, channel IDs, times and recent stories. Use a provider authorized for this data. Generated reports are unverified.

New nonempty transcriptions enter a durable queue. One worker checks it every `SQUELCHBEAT_NEWS_INTERVAL_SEC` (default 180 seconds). Empty cycles cost no requests. Up to 48 messages across all channels go into one call with the most recent 24 stories seen within four hours. Larger batches use up to `SQUELCHBEAT_NEWS_CONCURRENCY` parallel calls (default 4), then one combined pass over selected evidence when multiple windows contribute stories. Failed windows leave their messages queued for retry. Check worker logs for repeated news cycle errors.

The News tab shows the latest revision, prior versions, contributing channels and source audio. Explicit resolution closes a story. Two hours without evidence marks it inactive. Audio availability follows recording retention.

Each editorial response assigns a category and an impact level (Low, Moderate, High or Critical). The model reuses topics seen in the last 30 days. The worker admits up to ten rotating topics plus Medical and Other, matching names case-insensitively. Unused topics age out of the prompt while archived articles retain their original labels. Changes to severity or category create revisions. Legacy rows use Unknown severity until classified.

## Verification

Synthetic integration tests must cover worker death/lease expiry, stale worker completion, exhausted crash retries, concurrent turn rollups, dependency outage and recovery, generation changes during inference, and backlog fairness. Verify that database/object-store faults never publish missing audio pointers and that raw retention cannot remove inputs needed by queued or recoverable failed jobs.
