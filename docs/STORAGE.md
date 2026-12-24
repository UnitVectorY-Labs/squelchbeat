---
layout: default
title: Storage
nav_order: 4
permalink: /storage
---

# Storage

`squelchbeat` separates audio binary storage from PostgreSQL metadata behind a swappable `BlobStore` interface. Deployments can start with a local filesystem volume and move to S3-compatible object storage (MinIO, Garage, SeaweedFS, AWS S3, Cloudflare R2, or GCS XML) without changing database schemas or collector behavior.

## Storage Interface

Every runtime role that touches audio (`ingest`, `worker`, `web`) interacts strictly through a minimal Go interface:

```go
type BlobStore interface {
    Backend() string // "local" or "s3"
    Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
    Open(ctx context.Context, key string) (io.ReadSeekCloser, ObjectInfo, error)
    OpenRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, ObjectInfo, error)
    Stat(ctx context.Context, key string) (ObjectInfo, error)
    Delete(ctx context.Context, key string) error
}
```

An optional `Presigner` extension interface allows S3 deployments to issue short-lived signed `GET` URLs when direct client-to-object-store streaming is desired:

```go
type Presigner interface {
    PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}
```

## Supported Backends

| Backend | Best For | Tradeoffs |
|---|---|---|
| **`local`** (Local Filesystem / Shared Volume) | Single-host Docker Compose, Raspberry Pi, or NFS/SMB-backed home servers. | Zero extra services; requires shared volume mount if `ingest`, `worker`, and `web` run on separate hosts. Writes use atomic `<tmp>` + `rename`. |
| **`s3`** (S3-Compatible Object Storage) | Multi-host Docker Compose, Kubernetes, or separated edge/cloud topologies. | Completely stateless `ingest`/`worker`/`web` containers; supports native bucket lifecycle rules and optional presigned playback URLs. |

{: .note }
Because `audio_blobs.storage_backend` is stored per blob row, a deployment can migrate from `local` to `s3` incrementally (writing new objects to `s3` while continuing to serve historical `local` objects or running a background copy job).

## Object Key Layout

Object keys are deterministic, time-partitioned, and independent of local filesystem mount points:

```text
calls/{system_slug}/{YYYY}/{MM}/{DD}/{call_uuid}/raw.wav
calls/{system_slug}/{YYYY}/{MM}/{DD}/{call_uuid}/cropped.wav
calls/{system_slug}/{YYYY}/{MM}/{DD}/{call_uuid}/turns/{turn_idx}.wav
```

### Design Properties

- **Time-partitioned prefixes (`YYYY/MM/DD`):** Keeps local directories shallow and makes S3 prefix lifecycle policies straightforward.
- **UUIDv7 call directory (`{call_uuid}`):** Guarantees collision-free keys across multiple concurrent collectors and avoids exposing mutable talkgroup tags in storage paths.
- **Immutable objects:** Blobs are written once and never modified in place. Re-cropping or re-conditioning writes a new blob version or replaces atomically before updating `audio_blobs`.

## Write Atomicity and Orphan Prevention

Audio writes follow a strict **blob-first, metadata-second** protocol:

1. `ingest` (or `worker`) uploads the WAV to `BlobStore.Put()` and computes `size_bytes` and `sha256`.
2. Only after `Put()` succeeds does it commit the `calls` / `audio_blobs` row in PostgreSQL.
3. If the PostgreSQL transaction fails after `Put()`, the caller issues a best-effort `Delete()` immediately.
4. A periodic `blob_gc` worker job sweeps expired `audio_blobs` (`expires_at <= now()`) and removes unreferenced objects beyond a safety grace window (for example, 24 hours).

## Audio Playback and HTTP Range Requests

Browsers require `Accept-Ranges: bytes` and `206 Partial Content` responses for reliable HTML5 `<audio>` seeking and persistent player scrubbing.

`squelchbeat web` supports two playback delivery modes:

1. **Proxied Range Streaming (Default):** `web` handles `GET /audio/{blob_id}` (and convenience routes `/audio/calls/{call_id}/cropped`, `/audio/calls/{call_id}/raw`, `/audio/turns/{turn_id}`), verifies the blob row in PostgreSQL, parses the `Range` header, and streams bytes from `BlobStore.OpenRange()` with `Cache-Control: private, max-age=86400, immutable`. This works identically for `local` and `s3` without exposing object-store credentials or internal bucket endpoints to browsers.
2. **Presigned S3 Redirect (Optional):** When configured for `s3` deployments with a browser-reachable endpoint, `web` responds with `307 Temporary Redirect` to a short-lived presigned URL, offloading audio bandwidth directly to the object store.

## Retention and Lifecycle Policies

Raw WAVs are useful for debugging DSP thresholds and re-running dead-air cropping, but consume significantly more disk than cropped voice clips. `squelchbeat` supports independent retention policies per blob variant:

| Variant | Typical Retention | Behavior on Expiration |
|---|---|---|
| `raw` | Configurable (e.g., 7–30 days) | `blob_gc` deletes the blob and removes the `raw` `audio_blobs` row; `cropped` audio and transcripts remain intact. |
| `cropped` | Long-term or indefinite | Retained for chat and console playback; optionally pruned by age or storage budget. |
| `turn` | Matches `cropped` | Deleted alongside parent call or independently pruned if disk caps are configured. |

{: .important }
Deleting an expired `raw` WAV never breaks the UI: the RF Console simply hides the raw-audio toggle for that call while keeping cropped playback, turn playback, and transcripts available.
