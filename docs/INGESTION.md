---
layout: default
title: Ingestion
nav_order: 5
permalink: /ingestion
---

# Ingestion

Collector/server communication uses **gRPC exclusively**, with Protocol Buffers over TLS. A collector opens a bidirectional stream: it sends RF observations, heartbeats, and WAV chunks, while the server sends durable acceptance receipts, processing results, and receiver-status requests on the same stream. There is no REST ingestion API, JSON gateway, or separate audio upload endpoint.

The collector's [SQLite outbox and local WAV store](COLLECTORS.md) remain authoritative until durable server acknowledgement. A successful gRPC `Send` or HTTP/2 flow-control acknowledgement does not mean data is stored; only the application receipt permits local cleanup. See [gRPC flow control](https://grpc.io/docs/guides/flow-control/).

## Service and Session

The versioned service contract is:

```protobuf
service CollectorService {
  rpc Connect(stream CollectorFrame) returns (stream ServerFrame);
}
```

The protobuf package is `squelchbeat.collector.v1`. `CollectorFrame` and `ServerFrame` each contain a `oneof` body with the messages below. All frames carry a `request_id` UUID for tracing/reply correlation; it is not a transmission identity. Freeze field numbers when implementing the schema, reserve removed numbers/names, and evolve v1 additively. Reject unknown required capabilities during the handshake; use a new package for incompatible contracts. Enum zero values are `UNSPECIFIED` and rejected for required fields.

| Direction | Messages |
|---|---|
| Collector → server | `Hello`, `Heartbeat`, `BeginCall`, `AudioChunk`, `EndCall`, `EventBatch`, `UpdateAck` |
| Server → collector | `Welcome`, `UploadReady`, `CallReceipt`, `EventReceipt`, `HeartbeatReceipt`, `Rejection`, `CallUpdate`, `RequestHeartbeat` |

