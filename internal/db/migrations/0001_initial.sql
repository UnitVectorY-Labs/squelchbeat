-- 0001_initial.sql: Initial squelchbeat PostgreSQL 16+ schema.

CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS systems (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    slug TEXT UNIQUE NOT NULL CHECK (slug ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    display_name TEXT NOT NULL CHECK (length(display_name) > 0),
    protocol TEXT NOT NULL CHECK (protocol IN ('p25', 'dmr', 'nxdn48', 'nxdn96', 'ysf', 'analog', 'mixed')),
    system_kind TEXT NOT NULL CHECK (system_kind IN ('trunked', 'conventional')),
    stt_prompt TEXT,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS sites (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    system_id BIGINT NOT NULL REFERENCES systems(id) ON DELETE CASCADE,
    slug TEXT NOT NULL CHECK (slug ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    display_name TEXT NOT NULL CHECK (length(display_name) > 0),
    control_channel_hz BIGINT CHECK (control_channel_hz IS NULL OR control_channel_hz > 0),
    known_frequencies_hz BIGINT[] NOT NULL DEFAULT '{}'::bigint[],
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (system_id, slug),
    UNIQUE (system_id, id)
);

CREATE TABLE IF NOT EXISTS collectors (
    id TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 128),
    name TEXT NOT NULL,
    host TEXT NOT NULL,
    device TEXT NOT NULL,
    collector_type TEXT NOT NULL CHECK (collector_type IN ('trunk_recorder', 'dsd_fme', 'custom')),
    mode TEXT NOT NULL CHECK (mode IN ('trunk', 'multichannel', 'scan', 'direct')),
    center_hz BIGINT NOT NULL DEFAULT 0 CHECK (center_hz >= 0),
    sample_rate_hz BIGINT NOT NULL DEFAULT 0 CHECK (sample_rate_hz >= 0),
    min_hz BIGINT NOT NULL DEFAULT 0 CHECK (min_hz >= 0),
    max_hz BIGINT NOT NULL DEFAULT 0 CHECK (max_hz >= 0),
    profile_name TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'offline' CHECK (status IN ('online', 'offline', 'degraded')),
    last_heartbeat_at TIMESTAMPTZ,
    session_id UUID,
    heartbeat_sequence BIGINT NOT NULL DEFAULT 0 CHECK (heartbeat_sequence >= 0),
    outbox_metrics JSONB NOT NULL DEFAULT '{}'::jsonb,
    retired_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS collector_systems (
    collector_id TEXT NOT NULL REFERENCES collectors(id) ON DELETE CASCADE,
    system_id BIGINT NOT NULL REFERENCES systems(id) ON DELETE CASCADE,
    channels JSONB NOT NULL DEFAULT '[]'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (collector_id, system_id)
);

CREATE TABLE IF NOT EXISTS collector_connections (
    collector_id TEXT PRIMARY KEY REFERENCES collectors(id) ON DELETE CASCADE,
    connection_id UUID NOT NULL,
    session_id UUID NOT NULL,
    lease_expires_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS collector_update_cursors (
    collector_id TEXT PRIMARY KEY REFERENCES collectors(id) ON DELETE CASCADE,
    next_sequence BIGINT NOT NULL DEFAULT 0 CHECK (next_sequence >= 0),
    acked_sequence BIGINT NOT NULL DEFAULT 0 CHECK (acked_sequence >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS collector_updates (
    collector_id TEXT NOT NULL REFERENCES collectors(id) ON DELETE CASCADE,
    update_sequence BIGINT NOT NULL CHECK (update_sequence > 0),
    transmission_id UUID NOT NULL,
    call_id UUID NOT NULL,
    payload BYTEA NOT NULL,
    payload_sha256 BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (collector_id, update_sequence)
);

CREATE TABLE IF NOT EXISTS talkgroups (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    system_id BIGINT NOT NULL REFERENCES systems(id) ON DELETE CASCADE,
    talkgroup_num INTEGER NOT NULL CHECK (talkgroup_num >= 0),
    channel_key TEXT NOT NULL DEFAULT '',
    alpha_tag TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    category TEXT NOT NULL DEFAULT '',
    crypto_class TEXT NOT NULL DEFAULT 'unknown' CHECK (crypto_class IN ('clear', 'encrypted', 'mixed', 'unknown')),
    clear_call_count BIGINT NOT NULL DEFAULT 0 CHECK (clear_call_count >= 0),
    encrypted_event_count BIGINT NOT NULL DEFAULT 0 CHECK (encrypted_event_count >= 0),
    last_call_at TIMESTAMPTZ,
    last_chat_at TIMESTAMPTZ,
    stt_prompt TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (system_id, channel_key, talkgroup_num),
    UNIQUE (system_id, id)
);

CREATE INDEX IF NOT EXISTS idx_talkgroups_chat_sort
    ON talkgroups (system_id, last_chat_at DESC NULLS LAST, id DESC);

CREATE TABLE IF NOT EXISTS units (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    system_id BIGINT NOT NULL REFERENCES systems(id) ON DELETE CASCADE,
    identity_kind TEXT NOT NULL CHECK (identity_kind IN ('radio_id', 'callsign')),
    identity_value TEXT NOT NULL CHECK (length(identity_value) BETWEEN 1 AND 64),
    alias_observed_at TIMESTAMPTZ,
    alias TEXT NOT NULL DEFAULT '',
    alias_source TEXT NOT NULL DEFAULT 'auto' CHECK (alias_source IN ('manual', 'ota', 'collector', 'auto')),
    first_seen_at TIMESTAMPTZ NOT NULL,
    last_seen_at TIMESTAMPTZ NOT NULL,
    UNIQUE (system_id, identity_kind, identity_value),
    UNIQUE (system_id, id)
);

CREATE INDEX IF NOT EXISTS idx_units_system_last_seen
    ON units (system_id, last_seen_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS calls (
    id UUID PRIMARY KEY,
    transmission_id UUID NOT NULL,
    ingest_fingerprint BYTEA NOT NULL,
    system_id BIGINT NOT NULL REFERENCES systems(id),
    talkgroup_id BIGINT NOT NULL,
    collector_id TEXT NOT NULL REFERENCES collectors(id),
    protocol TEXT NOT NULL CHECK (protocol IN ('p25', 'dmr', 'nxdn48', 'nxdn96', 'ysf', 'analog')),
    external_call_num BIGINT,
    site_id BIGINT,
    started_at TIMESTAMPTZ NOT NULL,
    ended_at TIMESTAMPTZ NOT NULL CHECK (ended_at > started_at),
    freq_hz BIGINT NOT NULL CHECK (freq_hz > 0),
    freq_error_hz INTEGER NOT NULL DEFAULT 0,
    emergency BOOLEAN NOT NULL DEFAULT false,
    color_code SMALLINT CHECK (color_code IS NULL OR (color_code BETWEEN 0 AND 15)),
    ran SMALLINT CHECK (ran IS NULL OR (ran BETWEEN 0 AND 63)),
    dg_id SMALLINT CHECK (dg_id IS NULL OR (dg_id BETWEEN 0 AND 127)),
    timeslot SMALLINT CHECK (timeslot IS NULL OR timeslot IN (1, 2)),
    raw_duration_ms INTEGER NOT NULL DEFAULT 0 CHECK (raw_duration_ms >= 0),
    cropped_duration_ms INTEGER NOT NULL DEFAULT 0 CHECK (cropped_duration_ms >= 0),
    dead_air_removed_ms INTEGER NOT NULL DEFAULT 0 CHECK (dead_air_removed_ms >= 0),
    speech_segments INTEGER NOT NULL DEFAULT 0 CHECK (speech_segments >= 0),
    rms_db REAL NOT NULL DEFAULT -96,
    peak_db REAL NOT NULL DEFAULT -96,
    is_dead_air BOOLEAN NOT NULL DEFAULT false,
    turn_count INTEGER NOT NULL DEFAULT 1 CHECK (turn_count >= 1),
    processing_generation BIGINT NOT NULL DEFAULT 1 CHECK (processing_generation >= 1),
    dsp_version TEXT NOT NULL DEFAULT '',
    audio_status TEXT NOT NULL DEFAULT 'pending' CHECK (audio_status IN ('pending', 'done', 'dead_air', 'error')),
    stt_status TEXT NOT NULL DEFAULT 'pending' CHECK (stt_status IN ('pending', 'done', 'skipped_dead_air', 'error')),
    stt_model TEXT NOT NULL DEFAULT '',
    stt_ms INTEGER NOT NULL DEFAULT 0 CHECK (stt_ms >= 0),
    transcript TEXT NOT NULL DEFAULT '',
    search_tsv TSVECTOR GENERATED ALWAYS AS (to_tsvector('english', coalesce(transcript, ''))) STORED,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (collector_id, transmission_id),
    UNIQUE (id, system_id, talkgroup_id),
    FOREIGN KEY (system_id, talkgroup_id) REFERENCES talkgroups(system_id, id),
    FOREIGN KEY (system_id, site_id) REFERENCES sites(system_id, id)
);

CREATE INDEX IF NOT EXISTS idx_calls_started_desc
    ON calls (started_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_calls_system_started_desc
    ON calls (system_id, started_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_calls_live_started_desc
    ON calls (started_at DESC, id DESC) WHERE NOT is_dead_air;
CREATE INDEX IF NOT EXISTS idx_calls_system_live_started_desc
    ON calls (system_id, started_at DESC, id DESC) WHERE NOT is_dead_air;
CREATE INDEX IF NOT EXISTS idx_calls_talkgroup_started_desc
    ON calls (talkgroup_id, started_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_calls_search_tsv
    ON calls USING GIN (search_tsv);

CREATE TABLE IF NOT EXISTS call_tombstones (
    collector_id TEXT NOT NULL REFERENCES collectors(id),
    transmission_id UUID NOT NULL,
    call_id UUID NOT NULL,
    ingest_fingerprint BYTEA NOT NULL,
    purged_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (collector_id, transmission_id)
);

CREATE TABLE IF NOT EXISTS call_turns (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    call_id UUID NOT NULL,
    system_id BIGINT NOT NULL,
    talkgroup_id BIGINT NOT NULL,
    turn_idx INTEGER NOT NULL CHECK (turn_idx >= 0),
    observed_alias TEXT NOT NULL DEFAULT '',
    alias_source TEXT NOT NULL DEFAULT '' CHECK (alias_source IN ('', 'ota', 'collector')),
    processing_generation BIGINT NOT NULL DEFAULT 1 CHECK (processing_generation >= 1),
    turn_started_at TIMESTAMPTZ NOT NULL,
    unit_id BIGINT,
    start_ms INTEGER NOT NULL DEFAULT 0 CHECK (start_ms >= 0),
    end_ms INTEGER NOT NULL CHECK (end_ms > start_ms),
    raw_duration_ms INTEGER NOT NULL DEFAULT 0 CHECK (raw_duration_ms >= 0),
    cropped_duration_ms INTEGER NOT NULL DEFAULT 0 CHECK (cropped_duration_ms >= 0),
    rms_db REAL NOT NULL DEFAULT -96,
    is_dead_air BOOLEAN NOT NULL DEFAULT false,
    stt_status TEXT NOT NULL DEFAULT 'pending' CHECK (stt_status IN ('pending', 'done', 'skipped_dead_air', 'error')),
    stt_model TEXT NOT NULL DEFAULT '',
    stt_ms INTEGER NOT NULL DEFAULT 0 CHECK (stt_ms >= 0),
    transcript TEXT NOT NULL DEFAULT '',
    search_tsv TSVECTOR GENERATED ALWAYS AS (to_tsvector('english', coalesce(transcript, ''))) STORED,
    UNIQUE (call_id, turn_idx),
    UNIQUE (call_id, id),
    FOREIGN KEY (call_id, system_id, talkgroup_id) REFERENCES calls(id, system_id, talkgroup_id) ON DELETE CASCADE,
    FOREIGN KEY (system_id, unit_id) REFERENCES units(system_id, id)
);

CREATE INDEX IF NOT EXISTS idx_call_turns_chat_timeline
    ON call_turns (talkgroup_id, turn_started_at, id) WHERE NOT is_dead_air;
CREATE INDEX IF NOT EXISTS idx_call_turns_unit_call
    ON call_turns (unit_id, turn_started_at DESC, id DESC) WHERE unit_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_call_turns_search_tsv
    ON call_turns USING GIN (search_tsv);

CREATE TABLE IF NOT EXISTS audio_blobs (
    id UUID PRIMARY KEY,
    call_id UUID NOT NULL REFERENCES calls(id) ON DELETE CASCADE,
    turn_id BIGINT,
    variant TEXT NOT NULL CHECK (variant IN ('raw', 'cropped', 'turn')),
    storage_backend TEXT NOT NULL,
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation >= 1),
    dsp_version TEXT NOT NULL DEFAULT '',
    is_current BOOLEAN NOT NULL DEFAULT true,
    object_key TEXT NOT NULL,
    content_type TEXT NOT NULL DEFAULT 'audio/wav',
    size_bytes BIGINT NOT NULL CHECK (size_bytes > 0),
    sha256 BYTEA NOT NULL,
    expires_at TIMESTAMPTZ,
    expired_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (storage_backend, object_key),
    FOREIGN KEY (call_id, turn_id) REFERENCES call_turns(call_id, id) ON DELETE CASCADE,
    CHECK ((variant = 'turn' AND turn_id IS NOT NULL) OR (variant IN ('raw', 'cropped') AND turn_id IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_audio_blobs_current_call
    ON audio_blobs (call_id, variant) WHERE is_current AND turn_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_audio_blobs_current_turn
    ON audio_blobs (turn_id, variant) WHERE is_current AND turn_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_audio_blobs_expiry
    ON audio_blobs (expires_at) WHERE expires_at IS NOT NULL AND expired_at IS NULL;

CREATE TABLE IF NOT EXISTS blob_uploads (
    id UUID PRIMARY KEY,
    storage_backend TEXT NOT NULL,
    object_key TEXT NOT NULL,
    size_bytes BIGINT NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    sha256 BYTEA,
    owner_token UUID NOT NULL,
    lease_expires_at TIMESTAMPTZ NOT NULL,
    state TEXT NOT NULL DEFAULT 'writing' CHECK (state IN ('writing', 'published', 'abandoned', 'deleting', 'deleted')),
    blob_id UUID REFERENCES audio_blobs(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (storage_backend, object_key)
);

CREATE INDEX IF NOT EXISTS idx_blob_uploads_gc
    ON blob_uploads (state, lease_expires_at) WHERE state IN ('writing', 'abandoned', 'deleting');

CREATE TABLE IF NOT EXISTS radio_events (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    transmission_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    snapshot_fingerprint BYTEA NOT NULL,
    site_id BIGINT,
    system_id BIGINT NOT NULL REFERENCES systems(id),
    talkgroup_id BIGINT NOT NULL,
    unit_id BIGINT,
    call_id UUID REFERENCES calls(id) ON DELETE SET NULL,
    collector_id TEXT NOT NULL REFERENCES collectors(id),
    protocol TEXT NOT NULL CHECK (protocol IN ('p25', 'dmr', 'nxdn48', 'nxdn96', 'ysf', 'analog')),
    occurred_at TIMESTAMPTZ NOT NULL,
    external_call_num BIGINT,
    freq_hz BIGINT NOT NULL CHECK (freq_hz > 0),
    in_window BOOLEAN NOT NULL DEFAULT false,
    clear_observed BOOLEAN NOT NULL DEFAULT false,
    encrypted_observed BOOLEAN NOT NULL DEFAULT false,
    recording_expected BOOLEAN NOT NULL DEFAULT false,
    capture_state TEXT NOT NULL CHECK (capture_state IN ('observing', 'complete', 'unavailable')),
    ended_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    color_code SMALLINT CHECK (color_code IS NULL OR (color_code BETWEEN 0 AND 15)),
    ran SMALLINT CHECK (ran IS NULL OR (ran BETWEEN 0 AND 63)),
    dg_id SMALLINT CHECK (dg_id IS NULL OR (dg_id BETWEEN 0 AND 127)),
    timeslot SMALLINT CHECK (timeslot IS NULL OR timeslot IN (1, 2)),
    encryption_alg TEXT NOT NULL DEFAULT '',
    encryption_key_id TEXT NOT NULL DEFAULT '',
    UNIQUE (collector_id, transmission_id),
    FOREIGN KEY (system_id, talkgroup_id) REFERENCES talkgroups(system_id, id),
    FOREIGN KEY (system_id, site_id) REFERENCES sites(system_id, id),
    FOREIGN KEY (system_id, unit_id) REFERENCES units(system_id, id),
    CHECK (ended_at IS NULL OR ended_at > occurred_at)
);

CREATE INDEX IF NOT EXISTS idx_radio_events_chat_gaps
    ON radio_events (talkgroup_id, occurred_at, id) WHERE call_id IS NULL;
CREATE INDEX IF NOT EXISTS idx_radio_events_system_state_time
    ON radio_events (system_id, capture_state, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_radio_events_system_tg_time
    ON radio_events (system_id, talkgroup_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_radio_events_coverage
    ON radio_events (system_id, occurred_at DESC, freq_hz);
CREATE INDEX IF NOT EXISTS idx_radio_events_unit_time
    ON radio_events (unit_id, occurred_at DESC) WHERE unit_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS radio_event_tombstones (
    collector_id TEXT NOT NULL REFERENCES collectors(id),
    transmission_id UUID NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    snapshot_fingerprint BYTEA NOT NULL,
    purged_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (collector_id, transmission_id)
);

CREATE TABLE IF NOT EXISTS processing_jobs (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    job_type TEXT NOT NULL CHECK (job_type IN ('audio_crop', 'stt_transcribe', 'blob_gc', 'reconcile', 'stt_bulk', 'llm_digest')),
    dedupe_key TEXT NOT NULL,
    call_id UUID REFERENCES calls(id) ON DELETE CASCADE,
    turn_id BIGINT,
    priority SMALLINT NOT NULL DEFAULT 100,
    status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'leased', 'done', 'dead')),
    abandoned_at TIMESTAMPTZ,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 5 CHECK (max_attempts > 0),
    available_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    lease_owner TEXT,
    lease_token UUID,
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation >= 1),
    lease_expires_at TIMESTAMPTZ,
    last_error TEXT NOT NULL DEFAULT '',
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (call_id, turn_id) REFERENCES call_turns(call_id, id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_processing_jobs_active_dedupe
    ON processing_jobs (dedupe_key) WHERE status IN ('queued', 'leased');
CREATE INDEX IF NOT EXISTS idx_processing_jobs_claim_queued
    ON processing_jobs (job_type, priority DESC, available_at ASC, id ASC) WHERE status = 'queued';
CREATE INDEX IF NOT EXISTS idx_processing_jobs_claim_leased
    ON processing_jobs (lease_expires_at ASC) WHERE status = 'leased';

CREATE TABLE IF NOT EXISTS worker_dependencies (
    provider_id TEXT PRIMARY KEY,
    paused_until TIMESTAMPTZ,
    pause_reason TEXT NOT NULL DEFAULT '',
    auth_failed BOOLEAN NOT NULL DEFAULT false,
    probe_token UUID,
    probe_expires_at TIMESTAMPTZ,
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS operator_actions (
    nonce TEXT PRIMARY KEY,
    actor TEXT NOT NULL,
    action_type TEXT NOT NULL,
    request_fingerprint BYTEA NOT NULL,
    result_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_operator_actions_expires
    ON operator_actions (expires_at);

CREATE TABLE IF NOT EXISTS feed_changes (
    id BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    system_id BIGINT,
    talkgroup_id BIGINT,
    call_id UUID,
    collector_id TEXT,
    entity_type TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    operation TEXT NOT NULL CHECK (operation IN ('upsert', 'remove', 'refresh')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_feed_changes_tg_id
    ON feed_changes (talkgroup_id, id);
CREATE INDEX IF NOT EXISTS idx_feed_changes_created_at
    ON feed_changes (created_at);
