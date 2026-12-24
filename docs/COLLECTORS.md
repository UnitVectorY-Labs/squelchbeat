---
layout: default
title: Collector Durability
nav_order: 9
permalink: /collectors
---

# Collector Durability

Every hardware-bound collector includes a decoder adapter, a **local SQLite outbox**, and a **local WAV store on a persistent volume**. These are required parts of the capture boundary. Network delivery runs independently of decoding: central ingest, PostgreSQL, workers, or STT can be unavailable while the collector continues recording within its configured disk budget.

## Local Persistence

Keep `outbox.sqlite`, its journal files, and `audio/` on local durable storage, never the container writable layer or a network filesystem. Use SQLite WAL mode, `synchronous=FULL`, foreign keys, a busy timeout, and bounded transactions. [SQLite WAL](https://www.sqlite.org/wal.html) requires processes sharing a database to run on the same host. One collector instance owns each outbox; independent receivers use separate directories or a single shared supervisor.

The outbox is a delivery ledger, not a copy of the central database. Its logical records are:

| Record | Required Data |
|---|---|
| Transmission | Collector/transmission IDs, decoder correlation mapping, canonical system/site/channel, observation times |
| Call upload | Immutable normalized protobuf metadata, relative WAV path, byte count, SHA-256, state, attempts, next attempt time, last error, acknowledged central call ID |
| Server updates | Applied sequence, pending multipart update pieces, and received processing results, committed before reverse acknowledgement |
| Event delivery | Transmission ID, revision, immutable protobuf snapshot, state, attempts, next attempt time, last error |

States are `pending`, `sending`, `acked`, and `quarantined`. A local send lease returns interrupted `sending` records to `pending` after restart. Pending event revisions are delivered in order per transmission; only the latest undelivered cumulative snapshot may replace older pending snapshots. Never modify an in-flight revision. Transmission UUIDs are persisted at first observation and never reused, including after decoder counter resets.

## Capture, Publish, Acknowledge

1. Create the transmission mapping locally before publishing RF observations. For clear audio, let the decoder finish writing a temporary WAV plus adapter metadata in a staging directory.
2. Validate the completed pair; flush the files, atomically rename into the local audio store, and sync the parent directory. Metadata must contain the stable identity so restart recovery can reconstruct an outbox entry.
3. Commit the upload metadata/path/digest in SQLite. Only then is the call ready for delivery. At startup, reconcile finalized files without rows, abandoned staging files, and rows whose files are missing. Recover completed files; quarantine incomplete/corrupt pairs and report the loss rather than marking them delivered.
4. Send the same metadata and bytes until receiving the [durable call acknowledgement](INGESTION.md). Persist the acknowledged central call ID and `acked` state in SQLite before deleting local audio. Events also require a committed success acknowledgement.
5. Cleanup only acknowledged payloads after a configurable local retention interval (default zero). A crash between acknowledgement and local commit causes harmless replay; a crash during cleanup resumes cleanup. Never delete pending or quarantined audio as ordinary housekeeping.

Call uploads and event batches have separate bounded scheduling on the same bidirectional gRPC stream, so a large audio backlog does not block RF context. Drain oldest eligible records first within each queue while reserving capacity for new traffic. Reverse updates have a dedicated receiver loop with durable local apply/acknowledgement; replay starts from the locally committed cursor after reconnect. Heartbeats bypass the queues and describe current receiver state and backlog. Credential failures pause delivery and alert; malformed items are quarantined while other transmissions continue.

## Capacity and Failure Policy

No finite disk can guarantee indefinite capture. Each deployment must configure an outbox byte budget, minimum free-space reserve, and alert thresholds. Include WAVs, staging, quarantined payloads, and SQLite/WAL overhead in capacity accounting. Show queue depth, oldest pending age, free bytes, failed/quarantined counts, and dropped counts locally and in heartbeats.

At the configured limit, preserve unacknowledged data and stop admitting new recordings; keep lightweight RF/loss accounting where space permits, and report `degraded` health. An explicit operator-selected `drop_oldest` policy may instead evict pending payloads, but must count and log each eviction and revise its RF observation to `capture_state=unavailable` when possible. Expiry by age is opt-in and follows the same loss reporting. Never silently claim successful capture after an eviction or disk write failure.

Size storage for the desired outage window using measured audio/event rates plus headroom. Backup the SQLite database and files consistently if the local outbox is the only surviving copy. Hardware/media failure before central acknowledgement remains outside the delivery guarantee.

## Recovery Verification

Tests use temporary directories and synthetic WAVs/events. Exercise process termination at each file/transaction/acknowledgement boundary, backend outages, authentication repair, reverse-update replay, disk exhaustion, corrupt staging, and replay after collector restart. Verify stable identities, no deletion before acknowledgement, accurate loss accounting, and continued capture during network failure until the configured capacity is reached.
