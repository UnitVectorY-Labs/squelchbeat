package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"time"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/audio"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
)

func transmissionLockKey(collectorID string, txID uuid.UUID) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("sb-tx:"))
	_, _ = h.Write([]byte(collectorID))
	_, _ = h.Write(txID[:])
	return int64(h.Sum64())
}

func verifyActiveConnectionTx(ctx context.Context, tx pgx.Tx, collectorID string, connID uuid.UUID) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM collector_connections
			WHERE collector_id = $1 AND connection_id = $2 AND lease_expires_at > now()
		)
	`, collectorID, connID).Scan(&ok)
	return ok, err
}

func (s *Server) checkExistingCall(ctx context.Context, collectorID string, txID uuid.UUID, fingerprint []byte, reqID string) (*collectorv1.CallReceipt, *collectorv1.ServerFrame) {
	var callID uuid.UUID
	var existingFP []byte
	var audioStatus, sttStatus string
	err := s.pool.QueryRow(ctx, `
		SELECT id, ingest_fingerprint, audio_status, stt_status
		FROM calls
		WHERE collector_id = $1 AND transmission_id = $2
	`, collectorID, txID).Scan(&callID, &existingFP, &audioStatus, &sttStatus)
	if err == nil {
		if !bytes.Equal(existingFP, fingerprint) {
			return nil, makeRejection(reqID, "", "", txID.String(), codes.AlreadyExists, "idempotency_conflict", "", 0)
		}
		return &collectorv1.CallReceipt{
			TransmissionId: txID.String(),
			CallId:         callID.String(),
			Duplicate:      true,
			AudioStatus:    audioStatusToProto(audioStatus),
			SttStatus:      sttStatusToProto(sttStatus),
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	// Check tombstones.
	err = s.pool.QueryRow(ctx, `
		SELECT call_id, ingest_fingerprint
		FROM call_tombstones
		WHERE collector_id = $1 AND transmission_id = $2
	`, collectorID, txID).Scan(&callID, &existingFP)
	if err == nil {
		if !bytes.Equal(existingFP, fingerprint) {
			return nil, makeRejection(reqID, "", "", txID.String(), codes.AlreadyExists, "idempotency_conflict", "", 0)
		}
		return &collectorv1.CallReceipt{
			TransmissionId: txID.String(),
			CallId:         callID.String(),
			Duplicate:      true,
			Purged:         true,
		}, nil
	}
	return nil, nil
}

func (s *Server) validateSystemAndSite(ctx context.Context, reqID, txStr, systemSlug, siteSlug, channelKey, protoStr string) (int64, *int64, *collectorv1.ServerFrame) {
	var sysID int64
	var sysProto, sysKind string
	err := s.pool.QueryRow(ctx, `
		SELECT id, protocol, system_kind FROM systems WHERE slug = $1
	`, systemSlug).Scan(&sysID, &sysProto, &sysKind)
	if err != nil {
		return 0, nil, makeRejection(reqID, "", "", txStr, codes.FailedPrecondition, "system_not_provisioned", "system_slug", 0)
	}
	if sysProto != "mixed" && sysProto != protoStr {
		return 0, nil, makeRejection(reqID, "", "", txStr, codes.InvalidArgument, "protocol_mismatch", "protocol", 0)
	}
	if sysKind == "trunked" {
		if siteSlug == "" {
			return 0, nil, makeRejection(reqID, "", "", txStr, codes.InvalidArgument, "site_slug_required_for_trunked", "site_slug", 0)
		}
		if channelKey != "" {
			return 0, nil, makeRejection(reqID, "", "", txStr, codes.InvalidArgument, "channel_key_forbidden_for_trunked", "channel_key", 0)
		}
	} else {
		if channelKey == "" || !isValidSlug(channelKey) {
			return 0, nil, makeRejection(reqID, "", "", txStr, codes.InvalidArgument, "channel_key_required_for_conventional", "channel_key", 0)
		}
	}

	var siteID *int64
	if siteSlug != "" {
		var sid int64
		err := s.pool.QueryRow(ctx, `
			SELECT id FROM sites WHERE system_id = $1 AND slug = $2
		`, sysID, siteSlug).Scan(&sid)
		if err != nil {
			return 0, nil, makeRejection(reqID, "", "", txStr, codes.FailedPrecondition, "site_not_provisioned", "site_slug", 0)
		}
		siteID = &sid
	}
	return sysID, siteID, nil
}

func upsertTalkgroupTx(ctx context.Context, tx pgx.Tx, systemID int64, tgNum int32, channelKey, alphaTag, desc, category string) (int64, error) {
	var tgID int64
	err := tx.QueryRow(ctx, `
		INSERT INTO talkgroups (system_id, talkgroup_num, channel_key, alpha_tag, description, category)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (system_id, channel_key, talkgroup_num) DO UPDATE SET
			alpha_tag = CASE WHEN talkgroups.alpha_tag = '' THEN EXCLUDED.alpha_tag ELSE talkgroups.alpha_tag END,
			description = CASE WHEN talkgroups.description = '' THEN EXCLUDED.description ELSE talkgroups.description END,
			category = CASE WHEN talkgroups.category = '' THEN EXCLUDED.category ELSE talkgroups.category END,
			updated_at = now()
		RETURNING id
	`, systemID, tgNum, channelKey, alphaTag, desc, category).Scan(&tgID)
	return tgID, err
}

func upsertUnitTx(ctx context.Context, tx pgx.Tx, systemID int64, sp *normalizedSpeaker, observedAt time.Time) (*int64, error) {
	if sp == nil {
		return nil, nil
	}
	var unitID int64
	var curAlias, curSource string
	var curObserved *time.Time
	err := tx.QueryRow(ctx, `
		SELECT id, alias, alias_source, alias_observed_at
		FROM units
		WHERE system_id = $1 AND identity_kind = $2 AND identity_value = $3
		FOR UPDATE
	`, systemID, sp.Kind, sp.Value).Scan(&unitID, &curAlias, &curSource, &curObserved)
	if errors.Is(err, pgx.ErrNoRows) {
		aliasSrc := "auto"
		var obs *time.Time
		if sp.Alias != "" {
			aliasSrc = sp.AliasSource
			obs = &observedAt
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO units (system_id, identity_kind, identity_value, alias, alias_source, alias_observed_at, first_seen_at, last_seen_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
			RETURNING id
		`, systemID, sp.Kind, sp.Value, sp.Alias, aliasSrc, obs, observedAt).Scan(&unitID)
		if err != nil {
			return nil, err
		}
		return &unitID, nil
	}
	if err != nil {
		return nil, err
	}

	newAlias := curAlias
	newSource := curSource
	newObs := curObserved
	if sp.Alias != "" {
		curP := aliasPrecedence(curSource)
		inP := aliasPrecedence(sp.AliasSource)
		if inP > curP || (inP == curP && (curObserved == nil || !observedAt.Before(*curObserved))) {
			newAlias = sp.Alias
			newSource = sp.AliasSource
			newObs = &observedAt
		}
	}

	_, err = tx.Exec(ctx, `
		UPDATE units
		SET alias = $2,
		    alias_source = $3,
		    alias_observed_at = $4,
		    first_seen_at = LEAST(first_seen_at, $5),
		    last_seen_at = GREATEST(last_seen_at, $5)
		WHERE id = $1
	`, unitID, newAlias, newSource, newObs, observedAt)
	if err != nil {
		return nil, err
	}
	return &unitID, nil
}

