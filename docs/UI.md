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

- **Embedded static assets:** Embed `uvy.css`, `uvy.js`, Tabler outline SVG icons (`24x24`, `stroke-width="2"`), and HTMX 4 locally via Go `embed.FS` — zero runtime CDN requests.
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

## Architecture: Server-Rendered HTML + HTMX + Persistent Player

`squelchbeat web` serves server-rendered Go `html/template` pages enhanced with HTMX 4:

- **Persistent docked audio player:** The `<audio>` element and transport bar (play/pause, seek bar, `0.85x`/`1.0x`/`1.25x` speed, raw/cropped toggle when available, WAV download) live outside the swapped main content region so playback continues uninterrupted while navigating between views, talkgroups, and speaker histories.
- **Progressive enhancement:** All core navigation, tables, filters, and audio download links remain functional without JavaScript; `window.uvyEnhance(root)` re-enhances swapped fragments on `htmx:afterSwap`.
- **System scoping:** A header `System` scope selector (`?system=<slug>`) persists across console navigation. Unscoped cross-system tables place **System** in the first column; scoping to a system removes that column and scopes talkgroup/speaker identifiers cleanly.

## Interface 1: RF Monitoring Console

Uses `.page--wide` (`.site-header--wide` and `.site-footer--wide`) for high-density operational views:

| Route | Purpose | Primary `uvy-design` Patterns |
|---|---|---|
| `/` | **Overview:** Reception, archive, dead-air, encryption, and STT queue statistics. | `.uvy-stats` KPI strip, `.uvy-panel` status summary |
| `/radio/collectors` | **Collectors:** Online/offline SDR receivers, tuning passband (`min_hz`–`max_hz`), and per-system in-range vs. out-of-range frequency grids. | `.uvy-panel` per collector, `.uvy-kv` specs, status pills |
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
- **Live updates:** Polls (or streams via SSE) for new messages and displays a non-intrusive "New messages" banner when scrolled up so reading history is never interrupted.

## Planned Interface 3: AI Story Feed (Future)

{: .note }
Reserved for a future release after the core console and chat-inspired UI are stable.

A third top-level navigation item will present LLM-collated incident summaries derived from cross-talkgroup transcripts, using `.uvy-list` and `.uvy-panel` layouts with direct deep links into the underlying chat timestamps and audio clips.

## Verification Gates

UI changes are verified against `uvy-design`'s review checklist using synthetic fixtures (no live radio hardware or real captured transcripts):

- Light and dark modes at `1280px`, `375px`, `320px`, and `200%` zoom with zero horizontal page overflow.
- Cookie theme persistence (`uvy-theme`) and `prefers-reduced-motion: reduce` compliance.
- Keyboard navigation and focus-trapped mobile drawer behavior.
- Persistent `#audio-player` survival across HTMX navigation and browser Back/Forward.
