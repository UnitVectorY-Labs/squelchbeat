---
layout: default
title: Storage
nav_order: 4
permalink: /storage
---

# Storage

Audio lives outside PostgreSQL behind a `BlobStore` abstraction. Central deployments support local shared volumes and S3-compatible object storage. Collector WAVs use a separate [local outbox](COLLECTORS.md); central availability never controls local capture.

## Interface and Backend Resolution

```go
type BlobStore interface {
    Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
    Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
    OpenRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, ObjectInfo, error)
    Stat(ctx context.Context, key string) (ObjectInfo, error)
    Delete(ctx context.Context, key string) error
}
```

`ObjectInfo` contains size, content type, modification time, and ETag. `OpenRange` uses inclusive byte endpoints. `Delete` is idempotent, including missing objects. Missing reads return a typed not-found error. `Put` publishes the complete object or fails, never a visible partial file. Implementations must not silently overwrite an existing key. A stream need not support seeking; remote range reads must not buffer the whole object merely to implement `Seek`.

An optional `Presigner` provides `PresignGet(ctx, key, ttl) (string, error)` for direct browser playback. Proxy mode remains the default.

Resolve each `audio_blobs.storage_backend` through a configured registry of backend IDs. `SQUELCHBEAT_STORAGE_BACKEND` selects the backend for **new writes**, not the only readable backend. A migration can keep `local` readable while writing to `s3`; all ingest/worker/web replicas must resolve every backend still referenced. Additional named sources use the registry file described in [Deployment](DEPLOYMENT.md).

| Backend | Requirements |
|---|---|
| Local filesystem | Shared persistent volume across central roles, including across hosts when applicable; use exclusive temporary files, flush, atomic publication without replacement, and directory sync. Sanitize server-generated keys and reject traversal/symlinks outside the root. |
| S3-compatible | Durable successful object PUT; private bucket; authenticated requests; range GET and delete support. Validate behavior against each supported provider. Container instances need no persistent local audio volume. |

## Immutable Keys and Publication Versions

```text
calls/{system_slug}/{YYYY}/{MM}/{DD}/{call_uuid}/{blob_uuid}.wav
```

Partition dates use call start time in UTC. Variant, turn, and generation are database attributes. Every upload attempt and reprocessing result has a new object key and blob ID. Objects never change under a published ID. Convenience routes resolve the current blob version; old versions remain addressable until retention removes them.

## Write Atomicity and Orphan Prevention

1. Create and commit a `blob_uploads` ledger entry with a unique attempt/key and write lease before calling `Put`. Hash/size are verified before publication; local atomic publish includes durable directory sync.
2. Renew the write lease while uploading. After successful PUT, lock/check the ledger lease and, for worker output, the current job claim/generation. Use the common parent → job → ledger lock order; acquire the feed-publication lock last. Publish the blob pointer with the call/processing transaction and mark the ledger entry published. Metadata never references an unfinished object.
3. An uncertain PostgreSQL commit is **not** proof of rollback. Re-read the ledger and ingest identity/job state before cleanup. Never delete objects referenced by committed metadata or objects belonging to a winning concurrent request.
4. A periodic GC job claims expired unreferenced ledger entries after a 24-hour grace period. Under the row lock, transition them to `deleting`; late publishers must fail. Delete physically and retain a deletion tombstone until confirmed. In-progress objects have bounded upload deadlines; retry cleanup after abandoned writes have ended. All application PUTs must have ledger entries, making orphans discoverable without listing the bucket.

Ingest and workers can retry after a crash between any two steps. Duplicate uploads may temporarily consume space; only one matching ingest identity/current processing generation can publish. Deleting calls/blobs queues object deletion transactionally before removing their locators. Database cascades alone cannot remove remote files.

## Playback

`GET`/`HEAD /audio/{blob_id}` serves an immutable version. Convenience routes `/audio/calls/{call_id}/raw`, `/audio/calls/{call_id}/cropped`, and `/audio/turns/{turn_id}` resolve current pointers; a full-coverage single turn can resolve the parent cropped blob.

Authorize playback using the same read policy as metadata. Proxy responses support full `200`, single-range `206` (including suffix/open-ended ranges), and `416` with `Content-Range: bytes */{size}` when unsatisfiable. Ignore multipart ranges and return the full representation. Send `Accept-Ranges`, `Content-Length`, `Content-Type`, ETag, and correct `Content-Range`; `HEAD` returns corresponding full-resource headers without a body. Honor conditional requests and `If-Range` for the selected immutable version.

Immutable blob routes use `Cache-Control: private, max-age=86400, immutable`; current-version convenience routes use `private, no-cache` and redirect to the resolved blob route. Missing metadata returns `404`; a known expired blob returns `410` while its tombstone is retained. Unexpected missing storage objects raise an integrity alert and return `503`, not a false expiration.

Optional presigned mode redirects the blob route with `307` to a browser-reachable private-object URL (default TTL 5 minutes). Apply authorization before signing and never cache the redirect beyond its signature lifetime. Validate expiry/retry, seeking, and the provider's response headers in browser checks.

## Retention and Migration

Raw retention defaults to 14 days after successful DSP publication (`0` keeps indefinitely). Expiry alone is insufficient: queued/leased crop work and recoverable dead jobs pin raw input until completion or explicit operator abandonment. STT jobs similarly pin current playable input. Dead jobs retain inputs until an operator requeues or abandons them; expose their storage usage. GC and requeue/reprocess operations acquire the same parent → job → ledger locks and deletion state checks so an input cannot be queued while GC removes it.

Cropped and turn audio are retained indefinitely by default. Optional pruning must respect dependencies and shared single-turn blobs; reference ownership determines deletion. Superseded versions become GC candidates only after all jobs/references release them. After raw expiry, hide raw playback and disable re-cropping while preserving STT re-runs from retained playable audio. Transcripts and identity tombstones survive audio expiry.

Bucket lifecycle rules must not expire active/pinned objects independently of this protocol. Use them only for explicitly disposable prefixes/versions with compatible deadlines. For backend migration, copy to a new immutable key, verify size/digest, atomically switch the pointer, and queue old-object deletion after references drain. Retain source registry configuration until no references remain.
