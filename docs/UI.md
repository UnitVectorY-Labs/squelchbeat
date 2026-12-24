---
layout: default
title: User Interface
nav_order: 7
permalink: /ui
---

# User Interface

`squelchbeat web` is a stateless Go HTTP server that renders both the **RF Monitoring Console** and the **Chat-Inspired Talkgroup Interface** using `UnitVectorY-Labs` design standards from [`uvy-design`](https://github.com/UnitVectorY-Labs/uvy-design).

## `uvy-design` Adoption Contract

To match the look, feel, and accessibility standards of other `UnitVectorY-Labs` applications, `squelchbeat web` adopts `uvy-design` directly with zero frontend build tooling:

- **Embedded static assets:** Embed `uvy.css`, `uvy.js`, Tabler outline SVG icons (`24x24`, `stroke-width="2"`), and small application ES modules locally via Go `embed.FS` — zero runtime CDN requests.
- **Visual language:** Flat, high-contrast engineering aesthetic with cool light paper (`#F5F7FA` / `#FFFFFF`) and midnight blue-slate dark mode (`#090D16` / `#111827`), `3px` signal-orange (`--uvy-accent`) active indicator rules, and no decorative gradients or ambient card shadows.
- **Two-voice system typography:** System monospace (`--uvy-font-mono`) for brand, headings, navigation, tabs, buttons, labels, tables, IDs, frequencies, and UTC `<time>` timestamps (`tabular-nums`); system sans-serif (`--uvy-font-sans`) for transcripts, descriptions, and narrative copy. Sentence case throughout (no ALL-CAPS eyebrows).
- **Theme persistence:** Uses CSS `light-dark()` overridden by `<html data-theme="light|dark">` and persisted via the `uvy-theme` cookie (`SameSite=Lax`, 1-year `max-age`), with pre-paint hydration and a single sun/moon `.icon-button` in the header.
- **Component discipline:**
  - Never nest `.uvy-panel` inside `.uvy-panel`.
  - Use dark ink (`--uvy-on-accent`) on signal-orange buttons — never white text.
  - Use `--uvy-ok` / `--uvy-warn` / `--uvy-danger` / `--uvy-info` paired tokens for status pills (never brand orange for errors), and never rely on color alone.
  - Always spell out `UnitVectorY-Labs` in user-facing headers, titles, and footer copy (never abbreviate to "UVY").
  - Include the sticky `.site-footer` (`UnitVectorY-Labs | MIT License | squelchbeat on GitHub`).
- **Canvas 2D charts:** Resolve `light-dark()` tokens at runtime via a hidden `.sr-only` probe element (`getComputedStyle`) and re-render on `data-theme` mutations, `prefers-color-scheme`, and `ResizeObserver`.

## Rendering and Live State

The initial design uses **Go `html/template`, frameworkless JavaScript ES modules, and Server-Sent Events (SSE)**. Go renders the application shell and first page; JavaScript owns the live chat state and patches messages by stable identity. HTMX and repeated page/fragment refreshes are not required. This keeps a fast initial render while allowing smooth live updates without introducing a frontend framework/build pipeline.

The product exposes a UI, not a supported public REST data API. Page routes below are user navigation. Browser-only requests for history, search, actions, and event delivery are private implementation details, authenticated like the page and free to evolve with the embedded client. Do not add a versioned REST surface or promise compatibility for scripting against these requests. Machine collectors use the [gRPC contract](INGESTION.md).

### Browser State and Navigation

- Maintain an in-memory store keyed by system/talkgroup and stable turn/event identity, with transcript/audio revisions and a committed change cursor. SSE events upsert or remove individual entities; update existing rows instead of appending duplicates. Apply transcript text with safe DOM text APIs, not untrusted HTML.
- Cache only a bounded working set (initially 100 timeline items per page, at most 1,000 across cached channels). Keep the visible viewport and playing item pinned; evict inactive channels and offscreen pages first. Fetch older history on demand with keyset pagination. Never load an entire archive into browser memory or keep growing the DOM as traffic arrives.
- Keep the application shell, audio element, and transport controls alive during enhanced navigation. Use the History API for channel/speaker navigation and restore Back/Forward state. Go routes remain directly linkable; without JavaScript, navigation/history/downloads work as static server-rendered pages, but live updates are unavailable.
- On full reload or reconnect with an expired cursor, bootstrap a fresh visible snapshot. IndexedDB, service workers, full offline mirroring, and cross-device client synchronization are outside initial scope. A bounded memory cache provides responsive navigation without another persistent synchronization system; revisit persistent caching only for a demonstrated offline requirement.
- Persist theme/player preferences only; do not persist transcripts or credentials in browser local storage. Client caches never authorize data access. Clear cached data when identity/scope changes.

### Push Delivery and Recovery

Use one same-origin [`EventSource`](https://developer.mozilla.org/en-US/docs/Web/API/Server-sent_events/Using_server-sent_events) stream per open application tab for the selected conversation and lightweight sidebar/status updates. SSE fits predominantly server-to-browser changes; user actions remain ordinary authenticated requests. WebSockets would add a duplex application protocol without a current need, and browser polling would repeat work for idle clients.

1. Read the initial visible snapshot and committed `feed_changes` cursor from one short repeatable-read transaction. Subscribe from that cursor, replaying changes before switching to live delivery; this closes the snapshot/subscription race.
2. Writers persist feed changes with their domain transaction. A web-replica dispatcher tails the durable feed in batches and fans out only authorized/subscribed updates. One dedicated database listener per replica uses [PostgreSQL notifications](https://www.postgresql.org/docs/current/sql-notify.html) as wake hints; a one-second catch-up check per replica covers missed hints/reconnects. Notification sends are best-effort after commit so notifier failure cannot reject captured data. No database connection, polling query, or long transaction is allocated per browser.
3. SSE event IDs carry the last fully delivered commit-ordered feed cursor. Reconnect with `Last-Event-ID`; opening a new subscription passes the snapshot cursor. Re-authorize the selected scope on each connection and filter before sending. Send cursor checkpoints even when intervening changes are outside the current subscription. Never use RF occurrence time as a change cursor: backfilled calls, transcript replacements, and removed gaps can affect older history.
4. Supply complete small entity updates, including parent sidebar changes, or a scoped invalidation for larger views. Coalesce bursts for up to 100 ms and batch-load affected entities once per replica/batch, not once per client. Display a "New messages" banner when scrolled up; preserve selection, scroll anchor, and current audio during patches.
5. Bound each subscriber buffer (default 256 KiB). A slow client receives a reset/reconnect signal when possible and is disconnected rather than blocking fan-out or capture. If its cursor predates seven-day feed retention, refresh its visible snapshot and resubscribe. Unloaded historical pages may be invalidated and fetched when opened instead of streamed in full.

Serve SSE without proxy buffering/caching, flush batches, and send a 15-second comment keepalive. Deploy HTTP/2 at the browser proxy to avoid HTTP/1 connection limits across tabs. Show a disconnected/reconnecting indicator while retaining current readable state; never imply an offline view is current. On web/PG outages, reconnect and replay rather than requiring a manual refresh. Authentication expiry closes the stream and clears protected state. Stream authorization is rechecked on session expiry/revocation.

The persistent docked player supports play/pause, seek, `0.85x`/`1.0x`/`1.25x` speed, available raw/cropped variants, and WAV download. Re-enhance newly inserted design components through `window.uvyEnhance(root)` without rebuilding the player. A header System selector persists scope across navigation; unscoped tables show System first.

## Interface 1: RF Monitoring Console

Uses `.page--wide` (`.site-header--wide` and `.site-footer--wide`) for high-density operational views:

| Route | Purpose | Primary `uvy-design` Patterns |
|---|---|---|
| `/` | **Overview:** Reception, archive, dead-air, encryption, and STT queue statistics. | `.uvy-stats` KPI strip, `.uvy-panel` status summary |
| `/radio/collectors` | **Collectors:** Online/offline/degraded SDR receivers, outbox depth/age, free disk and loss counters, tuning passband (`min_hz`–`max_hz`), and per-system in-range vs. out-of-range frequency grids. | `.uvy-panel` per collector, `.uvy-kv` specs, status pills |
| `/radio/coverage` | **Coverage:** Monitored vs. inactive systems; scoped view shows RF passband overlay, per-frequency table, and stacked grant-volume chart (`6h`/`24h`/`7d`). | `.uvy-chart-panel`, Canvas 2D with `--uvy-chart-1..6`, `.uvy-table` |
| `/recordings` | **Recordings:** Paginated searchable archive (`q`, `system`, `tg`, `category`, `unit`, `multi`, `dead`), per-turn playback, expandable technical metadata, and manual Re-run STT actions. | `.uvy-toolbar`, `.record-table` (reflows to mobile cards at `<= 768px`), `.uvy-kv` details |
| `/talkgroups` | **Talkgroups:** System-scoped talkgroup directory with encryption classification (`clear`/`encrypted`/`mixed`/`unknown`), call counts, and links to history/chat. | `.uvy-table--comparison`, status pills |
| `/talkgroups/{id}` | **Talkgroup History:** Talkgroup summary, links to Recordings/Activity/Chat, and recent RF events. | `.uvy-kv`, `.uvy-list` |
| `/speakers` | **Speakers:** System-scoped radio identity directory with search, airtime, and talkgroup activity. | `.uvy-table` |
| `/speakers/{id}` | **Speaker History:** Unit alias, first/last seen, active talkgroups, and recent playable turns. | `.uvy-kv`, `.uvy-list` |
| `/activity` | **Activity:** Compact RF signal-event log (including encrypted, out-of-band, and unrecorded events). | `.uvy-toolbar`, `.uvy-table` |

## Interface 2: Chat-Inspired Talkgroup View

A read-only, Slack-inspired listening workspace focused on readable conversations and fast audio playback:

| Route | Purpose |
|---|---|
| `/chat` | Channel directory and empty state with persistent player. |
| `/chat/tg/{talkgroup_id}` | Chronological talkgroup conversation (oldest to newest, bottom-aligned on short feeds). |
| `/chat/speaker/{unit_id}` | Speaker profile drawer/page with stats, talkgroup chips, and playable recent transmissions. |

### Layout and UX Rules

- **Sticky channel sidebar (`15.5rem`):** Groups active talkgroups by system, filters out empty/encrypted-only/dead-air-only channels (`chat_only=1`), includes a time-window selector (`6h`/`24h`/`7d`/`All`) and client-side `#nav-search` filter, and collapses into `uvy-design`'s focus-trapped modal drawer at `<= 768px`.
- **Hairline message feed (`.uvy-list`):** Rather than heavy SaaS chat bubbles, each transmission renders as a clean hairline-divided row with speaker identity (monospace ID/alias + subtle deterministic identicon), UTC `<time>` (`tabular-nums`), duration badge, and sans-serif transcript.
- **Click/keyboard playback:** Clicking or pressing `Enter`/`Space` on any playable message selects, highlights (`3px` orange left border), and plays it in the docked player without breaking text selection, links, or scroll position.
- **Missed-transmission context:** Unrecorded clear or unknown-encryption out-of-band grants (`missed_clear`, `missed_unknown`) appear inline as compact muted markers so listeners can see when part of a conversation occurred outside the SDR passband.
- **Turn messages:** Render one message per playable turn, using its observed speaker label and stable turn ID. Whole-call playback is a separate action. Raw-only calls pending DSP appear in Recordings; chat eligibility requires a published playable turn.
- **Timeline pagination:** Merge turns and derived gap markers in SQL, ordered by `(occurred_at, item_kind, item_id)` with an opaque keyset cursor carrying all three values. Turn occurrence is call start plus raw offset. Fetch the newest page, display it oldest-to-newest, and page backwards without splitting or duplicating message identities.
- **Live updates:** SSE updates the normalized browser store and visible messages without a page refresh. Late uploads and transcript changes replace stable entities; correlated recorded calls remove prior gap markers. Playback never restarts simply because text or metadata changed.

## Access and Operator Actions

Apply the same reader policy to pages, internal browser requests, SSE, downloads, and signed audio URLs. Trusted-network installations may allow read-only access; private deployments require an identity-aware reverse proxy and block direct access around it. Operator controls are disabled by default and require an authenticated administrator identity from the trusted proxy. Collector credentials grant no browser administration rights.

The UI supports individual call/turn re-transcription, re-cropping when raw input exists, scoped bulk re-transcription for an explicitly selected old model, failed-job requeue, and explicit abandonment with a reason. These are UI actions, not a documented REST API. Show pending state and useful validation errors inline; retain successful partial text/audio when replacements fail. Bulk actions show scope and count before submission. Audit actor, scope, reason, and affected IDs.

Use authenticated same-origin POST actions with CSRF tokens and origin checks; no GET enqueues work. Session cookies are Secure, HttpOnly, and SameSite. Each submission carries a generated action nonce, recorded with its request fingerprint/result for seven days, so a retry cannot increment another generation. Reusing a nonce with different input is rejected. Abandonment releases pins only for a dead job; requeue checks inputs and creates claimable current work. Never embed backend/admin credentials in HTML or browser storage. Private browser handlers may return HTML or JSON as needed by the embedded client; those shapes are not external contracts.

## Planned Interface 3: AI Story Feed (Future)

{: .note }
Reserved for a future release after the core console and chat-inspired UI are stable.

A third top-level navigation item will present LLM-collated incident summaries derived from cross-talkgroup transcripts, using `.uvy-list` and `.uvy-panel` layouts with direct deep links into the underlying chat timestamps and audio clips.

## Verification Gates

UI changes are verified against `uvy-design`'s review checklist using synthetic fixtures (no live radio hardware or real captured transcripts):

- Light and dark modes at `1280px`, `375px`, `320px`, and `200%` zoom with zero horizontal page overflow.
- Cookie theme persistence (`uvy-theme`) and `prefers-reduced-motion: reduce` compliance.
- Keyboard navigation and focus-trapped mobile drawer behavior.
- Persistent `#audio-player` survival across enhanced navigation, live transcript replacement, and browser Back/Forward.
- SSE snapshot/replay races, reconnect to another web replica, duplicate/out-of-order updates, expired cursors, scope changes, and late uploads using synthetic fixtures.
- Bounded browser memory/DOM and slow-subscriber handling; idle tabs perform no periodic history queries. Load tests report fan-out latency, dispatcher query rate, and connection memory at an explicit concurrent-client/traffic target. Aim for committed changes to appear within one second under that target, excluding DSP/STT latency.