func updateTalkgroupClassificationTx(ctx context.Context, tx pgx.Tx, tgID int64) error {
	_, err := tx.Exec(ctx, `
		UPDATE talkgroups
		SET crypto_class = CASE
			WHEN (clear_call_count > 0 OR EXISTS (SELECT 1 FROM radio_events WHERE talkgroup_id = $1 AND clear_observed))
			     AND encrypted_event_count > 0 THEN 'mixed'
			WHEN clear_call_count > 0 OR EXISTS (SELECT 1 FROM radio_events WHERE talkgroup_id = $1 AND clear_observed) THEN 'clear'
			WHEN encrypted_event_count > 0 THEN 'encrypted'
			ELSE 'unknown'
		END,
		updated_at = now()
		WHERE id = $1
	`, tgID)
	return err
}

func (s *Server) commitCall(
	ctx context.Context,
	cred *CollectorCredential,
	connID uuid.UUID,
	reqID string,
	u *uploadState,
	wavInfo audio.WAVInfo,
) (*collectorv1.CallReceipt, *collectorv1.ServerFrame) {
	txStr := u.transmissionID.String()
	m := u.begin.Meta
	protoStr, _ := protocolToString(m.Protocol)

	sysID, siteID, rej := s.validateSystemAndSite(ctx, reqID, txStr, m.SystemSlug, m.SiteSlug, m.ChannelKey, protoStr)
	if rej != nil {
		return nil, rej
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Unavailable, "db_begin_failed", "", 2000)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", transmissionLockKey(cred.CollectorID, u.transmissionID)); err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Unavailable, "lock_failed", "", 2000)
	}

	active, err := verifyActiveConnectionTx(ctx, tx, cred.CollectorID, connID)
	if err != nil || !active {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Aborted, "connection_superseded", "", 1000)
	}

	// Re-check duplicates under transmission lock.
	var existingID uuid.UUID
	var existingFP []byte
	var existingAudio, existingSTT string
	err = tx.QueryRow(ctx, `
		SELECT id, ingest_fingerprint, audio_status, stt_status
		FROM calls WHERE collector_id = $1 AND transmission_id = $2
	`, cred.CollectorID, u.transmissionID).Scan(&existingID, &existingFP, &existingAudio, &existingSTT)
	if err == nil {
		if !bytes.Equal(existingFP, u.fingerprint) {
			return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.AlreadyExists, "idempotency_conflict", "", 0)
		}
		return &collectorv1.CallReceipt{
			TransmissionId: txStr,
			CallId:         existingID.String(),
			Duplicate:      true,
			AudioStatus:    audioStatusToProto(existingAudio),
			SttStatus:      sttStatusToProto(existingSTT),
		}, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Unavailable, "duplicate_check_failed", "", 2000)
	}

	// Check tombstones under transmission lock.
	err = tx.QueryRow(ctx, `
		SELECT call_id, ingest_fingerprint FROM call_tombstones WHERE collector_id = $1 AND transmission_id = $2
	`, cred.CollectorID, u.transmissionID).Scan(&existingID, &existingFP)
	if err == nil {
		if !bytes.Equal(existingFP, u.fingerprint) {
			return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.AlreadyExists, "idempotency_conflict", "", 0)
		}
		return &collectorv1.CallReceipt{
			TransmissionId: txStr,
			CallId:         existingID.String(),
			Duplicate:      true,
			Purged:         true,
		}, nil
	}

	tgID, err := upsertTalkgroupTx(ctx, tx, sysID, m.TalkgroupNum, m.ChannelKey, m.AlphaTag, m.Description, m.Category)
	if err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "upsert_talkgroup_failed", "", 2000)
	}

	// Check correlation against any existing radio_event for this (collector_id, transmission_id).
	var evID int64
	var evSysID, evTGID int64
	var evSiteID *int64
	var evProto string
	hasEvent := false
	err = tx.QueryRow(ctx, `
		SELECT id, system_id, site_id, talkgroup_id, protocol
		FROM radio_events
		WHERE collector_id = $1 AND transmission_id = $2
		FOR UPDATE
	`, cred.CollectorID, u.transmissionID).Scan(&evID, &evSysID, &evSiteID, &evTGID, &evProto)
	if err == nil {
		hasEvent = true
		if evSysID != sysID || evTGID != tgID || evProto != protoStr || !sameOptInt64(evSiteID, siteID) {
			return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.AlreadyExists, "identity_conflict", "", 0)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Unavailable, "event_correlation_failed", "", 2000)
	}

	startedAt := m.StartedAt.AsTime().UTC()
	endedAt := m.EndedAt.AsTime().UTC()

	// Build normalized turns list.
	type turnRow struct {
		idx         int32
		startMs     int32
		endMs       int32
		speaker     *normalizedSpeaker
		startedAt   time.Time
	}
	var turns []turnRow
	if len(m.Turns) == 0 {
		var sp *normalizedSpeaker
		if m.Speaker != nil {
			sp, _, _ = validateSpeaker(m.Speaker, "meta.speaker")
		}
		turns = []turnRow{{
			idx:       0,
			startMs:   0,
			endMs:     int32(wavInfo.DurationMs),
			speaker:   sp,
			startedAt: startedAt,
		}}
	} else {
		for _, t := range m.Turns {
			var sp *normalizedSpeaker
			if t.Speaker != nil {
				sp, _, _ = validateSpeaker(t.Speaker, "meta.turns")
			}
			turns = append(turns, turnRow{
				idx:       t.TurnIdx,
				startMs:   t.StartMs,
				endMs:     t.EndMs,
				speaker:   sp,
				startedAt: startedAt.Add(time.Duration(t.StartMs) * time.Millisecond),
			})
		}
	}

	var colorCode, ran, dgID, timeslot *int16
	if m.ColorCode != nil {
		v := int16(*m.ColorCode)
		colorCode = &v
	}
	if m.Ran != nil {
		v := int16(*m.Ran)
		ran = &v
	}
	if m.DgId != nil {
		v := int16(*m.DgId)
		dgID = &v
	}
	if m.Timeslot != nil {
		v := int16(*m.Timeslot)
		timeslot = &v
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO calls (
			id, transmission_id, ingest_fingerprint, system_id, talkgroup_id, collector_id,
			protocol, external_call_num, site_id, started_at, ended_at, freq_hz, freq_error_hz,
			emergency, color_code, ran, dg_id, timeslot, raw_duration_ms, turn_count,
			processing_generation, audio_status, stt_status
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11, $12, $13,
			$14, $15, $16, $17, $18, $19, $20,
			1, 'pending', 'pending'
		)
	`, u.callID, u.transmissionID, u.fingerprint, sysID, tgID, cred.CollectorID,
		protoStr, m.ExternalCallNum, siteID, startedAt, endedAt, m.FreqHz, m.FreqErrorHz,
		m.Emergency, colorCode, ran, dgID, timeslot, wavInfo.DurationMs, len(turns))
	if err != nil {
		s.logger.Error("insert call failed", "err", err)
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "insert_call_failed", "", 2000)
	}

	for _, t := range turns {
		unitID, err := upsertUnitTx(ctx, tx, sysID, t.speaker, t.startedAt)
		if err != nil {
			return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "upsert_unit_failed", "", 2000)
		}
		var obsAlias, aliasSrc string
		if t.speaker != nil {
			obsAlias = t.speaker.Alias
			aliasSrc = t.speaker.AliasSource
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO call_turns (
				call_id, system_id, talkgroup_id, turn_idx, observed_alias, alias_source,
				processing_generation, turn_started_at, unit_id, start_ms, end_ms, raw_duration_ms
			) VALUES ($1, $2, $3, $4, $5, $6, 1, $7, $8, $9, $10, $11)
		`, u.callID, sysID, tgID, t.idx, obsAlias, aliasSrc, t.startedAt, unitID, t.startMs, t.endMs, t.endMs-t.startMs)
		if err != nil {
			return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "insert_turn_failed", "", 2000)
		}
	}

	// Publish raw audio blob pointer and mark blob_uploads ledger row published.
	_, err = tx.Exec(ctx, `
		INSERT INTO audio_blobs (id, call_id, turn_id, variant, storage_backend, generation, dsp_version, is_current, object_key, content_type, size_bytes, sha256)
		VALUES ($1, $2, NULL, 'raw', $3, 1, '', true, $4, 'audio/wav', $5, $6)
	`, u.blobID, u.callID, u.backendID, u.objectKey, u.expectedSize, u.expectedSHA)
	if err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "insert_audio_blob_failed", "", 2000)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE blob_uploads
		SET state = 'published', blob_id = $2, updated_at = now()
		WHERE id = $1 AND state = 'writing' AND owner_token = $3 AND lease_expires_at > now()
	`, u.uploadLedgerID, u.blobID, connID)
	if err != nil || tag.RowsAffected() != 1 {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Aborted, "upload_ledger_expired", "", 1000)
	}

	// Link radio_event if already present.
	if hasEvent {
		if _, err := tx.Exec(ctx, `
			UPDATE radio_events SET call_id = $2, updated_at = now() WHERE id = $1
		`, evID, u.callID); err != nil {
			return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "link_event_failed", "", 2000)
		}
	}

	// Update talkgroup counters & classification.
	if _, err := tx.Exec(ctx, `
		UPDATE talkgroups
		SET clear_call_count = clear_call_count + 1,
		    last_call_at = GREATEST(COALESCE(last_call_at, $2), $2),
		    updated_at = now()
		WHERE id = $1
	`, tgID, startedAt); err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "update_talkgroup_failed", "", 2000)
	}
	if err := updateTalkgroupClassificationTx(ctx, tx, tgID); err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "update_talkgroup_class_failed", "", 2000)
	}

	// Enqueue audio_crop job transactionally.
	dedupeKey := fmt.Sprintf("audio_crop:%s:1", u.callID.String())
	if _, err := tx.Exec(ctx, `
		INSERT INTO processing_jobs (job_type, dedupe_key, call_id, priority, status, generation)
		VALUES ('audio_crop', $1, $2, 100, 'queued', 1)
		ON CONFLICT DO NOTHING
	`, dedupeKey, u.callID); err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "enqueue_crop_failed", "", 2000)
	}

	// Publish feed changes last in transaction.
	callIDCopy := u.callID
	changes := []db.FeedChange{
		{
			SystemID:    &sysID,
			TalkgroupID: &tgID,
			CallID:      &callIDCopy,
			EntityType:  "call",
			EntityID:    u.callID.String(),
			Operation:   "upsert",
		},
	}
	if hasEvent {
		changes = append(changes, db.FeedChange{
			SystemID:    &sysID,
			TalkgroupID: &tgID,
			CallID:      &callIDCopy,
			EntityType:  "radio_event",
			EntityID:    fmt.Sprintf("%d", evID),
			Operation:   "remove",
		})
	}
	if err := db.PublishFeedChanges(ctx, tx, changes...); err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Internal, "publish_feed_failed", "", 2000)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, makeRejection(reqID, u.uploadID, "", txStr, codes.Unavailable, "commit_failed", "", 2000)
	}

	return &collectorv1.CallReceipt{
		TransmissionId: txStr,
		CallId:         u.callID.String(),
		Duplicate:      false,
		AudioStatus:    collectorv1.AudioStatus_AUDIO_STATUS_PENDING,
		SttStatus:      collectorv1.SttStatus_STT_STATUS_PENDING,
	}, nil
}

func (s *Server) handleEventBatch(
	ctx context.Context,
	cred *CollectorCredential,
	connID uuid.UUID,
	reqID string,
	batch *collectorv1.EventBatch,
) *collectorv1.ServerFrame {
	if batch == nil || len(batch.Events) == 0 || len(batch.Events) > 500 {
		return makeRejection(reqID, "", batch.GetBatchId(), "", codes.InvalidArgument, "invalid_batch_size", "events", 0)
	}
	if _, err := validateUUID(batch.BatchId); err != nil {
		return makeRejection(reqID, "", batch.BatchId, "", codes.InvalidArgument, "invalid_batch_id", "batch_id", 0)
	}

	// Validate all events and ensure unique transmission_id within batch.
	type parsedEvent struct {
		idx         int
		ev          *collectorv1.EventSnapshot
		txID        uuid.UUID
		protoStr    string
		stateStr    string
		speaker     *normalizedSpeaker
		fingerprint []byte
		sysID       int64
		siteID      *int64
	}
	seenTx := make(map[uuid.UUID]struct{}, len(batch.Events))
	parsed := make([]parsedEvent, 0, len(batch.Events))

	for i, ev := range batch.Events {
		prefix := fmt.Sprintf("events[%d]", i)
		txID, err := validateUUID(ev.TransmissionId)
		if err != nil {
			return makeRejection(reqID, "", batch.BatchId, ev.TransmissionId, codes.InvalidArgument, "invalid_transmission_id", prefix+".transmission_id", 0)
		}
		if _, dup := seenTx[txID]; dup {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "duplicate_transmission_in_batch", prefix+".transmission_id", 0)
		}
		seenTx[txID] = struct{}{}

		if ev.Revision <= 0 {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "invalid_revision", prefix+".revision", 0)
		}
		if !cred.AllowsSystem(ev.SystemSlug) {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.PermissionDenied, "system_not_allowed", prefix+".system_slug", 0)
		}
		protoStr, ok := protocolToString(ev.Protocol)
		if !ok {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "invalid_protocol", prefix+".protocol", 0)
		}
		stateStr, ok := captureStateToString(ev.CaptureState)
		if !ok {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "invalid_capture_state", prefix+".capture_state", 0)
		}
		if ev.OccurredAt == nil {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "missing_occurred_at", prefix+".occurred_at", 0)
		}
		if ev.FreqHz <= 0 {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "invalid_freq_hz", prefix+".freq_hz", 0)
		}
		if ev.TalkgroupNum < 0 {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "invalid_talkgroup_num", prefix+".talkgroup_num", 0)
		}
		if stateStr != "observing" {
			if ev.EndedAt == nil || !ev.EndedAt.AsTime().After(ev.OccurredAt.AsTime()) {
				return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "ended_at_required_for_terminal_state", prefix+".ended_at", 0)
			}
		} else if ev.EndedAt != nil && !ev.EndedAt.AsTime().After(ev.OccurredAt.AsTime()) {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "invalid_ended_at", prefix+".ended_at", 0)
		}
		if len(ev.EncryptionAlg) > 64 || len(ev.EncryptionKeyId) > 64 {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, "encryption_field_too_long", prefix, 0)
		}
		if fp, err := validateProtocolFields(protoStr, ev.ColorCode, ev.Ran, ev.DgId, ev.Timeslot, prefix); err != nil {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, err.Error(), fp, 0)
		}
		sp, fp, err := validateSpeaker(ev.Speaker, prefix+".speaker")
		if err != nil {
			return makeRejection(reqID, "", batch.BatchId, txID.String(), codes.InvalidArgument, err.Error(), fp, 0)
		}

		sysID, siteID, rej := s.validateSystemAndSite(ctx, reqID, txID.String(), ev.SystemSlug, ev.SiteSlug, ev.ChannelKey, protoStr)
		if rej != nil {
			rej.GetRejection().BatchId = batch.BatchId
			return rej
		}

		parsed = append(parsed, parsedEvent{
			idx:         i,
			ev:          ev,
			txID:        txID,
			protoStr:    protoStr,
			stateStr:    stateStr,
			speaker:     sp,
			fingerprint: computeEventFingerprint(ev),
			sysID:       sysID,
			siteID:      siteID,
		})
	}

	// Sort transmission lock keys to prevent deadlocks across concurrent batches.
	lockKeys := make([]int64, len(parsed))
	for i, p := range parsed {
		lockKeys[i] = transmissionLockKey(cred.CollectorID, p.txID)
	}
	sort.Slice(lockKeys, func(i, j int) bool { return lockKeys[i] < lockKeys[j] })

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return makeRejection(reqID, "", batch.BatchId, "", codes.Unavailable, "db_begin_failed", "", 2000)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, lk := range lockKeys {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", lk); err != nil {
			return makeRejection(reqID, "", batch.BatchId, "", codes.Unavailable, "lock_failed", "", 2000)
		}
	}

	active, err := verifyActiveConnectionTx(ctx, tx, cred.CollectorID, connID)
	if err != nil || !active {
		return makeRejection(reqID, "", batch.BatchId, "", codes.Aborted, "connection_superseded", "", 1000)
	}

	var accepted, duplicates, stale int32
	var feedChanges []db.FeedChange

	for _, p := range parsed {
		ev := p.ev
		txStr := p.txID.String()
		occurredAt := ev.OccurredAt.AsTime().UTC()
		var endedAt *time.Time
		if ev.EndedAt != nil {
			t := ev.EndedAt.AsTime().UTC()
			endedAt = &t
		}

		// Check event tombstones.
		var tombRev int64
		var tombFP []byte
		err := tx.QueryRow(ctx, `
			SELECT revision, snapshot_fingerprint FROM radio_event_tombstones
			WHERE collector_id = $1 AND transmission_id = $2
		`, cred.CollectorID, p.txID).Scan(&tombRev, &tombFP)
		if err == nil {
			if ev.Revision < tombRev {
				stale++
				continue
			}
			if ev.Revision == tombRev {
				if !bytes.Equal(tombFP, p.fingerprint) {
					return makeRejection(reqID, "", batch.BatchId, txStr, codes.AlreadyExists, "revision_conflict", fmt.Sprintf("events[%d]", p.idx), 0)
				}
				duplicates++
				continue
			}
			_, _ = tx.Exec(ctx, `
				UPDATE radio_event_tombstones SET revision = $3, snapshot_fingerprint = $4
				WHERE collector_id = $1 AND transmission_id = $2
			`, cred.CollectorID, p.txID, ev.Revision, p.fingerprint)
			accepted++
			continue
		}

		tgID, err := upsertTalkgroupTx(ctx, tx, p.sysID, ev.TalkgroupNum, ev.ChannelKey, "", "", "")
		if err != nil {
			return makeRejection(reqID, "", batch.BatchId, txStr, codes.Internal, "upsert_talkgroup_failed", "", 2000)
		}

		unitID, err := upsertUnitTx(ctx, tx, p.sysID, p.speaker, occurredAt)
		if err != nil {
			return makeRejection(reqID, "", batch.BatchId, txStr, codes.Internal, "upsert_unit_failed", "", 2000)
		}

		// Correlate with existing call if any.
		var linkedCallID *uuid.UUID
		var cID uuid.UUID
		var cSysID, cTGID int64
		var cSiteID *int64
		var cProto string
		err = tx.QueryRow(ctx, `
			SELECT id, system_id, site_id, talkgroup_id, protocol
			FROM calls WHERE collector_id = $1 AND transmission_id = $2
		`, cred.CollectorID, p.txID).Scan(&cID, &cSysID, &cSiteID, &cTGID, &cProto)
		if err == nil {
			if cSysID != p.sysID || cTGID != tgID || cProto != p.protoStr || !sameOptInt64(cSiteID, p.siteID) {
				return makeRejection(reqID, "", batch.BatchId, txStr, codes.AlreadyExists, "identity_conflict", fmt.Sprintf("events[%d]", p.idx), 0)
			}
			linkedCallID = &cID
		}

		var colorCode, ran, dgID, timeslot *int16
		if ev.ColorCode != nil {
			v := int16(*ev.ColorCode)
			colorCode = &v
		}
		if ev.Ran != nil {
			v := int16(*ev.Ran)
			ran = &v
		}
		if ev.DgId != nil {
			v := int16(*ev.DgId)
			dgID = &v
		}
		if ev.Timeslot != nil {
			v := int16(*ev.Timeslot)
			timeslot = &v
		}

		// Check existing radio_event.
		var curID, curRev, curSysID, curTGID int64
		var curSiteID *int64
		var curProto, curState string
		var curOcc time.Time
		var curClear, curEnc bool
		var curFP []byte
		err = tx.QueryRow(ctx, `
			SELECT id, revision, snapshot_fingerprint, system_id, site_id, talkgroup_id, protocol, occurred_at, clear_observed, encrypted_observed, capture_state
			FROM radio_events
			WHERE collector_id = $1 AND transmission_id = $2
			FOR UPDATE
		`, cred.CollectorID, p.txID).Scan(&curID, &curRev, &curFP, &curSysID, &curSiteID, &curTGID, &curProto, &curOcc, &curClear, &curEnc, &curState)

		if errors.Is(err, pgx.ErrNoRows) {
			var newEvID int64
			err = tx.QueryRow(ctx, `
				INSERT INTO radio_events (
					transmission_id, revision, snapshot_fingerprint, site_id, system_id, talkgroup_id,
					unit_id, call_id, collector_id, protocol, occurred_at, external_call_num,
					freq_hz, in_window, clear_observed, encrypted_observed, recording_expected,
					capture_state, ended_at, color_code, ran, dg_id, timeslot,
					encryption_alg, encryption_key_id
				) VALUES (
					$1, $2, $3, $4, $5, $6,
					$7, $8, $9, $10, $11, $12,
					$13, $14, $15, $16, $17,
					$18, $19, $20, $21, $22, $23,
					$24, $25
				) RETURNING id
			`, p.txID, ev.Revision, p.fingerprint, p.siteID, p.sysID, tgID,
				unitID, linkedCallID, cred.CollectorID, p.protoStr, occurredAt, ev.ExternalCallNum,
				ev.FreqHz, ev.InWindow, ev.ClearObserved, ev.EncryptedObserved, ev.RecordingExpected,
				p.stateStr, endedAt, colorCode, ran, dgID, timeslot,
				ev.EncryptionAlg, ev.EncryptionKeyId).Scan(&newEvID)
			if err != nil {
				return makeRejection(reqID, "", batch.BatchId, txStr, codes.Internal, "insert_event_failed", "", 2000)
			}
			if ev.EncryptedObserved {
				_, _ = tx.Exec(ctx, "UPDATE talkgroups SET encrypted_event_count = encrypted_event_count + 1, updated_at = now() WHERE id = $1", tgID)
			}
			_ = updateTalkgroupClassificationTx(ctx, tx, tgID)
			accepted++
			sysCopy := p.sysID
			tgCopy := tgID
			feedChanges = append(feedChanges, db.FeedChange{
				SystemID:    &sysCopy,
				TalkgroupID: &tgCopy,
				EntityType:  "radio_event",
				EntityID:    fmt.Sprintf("%d", newEvID),
				Operation:   "upsert",
			})
			continue
		}
		if err != nil {
			return makeRejection(reqID, "", batch.BatchId, txStr, codes.Unavailable, "read_event_failed", "", 2000)
		}

		if ev.Revision < curRev {
			stale++
			continue
		}
		if ev.Revision == curRev {
			if !bytes.Equal(curFP, p.fingerprint) {
				return makeRejection(reqID, "", batch.BatchId, txStr, codes.AlreadyExists, "revision_conflict", fmt.Sprintf("events[%d]", p.idx), 0)
			}
			duplicates++
			continue
		}

		// Higher revision: validate immutability and monotonic transitions.
		if curSysID != p.sysID || curTGID != tgID || curProto != p.protoStr || !sameOptInt64(curSiteID, p.siteID) || !curOcc.Equal(occurredAt) {
			return makeRejection(reqID, "", batch.BatchId, txStr, codes.InvalidArgument, "immutable_event_field_changed", fmt.Sprintf("events[%d]", p.idx), 0)
		}
		if (curClear && !ev.ClearObserved) || (curEnc && !ev.EncryptedObserved) {
			return makeRejection(reqID, "", batch.BatchId, txStr, codes.InvalidArgument, "evidence_cannot_regress", fmt.Sprintf("events[%d]", p.idx), 0)
		}
		if curState != "observing" && p.stateStr == "observing" {
			return makeRejection(reqID, "", batch.BatchId, txStr, codes.InvalidArgument, "terminal_state_cannot_revert", fmt.Sprintf("events[%d].capture_state", p.idx), 0)
		}

		_, err = tx.Exec(ctx, `
			UPDATE radio_events
			SET revision = $2,
			    snapshot_fingerprint = $3,
			    unit_id = COALESCE($4, unit_id),
			    call_id = COALESCE($5, call_id),
			    freq_hz = $6,
			    in_window = $7,
			    clear_observed = $8,
			    encrypted_observed = $9,
			    recording_expected = $10,
			    capture_state = $11,
			    ended_at = $12,
			    encryption_alg = CASE WHEN $13 <> '' THEN $13 ELSE encryption_alg END,
			    encryption_key_id = CASE WHEN $14 <> '' THEN $14 ELSE encryption_key_id END,
			    updated_at = now()
			WHERE id = $1
		`, curID, ev.Revision, p.fingerprint, unitID, linkedCallID, ev.FreqHz, ev.InWindow,
			ev.ClearObserved, ev.EncryptedObserved, ev.RecordingExpected, p.stateStr, endedAt,
			ev.EncryptionAlg, ev.EncryptionKeyId)
		if err != nil {
			return makeRejection(reqID, "", batch.BatchId, txStr, codes.Internal, "update_event_failed", "", 2000)
		}

		if !curEnc && ev.EncryptedObserved {
			_, _ = tx.Exec(ctx, "UPDATE talkgroups SET encrypted_event_count = encrypted_event_count + 1, updated_at = now() WHERE id = $1", tgID)
		}
		_ = updateTalkgroupClassificationTx(ctx, tx, tgID)
		accepted++
		sysCopy := p.sysID
		tgCopy := tgID
		feedChanges = append(feedChanges, db.FeedChange{
			SystemID:    &sysCopy,
			TalkgroupID: &tgCopy,
			EntityType:  "radio_event",
			EntityID:    fmt.Sprintf("%d", curID),
			Operation:   "upsert",
		})
	}

	if err := db.PublishFeedChanges(ctx, tx, feedChanges...); err != nil {
		return makeRejection(reqID, "", batch.BatchId, "", codes.Internal, "publish_feed_failed", "", 2000)
	}
	if err := tx.Commit(ctx); err != nil {
		return makeRejection(reqID, "", batch.BatchId, "", codes.Unavailable, "commit_failed", "", 2000)
	}
	if len(feedChanges) > 0 {
		db.NotifyFeedWake(ctx, s.pool)
	}

	return &collectorv1.ServerFrame{
		RequestId: reqID,
		Body: &collectorv1.ServerFrame_EventReceipt{
			EventReceipt: &collectorv1.EventReceipt{
				BatchId:    batch.BatchId,
				Accepted:   accepted,
				Duplicates: duplicates,
				Stale:      stale,
			},
		},
	}
}

func (s *Server) handleHeartbeat(
	ctx context.Context,
	cred *CollectorCredential,
	connID, sessionID uuid.UUID,
	reqID string,
	hb *collectorv1.Heartbeat,
) (*collectorv1.HeartbeatReceipt, *collectorv1.ServerFrame) {
	if hb == nil {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "missing_heartbeat", "", 0)
	}
	if hb.Sequence <= 0 {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_sequence", "sequence", 0)
	}
	statusStr, ok := collectorStatusToString(hb.Status)
	if !ok {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_status", "status", 0)
	}
	typeStr, ok := collectorTypeToString(hb.CollectorType)
	if !ok {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_collector_type", "collector_type", 0)
	}
	modeStr, ok := collectorModeToString(hb.Mode)
	if !ok {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_mode", "mode", 0)
	}
	if hb.Name == "" || hb.Host == "" || hb.Device == "" {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "missing_identity_fields", "", 0)
	}
	if hb.RfWindow == nil || hb.RfWindow.CenterHz <= 0 || hb.RfWindow.SampleRateHz <= 0 ||
		hb.RfWindow.MinHz <= 0 || hb.RfWindow.MaxHz <= hb.RfWindow.MinHz {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_rf_window", "rf_window", 0)
	}
	if len(hb.Memberships) > 128 {
		return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "too_many_memberships", "memberships", 0)
	}

	// Validate memberships & merge by system_id -> per-site channel list.
	type channelJSON struct {
		FreqHz int64  `json:"freq_hz"`
		Role   string `json:"role"`
		State  string `json:"state"`
	}
	type siteChannelsJSON struct {
		SiteSlug string        `json:"site_slug"`
		Channels []channelJSON `json:"channels"`
	}
	mergedSystems := make(map[int64][]siteChannelsJSON)
	seenPairs := make(map[string]struct{})
	totalChannels := 0

	for i, mem := range hb.Memberships {
		if !cred.AllowsSystem(mem.SystemSlug) {
			return nil, makeRejection(reqID, "", "", "", codes.PermissionDenied, "system_not_allowed", fmt.Sprintf("memberships[%d].system_slug", i), 0)
		}
		pairKey := mem.SystemSlug + "|" + mem.SiteSlug
		if _, dup := seenPairs[pairKey]; dup {
			return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "duplicate_membership", fmt.Sprintf("memberships[%d]", i), 0)
		}
		seenPairs[pairKey] = struct{}{}

		var sysID int64
		var sysKind string
		if err := s.pool.QueryRow(ctx, "SELECT id, system_kind FROM systems WHERE slug = $1", mem.SystemSlug).Scan(&sysID, &sysKind); err != nil {
			return nil, makeRejection(reqID, "", "", "", codes.FailedPrecondition, "system_not_provisioned", fmt.Sprintf("memberships[%d].system_slug", i), 0)
		}
		if sysKind == "trunked" && mem.SiteSlug == "" {
			return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "site_slug_required", fmt.Sprintf("memberships[%d].site_slug", i), 0)
		}
		if mem.SiteSlug != "" {
			var exists bool
			if err := s.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sites WHERE system_id = $1 AND slug = $2)", sysID, mem.SiteSlug).Scan(&exists); err != nil || !exists {
				return nil, makeRejection(reqID, "", "", "", codes.FailedPrecondition, "site_not_provisioned", fmt.Sprintf("memberships[%d].site_slug", i), 0)
			}
		}

		chs := make([]channelJSON, 0, len(mem.Channels))
		for j, ch := range mem.Channels {
			totalChannels++
			if totalChannels > 1024 {
				return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "too_many_channels", "memberships", 0)
			}
			if ch.FreqHz <= 0 {
				return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_channel_freq", fmt.Sprintf("memberships[%d].channels[%d].freq_hz", i, j), 0)
			}
			roleStr, ok := channelRoleToString(ch.Role)
			if !ok {
				return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_channel_role", fmt.Sprintf("memberships[%d].channels[%d].role", i, j), 0)
			}
			stStr, ok := channelStateToString(ch.State)
			if !ok {
				return nil, makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_channel_state", fmt.Sprintf("memberships[%d].channels[%d].state", i, j), 0)
			}
			chs = append(chs, channelJSON{FreqHz: ch.FreqHz, Role: roleStr, State: stStr})
		}
		mergedSystems[sysID] = append(mergedSystems[sysID], siteChannelsJSON{
			SiteSlug: mem.SiteSlug,
			Channels: chs,
		})
	}

	outboxMap := map[string]any{}
	if om := hb.OutboxMetrics; om != nil {
		outboxMap["pending_calls"] = om.PendingCalls
		outboxMap["pending_events"] = om.PendingEvents
		outboxMap["bytes"] = om.Bytes
		outboxMap["disk_free_bytes"] = om.DiskFreeBytes
		outboxMap["dropped_items"] = om.DroppedItems
		outboxMap["quarantined_items"] = om.QuarantinedItems
		if om.OldestPendingAt != nil {
			outboxMap["oldest_pending_at"] = om.OldestPendingAt.AsTime().UTC().Format(time.RFC3339)
		}
	}
	outboxJSON, _ := json.Marshal(outboxMap)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, makeRejection(reqID, "", "", "", codes.Unavailable, "db_begin_failed", "", 2000)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	active, err := verifyActiveConnectionTx(ctx, tx, cred.CollectorID, connID)
	if err != nil || !active {
		return nil, makeRejection(reqID, "", "", "", codes.Aborted, "connection_superseded", "", 1000)
	}

	var curSess *uuid.UUID
	var curSeq int64
	if err := tx.QueryRow(ctx, "SELECT session_id, heartbeat_sequence FROM collectors WHERE id = $1 FOR UPDATE", cred.CollectorID).Scan(&curSess, &curSeq); err != nil {
		return nil, makeRejection(reqID, "", "", "", codes.FailedPrecondition, "collector_not_provisioned", "", 0)
	}

	if curSess != nil {
		cmp := bytes.Compare(sessionID[:], (*curSess)[:])
		if cmp < 0 || (cmp == 0 && hb.Sequence <= curSeq) {
			return &collectorv1.HeartbeatReceipt{Sequence: hb.Sequence, Accepted: false}, nil
		}
	}

	_, err = tx.Exec(ctx, `
		UPDATE collectors
		SET name = $2,
		    host = $3,
		    device = $4,
		    collector_type = $5,
		    mode = $6,
		    center_hz = $7,
		    sample_rate_hz = $8,
		    min_hz = $9,
		    max_hz = $10,
		    profile_name = $11,
		    status = $12,
		    last_heartbeat_at = now(),
		    session_id = $13,
		    heartbeat_sequence = $14,
		    outbox_metrics = $15,
		    updated_at = now()
		WHERE id = $1
	`, cred.CollectorID, hb.Name, hb.Host, hb.Device, typeStr, modeStr,
		hb.RfWindow.CenterHz, hb.RfWindow.SampleRateHz, hb.RfWindow.MinHz, hb.RfWindow.MaxHz,
		hb.ProfileName, statusStr, sessionID, hb.Sequence, outboxJSON)
	if err != nil {
		return nil, makeRejection(reqID, "", "", "", codes.Internal, "update_collector_failed", "", 2000)
	}

	// Replace current memberships cleanly.
	if _, err := tx.Exec(ctx, "DELETE FROM collector_systems WHERE collector_id = $1", cred.CollectorID); err != nil {
		return nil, makeRejection(reqID, "", "", "", codes.Internal, "clear_memberships_failed", "", 2000)
	}
	for sysID, siteChs := range mergedSystems {
		b, _ := json.Marshal(siteChs)
		if _, err := tx.Exec(ctx, `
			INSERT INTO collector_systems (collector_id, system_id, channels, updated_at)
			VALUES ($1, $2, $3, now())
		`, cred.CollectorID, sysID, b); err != nil {
			return nil, makeRejection(reqID, "", "", "", codes.Internal, "insert_membership_failed", "", 2000)
		}
	}

	colIDCopy := cred.CollectorID
	if err := db.PublishFeedChanges(ctx, tx, db.FeedChange{
		CollectorID: &colIDCopy,
		EntityType:  "collector",
		EntityID:    cred.CollectorID,
		Operation:   "upsert",
	}); err != nil {
		return nil, makeRejection(reqID, "", "", "", codes.Internal, "publish_feed_failed", "", 2000)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, makeRejection(reqID, "", "", "", codes.Unavailable, "commit_failed", "", 2000)
	}
	db.NotifyFeedWake(ctx, s.pool)

	return &collectorv1.HeartbeatReceipt{Sequence: hb.Sequence, Accepted: true}, nil
}

func (s *Server) handleUpdateAck(ctx context.Context, collectorID, reqID string, ack *collectorv1.UpdateAck, maxSent int64) *collectorv1.ServerFrame {
	if ack == nil || ack.ThroughSequence < 0 {
		return makeRejection(reqID, "", "", "", codes.InvalidArgument, "invalid_update_ack", "through_sequence", 0)
	}
	if ack.ThroughSequence > maxSent {
		return makeRejection(reqID, "", "", "", codes.InvalidArgument, "ack_exceeds_sent_sequence", "through_sequence", 0)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return makeRejection(reqID, "", "", "", codes.Unavailable, "db_begin_failed", "", 2000)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		UPDATE collector_update_cursors
		SET acked_sequence = GREATEST(acked_sequence, $2), updated_at = now()
		WHERE collector_id = $1
	`, collectorID, ack.ThroughSequence)
	if err != nil {
		return makeRejection(reqID, "", "", "", codes.Internal, "update_ack_failed", "", 2000)
	}
	_, err = tx.Exec(ctx, `
		DELETE FROM collector_updates
		WHERE collector_id = $1 AND update_sequence <= $2
	`, collectorID, ack.ThroughSequence)
	if err != nil {
		return makeRejection(reqID, "", "", "", codes.Internal, "gc_updates_failed", "", 2000)
	}
	if err := tx.Commit(ctx); err != nil {
		return makeRejection(reqID, "", "", "", codes.Unavailable, "commit_failed", "", 2000)
	}
	return nil
}

func sameOptInt64(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