1. Authenticate the RPC using `authorization: Bearer <token>` gRPC metadata. Credentials map to one collector ID and allowed systems. Missing/invalid credentials close with `UNAUTHENTICATED`; scope mismatch closes with `PERMISSION_DENIED`. Compare stored token digests in constant time and never log credentials or audio bodies. TLS is required; a trusted internal connection from a TLS-terminating gRPC proxy may use plaintext HTTP/2. mTLS can additionally identify the peer.
2. The first frame must be `Hello {collector_id, session_id, last_update_sequence}`. Session is a monotonically generated UUIDv7 persisted locally per process start; resumed connections reuse it. `last_update_sequence` is the highest contiguous server update durably applied locally (zero initially). Require provisioned collector identity; central calls/events may precede the first heartbeat.
3. Server returns `Welcome {connection_id, max_frame_bytes, max_audio_bytes, max_concurrent_uploads, heartbeat_interval_ms}`. No upload starts before Welcome. Only one active connection per collector is allowed: a database connection lease/token fences an older stream (reject Hello sessions older than the latest accepted session before superseding anything) when reconnecting to another ingest replica. Superseded streams close with `ABORTED`; each ingest transaction validates the current connection token.
4. Run receive and send loops independently with bounded queues. Multiplex audio, RF events, heartbeats, and reverse updates; reserve send capacity for acknowledgements and heartbeats. A blocked network stream must not block decoding or local persistence. gRPC backpressure bounds memory, not disk backlog.
5. Keep the stream open while healthy; reconnect with jittered exponential backoff from 1 second to 5 minutes, honoring server retry delay. Replay unacknowledged work with its original identities. Coordinate [keepalive](https://grpc.io/docs/guides/keepalive/) with proxies/server (default 60-second interval, 20-second timeout); it detects connection failure, not receiver health. No client-initiated inbound listener or port forwarding is needed.

The ingest process uses standard `grpc.health.v1.Health` on the same listener for serving/readiness status. Internal browser interactions, operational metrics, and external STT have separate interfaces; they are not collector transports.

## Shared Types and Limits

Timestamps are protobuf `google.protobuf.Timestamp` instants (UTC). Frequencies, counts, and raw-WAV offsets use integer Hz/milliseconds. IDs use UUID strings unless specified otherwise. Optional numeric fields use protobuf presence, so zero can differ from unknown. Required strings must be nonempty; validate lengths before persistence.

| Type / Field | Contract |
|---|---|
| Slug / channel key | 1–64 lowercase letters, digits, `_` or `-`, starting with a letter/digit |
| Collector ID | 1–128 printable ASCII characters without whitespace, e.g. `edge-a:receiver-0` |
| Protocol | `p25`, `dmr`, `nxdn48`, `nxdn96`, `ysf`, `analog`; adapters resolve ambiguous decoder names |
| Speaker | `{kind, value, alias?, alias_source?}`; kind `radio_id` or `callsign`. Numeric identity is a canonical positive decimal string within signed BIGINT; callsign is trimmed uppercase ASCII, 1–64 letters/digits/`/`/`-`. Omitted speaker means unknown, never numeric ID zero. |
| Alias | Optional nonempty UTF-8 label up to 1,024 bytes, with `alias_source=ota|collector`. Ingest cannot claim manual provenance. |
| Code/slot | Optional protocol-specific integers: DMR `color_code=0..15`, NXDN `ran=0..63`, YSF `dg_id=0..127`, DMR/P25 `timeslot=1..2`. Reject incompatible fields. |
| Frame limits | Default maximum decoded protobuf frame 1 MiB, audio data per chunk 64 KiB, call metadata 256 KiB, and total WAV per call 32 MiB. Enforce limits while receiving. Maximum two active uploads per collector. |

Alias precedence is `manual > ota > collector > auto`; equal-precedence updates use observation time, not arrival order. For calls this is call start plus raw turn offset; for events it is occurrence time. Preserve observed label/provenance on each turn even when the directory label remains unchanged.

## Completed Audio Calls

Upload each completed recording as `BeginCall → UploadReady → AudioChunk* → EndCall → CallReceipt`. The WAV travels as protobuf `bytes` chunks **on the same bidirectional stream**; no base64 or object-store credentials are needed.

### `BeginCall`

Required: `transmission_id`, `audio_size_bytes`, `audio_sha256` (32 raw bytes), and `meta` containing the fields below. The stream's authenticated identity supplies `collector_id`. Generate a transmission UUID once at first decoder observation, persist it, and reuse it across call/event paths and retries. Decoder call numbers and time buckets are never identities.

| Metadata | Requirement / Semantics |
|---|---|
| `system_slug`, `protocol` | Required. System must be provisioned and allowed for the credential. Protocol must match the configured system unless it is `mixed`. |
| `site_slug` | Required for trunked systems, optional for conventional systems; must belong to the system. |
| `started_at`, `ended_at` | Required, end after start. RF wall times may include gaps absent from the WAV. Historical timestamps are accepted for replay. |
| `freq_hz` | Required positive integer; initial receive frequency. |
| `talkgroup_num` | Required nonnegative integer, including zero for unknown/conventional talkgroups. Optional `alpha_tag`, `description`, `category` (each <= 1,024 bytes) fill empty directory fields only. |
| `channel_key` | Required for conventional systems, omitted for trunked systems; stable configured conversation identity, including slot/subchannel where needed. See [identity scoping](DATABASE.md#identity-scoping). |
| `speaker` | Optional single-turn speaker, only when turns are omitted. |
| `turns` | Optional list of 1–1,024 ordered `{turn_idx, speaker?, start_ms, end_ms}` entries. Indices are contiguous from zero. Intervals are `[start_ms, end_ms)` in **raw WAV** time: `0 <= start_ms < end_ms <= sample duration`; no overlaps, gaps allowed. Omission synthesizes one full-WAV turn. |
| Other fields | Optional `external_call_num`, `freq_error_hz` (default zero), `emergency` (default false), and code/slot fields above. |

The server returns `UploadReady {transmission_id, upload_id}` after accepting metadata and reserving an attempt-specific blob key. An upload ID belongs to that connection only. `AudioChunk {upload_id, offset_bytes, data}` must contain nonempty data at the exact next offset starting at zero. Chunks for different uploads may interleave; chunks within one upload are contiguous. `EndCall {upload_id}` declares completion; received bytes and computed SHA-256 must match BeginCall. An upload has a five-minute total deadline from UploadReady; expiry rejects that upload without killing other work. Restart an interrupted/rejected attempt from BeginCall, never from a prior byte offset.

Audio must be a complete RIFF/WAVE with signed 16-bit little-endian PCM, one or two channels, at 8,000, 16,000, 24,000, or 48,000 Hz. Reject malformed/truncated headers, inconsistent data sizes, empty sample data, and durations over 10 minutes. Byte and duration limits both apply. Adapters split longer recordings at decoder boundaries. Validate WAV/turn bounds before durable acceptance; DSP and STT remain asynchronous.

### Acceptance and Idempotency

Unique `(collector_id, transmission_id)` and a fingerprint over normalized metadata plus WAV SHA-256 prevent duplicate archival calls. Compute fingerprints from defined protobuf fields with defaults expanded and canonical identities; exclude request IDs, wire field order, and unknown protobuf fields. Persist the original metadata/digest in the local outbox rather than rebuilding it for retries.

Blob publication and one PostgreSQL transaction commit the call, turns, blob pointer, correlation, counters, and `audio_crop` job. Concurrent losers compare with the winning fingerprint: identical calls receive a duplicate receipt; changed payloads receive `ALREADY_EXISTS/idempotency_conflict`. Do not delete audio on uncertain database commit; reconcile through the [publication ledger](STORAGE.md#write-atomicity-and-orphan-prevention).

`CallReceipt {transmission_id, call_id, duplicate, purged, audio_status, stt_status}` is the **only** durable call acknowledgement. Receipt statuses are `pending|done|dead_air|error` for audio and `pending|done|skipped_dead_air|error` for STT. Duplicate receipts report current state. A known matching duplicate may receive CallReceipt directly after BeginCall, avoiding another upload; a digest mismatch rejects immediately. Purged identities retain their fingerprint and call ID; identical replay returns `purged=true` with statuses omitted, never recreating deleted work. Audio expiry does not release ingest identities.

## RF Observations

`EventBatch {batch_id, events}` contains 1–500 cumulative transmission snapshots and fits one frame. `batch_id` is a collector-generated request UUID retained for that pending batch; snapshot identities/revisions, not batch membership, provide deduplication. Each transmission occurs at most once in a batch. The batch commits atomically; any validation/conflict error rejects the entire batch with an indexed field path.

Each snapshot requires `transmission_id`, positive `revision`, `system_slug`, `protocol`, nonnegative `talkgroup_num`, `occurred_at`, positive `freq_hz`, `in_window`, `clear_observed`, `encrypted_observed`, `recording_expected`, and `capture_state`. Site/channel/speaker/code/slot fields follow the call contract. `capture_state=observing|complete|unavailable`; terminal states require `ended_at > occurred_at`. Optional `external_call_num`, `encryption_alg`, and `encryption_key_id` (strings <= 64 bytes) are informational. Encrypted content is never uploaded as a clear-audio call.

The collector persists increasing revisions. Higher revisions replace snapshots; lower revisions are stale; exact replay is a duplicate; same revision/different normalized content is `ALREADY_EXISTS/revision_conflict`. System/site/channel/protocol/talkgroup/occurrence time cannot change. Clear/encrypted evidence cannot regress. Terminal states cannot revert to observing; unavailable may advance to complete after recovery. Purged event identities accept revisions into tombstones without recreating history.

`EventReceipt {batch_id, accepted, duplicates, stale}` follows commit; counts partition the batch. Counters change on committed evidence transitions, not delivery attempts. `clear_call_count` counts unique accepted calls; `encrypted_event_count` counts unique observations with encrypted evidence. Classify talkgroups as mixed when clear call/evidence and encrypted evidence both exist, clear/encrypted when only one exists, otherwise unknown. Reconciliation can rebuild these derived values.

### Correlation and Missed Transmissions

Both call and event ingestion take the same transaction lock for `(collector_id, transmission_id)` (sorted across batches) and validate the active connection lease before correlation. Reject mismatched system/site/channel/protocol/talkgroup with `ALREADY_EXISTS/identity_conflict`; grant and audio start times may differ. Either arrival order links `radio_events.call_id`; reconciliation repairs unmatched pairs. Separate collectors retain separate RF observations; cross-collector merging is outside v1.

Derive display status: linked call → `recorded_clear`; otherwise encrypted evidence → `encrypted`; otherwise observing → `in_window_started` or `out_of_band`. For terminal events without linked calls, derive `missed_encrypted|missed_clear|missed_unknown` only when recording was not expected or capture is unavailable. A completed recording queued locally is `awaiting_upload`, not a miss. Observations without an update for 60 seconds become `capture_unknown` rather than asserted loss. Late calls replace gap markers; encrypted evidence remains visible alongside any clear recording.

## Heartbeats

Send `Heartbeat` every five seconds and best-effort offline at graceful shutdown; never replay old heartbeats. Required fields are positive `sequence`, `status=online|offline|degraded`, `name`, `host`, `device`, `collector_type=trunk_recorder|dsd_fme|custom`, `mode=trunk|multichannel|scan|direct`, RF window, outbox metrics, and system memberships. `profile_name` is optional. Collector/session identity comes from Hello.

RF window fields are positive `center_hz`, `sample_rate_hz`, `min_hz`, `max_hz`, with min < max inside the sampled window. Outbox metrics are nonnegative `pending_calls`, `pending_events`, `bytes`, `disk_free_bytes`, `dropped_items`, `quarantined_items`, and optional `oldest_pending_at` (absent when empty). Memberships are `{system_slug, site_slug?, channels[]}`; channels have positive `freq_hz`, `role=control|voice|conventional`, and `state=running|offline|error|unknown`. Limit 128 memberships and 1,024 channels. Require provisioned/authorized systems/sites, a site for trunked systems, and no duplicate system/site pairs.

Accept increasing sequence within a session; a greater session UUID supersedes old sessions. Persist session generation locally so clock corrections cannot regress it. Stale frames receive `HeartbeatReceipt {sequence, accepted=false}` without refreshing online age. A valid snapshot replaces current memberships, removing absent ones while preserving configured inventory. Receipt time determines age; online/degraded receivers are live for 25 seconds. Replay of calls/events does not refresh this time. Missing first heartbeat means unknown RF state and null receipt time. `HeartbeatReceipt {sequence, accepted=true}` acknowledges current state only, not queued calls/events.

## Server-to-Collector Delivery

The server can send `RequestHeartbeat {request_id}` at any time; reply with a fresh snapshot without interrupting capture. These requests are ephemeral and safe to repeat. This is not a remote shell or an RF transmission command.

Processing/correlation changes enqueue durable `CallUpdate {update_sequence, part_index, part_count, total_size_bytes, payload_sha256, data}` to the originating collector in the same transaction as central results. Its assembled payload is a typed protobuf `CallResult {transmission_id, call_id, audio_generation, audio_status, stt_status, turn?}`. Each result carries at most one changed turn (`turn_idx`, generation, STT status, model, transcript); call-wide changes use separate sequenced results as needed. Each collector has a monotonically increasing commit-ordered update sequence. Receivers apply updates idempotently in a local transaction, store the highest contiguous applied sequence, then send `UpdateAck {through_sequence}`. Local receipt advances only after durable application; server replay resumes after the acknowledged cursor in Hello. Backend replicas read this mailbox from PostgreSQL; workers do not need a direct connection to the collector.

Reverse delivery is at-least-once and independent of audio-upload receipts. Retain unacknowledged updates until delivered or collector retirement; expose backlog age/bytes. Each data part is at most 64 KiB; total assembled result is at most 2 MiB. Validate ordered part indices starting at zero, declared total bytes, and digest; all parts of a sequence must be assembled durably before acknowledging it. Replay an incomplete sequence from part zero after reconnect, deduplicating local partial pieces. Cap turn transcript text to the 1 MiB STT response limit. A slow/offline collector cannot block central processing. Retention/pruning of the central archive must not remove queued reverse payloads. Future typed configuration/control messages must specify authorization, revisions, local application, and acknowledgement rules before being added.

## Rejections and Reconnection

`Rejection {request_id, upload_id?, batch_id?, transmission_id?, code, reason, field_path?, retry_after_ms?}` scopes failure to the affected operation; other work continues. `code` uses gRPC canonical status codes. A rejected upload is discarded and replayed from BeginCall if retryable. Whole-stream protocol/authentication failures use gRPC status/trailers and close the connection.

| Status | Collector behavior |
|---|---|
| `UNAVAILABLE`, `DEADLINE_EXCEEDED`, `RESOURCE_EXHAUSTED` | Keep pending and retry with backoff; honor retry delay. Size-limit rejections use reason `payload_too_large` and quarantine instead. |
| `ABORTED`, connection loss, unknown acknowledgement outcome | Reconnect if needed and replay stable identities. Never assume the operation failed to commit. |
| `UNAUTHENTICATED`, `PERMISSION_DENIED` | Pause delivery, preserve outbox, alert, resume after credential/scope repair. |
| `INVALID_ARGUMENT`, `ALREADY_EXISTS`, `FAILED_PRECONDITION` | Quarantine payload with diagnostic for operator repair; `FAILED_PRECONDITION/server_not_ready` is explicitly retryable. |
| `INTERNAL`, `UNKNOWN`, unexpected cancellation | Preserve pending work, retry with capped backoff, alert persistent failures. |

## Adapter and Verification Requirements

P25 adapters correlate decoder events with completed WAV/JSON pairs using the persisted transmission identity. Translate `srcList`/`freqList` into raw intervals, skip zero-length placeholders, prefer known speakers at duplicate positions, retain gaps, and clamp rounding at the final sample boundary. DMR/NXDN/YSF adapters supply explicit protocol/channel/slot/code and numeric or callsign identities. File completion requires decoder close/atomic rename, not an age heuristic.

Synthetic contract tests cover malformed/oversized frames and WAVs, invalid intervals, concurrent replay/conflicts, batch rollback, both call/event arrival orders, stale sessions, mid-upload disconnection, lost durable receipts, slow reverse readers, reverse-update replay/part assembly, credential rotation, and ingest replica replacement. Prove bounded memory, local retention before acknowledgement, and recovery without duplicate rows/counter inflation. Capture remains independent of all network loops.
