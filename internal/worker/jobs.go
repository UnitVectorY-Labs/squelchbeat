package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/audio"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/db"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/storage"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
)

func (w *Worker) handleAudioCrop(ctx context.Context, job *Job) error {
	if job.CallID == nil {
		return &permanentJobError{msg: "audio_crop job missing call_id"}
	}
	callID := *job.CallID

	// 1. Read call metadata, raw blob locator, and turns (short read outside tx).
	var systemID, talkgroupID int64
	var systemSlug, collectorID string
	var transmissionID uuid.UUID
	var startedAt time.Time
	var callGen int64
	var rawBackend, rawKey string
	err := w.pool.QueryRow(ctx, `
		SELECT c.system_id, s.slug, c.talkgroup_id, c.collector_id, c.transmission_id,
		       c.started_at, c.processing_generation, b.storage_backend, b.object_key
		FROM calls c
		JOIN systems s ON s.id = c.system_id
		JOIN audio_blobs b ON b.call_id = c.id AND b.variant = 'raw' AND b.is_current AND b.expired_at IS NULL
		WHERE c.id = $1
	`, callID).Scan(&systemID, &systemSlug, &talkgroupID, &collectorID, &transmissionID, &startedAt, &callGen, &rawBackend, &rawKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return &permanentJobError{msg: "call or raw audio blob not found"}
	}
	if err != nil {
		return err
	}
	if callGen != job.Generation {
		// Superseded generation: complete job cleanly without publishing.
		return w.completeObsoleteJob(ctx, job)
	}

	type turnSpec struct {
		id         int64
		turnIdx    int
		startMs    int
		endMs      int
		turnStart  time.Time
		generation int64
	}
	rows, err := w.pool.Query(ctx, `
		SELECT id, turn_idx, start_ms, end_ms, turn_started_at, processing_generation
		FROM call_turns
		WHERE call_id = $1
		ORDER BY turn_idx ASC
	`, callID)
	if err != nil {
		return err
	}
	var turns []turnSpec
	for rows.Next() {
		var ts turnSpec
		if err := rows.Scan(&ts.id, &ts.turnIdx, &ts.startMs, &ts.endMs, &ts.turnStart, &ts.generation); err != nil {
			rows.Close()
			return err
		}
		turns = append(turns, ts)
	}
	rows.Close()

	// 2. Download and decode raw WAV.
	rawStore, err := w.stores.Get(rawBackend)
	if err != nil {
		return err
	}
	rc, _, err := rawStore.Open(ctx, rawKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return &permanentJobError{msg: "raw audio object missing in storage"}
		}
		return err
	}
	rawBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return err
	}

	wavData, wavInfo, err := audio.DecodePCM16WAV(rawBytes)
	if err != nil {
		return &permanentJobError{msg: "invalid raw wav: " + err.Error()}
	}

	// 3. Run call-level and per-turn DSP.
	callCrop, callSamples := audio.CropAndCondition(wavData.SampleRate, wavData.Samples, audio.CallMinCroppedMs)

	type uploadedBlob struct {
		blobID    uuid.UUID
		ledgerID  uuid.UUID
		turnID    *int64
		variant   string
		objectKey string
		sizeBytes int64
		sha256    []byte
	}
	type turnOutcome struct {
		spec      turnSpec
		crop      audio.CropResult
		blob      *uploadedBlob
		shareCall bool
	}

	backendID := w.stores.DefaultID()
	destStore := w.stores.Default()
	uploadBlob := func(variant string, turnID *int64, wavBytes []byte) (*uploadedBlob, error) {
		blobID := uuid.Must(uuid.NewV7())
		ledgerID := uuid.Must(uuid.NewV7())
		key := storage.CallObjectKey(systemSlug, startedAt, callID.String(), blobID.String())
		sum := sha256.Sum256(wavBytes)

		if _, err := w.pool.Exec(ctx, `
			INSERT INTO blob_uploads (id, storage_backend, object_key, size_bytes, sha256, owner_token, lease_expires_at, state)
			VALUES ($1, $2, $3, $4, $5, $6, now() + interval '5 minutes', 'writing')
		`, ledgerID, backendID, key, int64(len(wavBytes)), sum[:], job.LeaseToken); err != nil {
			return nil, err
		}
		if err := destStore.Put(ctx, key, bytes.NewReader(wavBytes), int64(len(wavBytes)), "audio/wav"); err != nil {
			return nil, err
		}
		return &uploadedBlob{
			blobID:    blobID,
			ledgerID:  ledgerID,
			turnID:    turnID,
			variant:   variant,
			objectKey: key,
			sizeBytes: int64(len(wavBytes)),
			sha256:    sum[:],
		}, nil
	}

	var callCroppedBlob *uploadedBlob
	if !callCrop.IsDeadAir && len(callSamples) > 0 {
		wavOut := audio.EncodePCM16WAV(wavData.SampleRate, callSamples)
		callCroppedBlob, err = uploadBlob("cropped", nil, wavOut)
		if err != nil {
			return err
		}
	}

	outcomes := make([]turnOutcome, 0, len(turns))
	anyPlayableTurn := false

	for _, ts := range turns {
		fullCoverageSingle := len(turns) == 1 && ts.startMs == 0 && ts.endMs >= wavInfo.DurationMs-20
		if fullCoverageSingle {
			o := turnOutcome{spec: ts, crop: callCrop, shareCall: !callCrop.IsDeadAir}
			if !callCrop.IsDeadAir {
				anyPlayableTurn = true
			}
			outcomes = append(outcomes, o)
			continue
		}

		tCrop, tSamples := audio.SliceAndCondition(wavData, ts.startMs, ts.endMs, audio.TurnMinCroppedMs)
		o := turnOutcome{spec: ts, crop: tCrop}
		if !tCrop.IsDeadAir && len(tSamples) > 0 {
			anyPlayableTurn = true
			wavOut := audio.EncodePCM16WAV(wavData.SampleRate, tSamples)
			tid := ts.id
			b, err := uploadBlob("turn", &tid, wavOut)
			if err != nil {
				return err
			}
			o.blob = b
		}
		outcomes = append(outcomes, o)
	}

	// 4. Publish atomically under parent -> job -> ledger -> feed lock order.
	tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock parent call and verify generation.
	var curGen int64
	if err := tx.QueryRow(ctx, "SELECT processing_generation FROM calls WHERE id = $1 FOR UPDATE", callID).Scan(&curGen); err != nil {
		return err
	}
	if curGen != job.Generation {
		return w.completeObsoleteJobTx(ctx, tx, job)
	}

	// Verify job lease token is still active.
	tag, err := tx.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'done', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased' AND lease_expires_at > now()
	`, job.ID, job.LeaseToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("job lease expired before publication")
	}

	callAudioStatus := "done"
	callSTTStatus := "pending"
	callIsDead := false
	if !anyPlayableTurn {
		callAudioStatus = "dead_air"
		callSTTStatus = "skipped_dead_air"
		callIsDead = true
	}

	// Demote previous cropped/turn blobs for this call if reprocessing.
	if _, err := tx.Exec(ctx, `
		UPDATE audio_blobs SET is_current = false
		WHERE call_id = $1 AND variant IN ('cropped', 'turn') AND is_current
	`, callID); err != nil {
		return err
	}

	publishBlobTx := func(ub *uploadedBlob) error {
		if ub == nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO audio_blobs (id, call_id, turn_id, variant, storage_backend, generation, dsp_version, is_current, object_key, content_type, size_bytes, sha256)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8, 'audio/wav', $9, $10)
		`, ub.blobID, callID, ub.turnID, ub.variant, backendID, job.Generation, audio.DSPVersion, ub.objectKey, ub.sizeBytes, ub.sha256); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE blob_uploads SET state = 'published', blob_id = $2, updated_at = now()
			WHERE id = $1 AND owner_token = $3 AND state = 'writing'
		`, ub.ledgerID, ub.blobID, job.LeaseToken)
		return err
	}

	if err := publishBlobTx(callCroppedBlob); err != nil {
		return err
	}

	for _, o := range outcomes {
		if err := publishBlobTx(o.blob); err != nil {
			return err
		}
		turnSTT := "pending"
		if o.crop.IsDeadAir {
			turnSTT = "skipped_dead_air"
		}
		if _, err := tx.Exec(ctx, `
			UPDATE call_turns
			SET raw_duration_ms = $2,
			    cropped_duration_ms = $3,
			    rms_db = $4,
			    is_dead_air = $5,
			    stt_status = $6
			WHERE id = $1
		`, o.spec.id, o.crop.RawDurationMs, o.crop.CroppedDurationMs, o.crop.RmsDB, o.crop.IsDeadAir, turnSTT); err != nil {
			return err
		}

		if !o.crop.IsDeadAir {
			dedupeKey := fmt.Sprintf("stt_transcribe:%d:%d", o.spec.id, o.spec.generation)
			if _, err := tx.Exec(ctx, `
				INSERT INTO processing_jobs (job_type, dedupe_key, call_id, turn_id, priority, status, generation)
				VALUES ('stt_transcribe', $1, $2, $3, $4, 'queued', $5)
				ON CONFLICT DO NOTHING
			`, dedupeKey, callID, o.spec.id, job.Priority, o.spec.generation); err != nil {
				return err
			}
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE calls
		SET raw_duration_ms = $2,
		    cropped_duration_ms = $3,
		    dead_air_removed_ms = $4,
		    speech_segments = $5,
		    rms_db = $6,
		    peak_db = $7,
		    is_dead_air = $8,
		    dsp_version = $9,
		    audio_status = $10,
		    stt_status = $11
		WHERE id = $1
	`, callID, callCrop.RawDurationMs, callCrop.CroppedDurationMs, callCrop.DeadAirRemovedMs,
		callCrop.SpeechSegments, callCrop.RmsDB, callCrop.PeakDB, callIsDead, audio.DSPVersion,
		callAudioStatus, callSTTStatus); err != nil {
		return err
	}

	// Set raw audio retention deadline if configured (> 0 days).
	if w.cfg.RawRetentionDays > 0 {
		_, _ = tx.Exec(ctx, `
			UPDATE audio_blobs
			SET expires_at = now() + $2::interval
			WHERE call_id = $1 AND variant = 'raw' AND is_current AND expires_at IS NULL
		`, callID, fmt.Sprintf("%d days", w.cfg.RawRetentionDays))
	}

	// Enqueue reverse CallUpdate to originating collector.
	if err := enqueueCollectorUpdateTx(ctx, tx, collectorID, transmissionID, callID, &collectorv1.CallResult{
		TransmissionId:  transmissionID.String(),
		CallId:          callID.String(),
		AudioGeneration: job.Generation,
		AudioStatus:     toProtoAudioStatus(callAudioStatus),
		SttStatus:       toProtoSTTStatus(callSTTStatus),
	}); err != nil {
		return err
	}

	// Publish feed changes last in transaction.
	callCopy := callID
	if err := db.PublishFeedChanges(ctx, tx, db.FeedChange{
		SystemID:    &systemID,
		TalkgroupID: &talkgroupID,
		CallID:      &callCopy,
		EntityType:  "call",
		EntityID:    callID.String(),
		Operation:   "upsert",
	}); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	db.NotifyFeedWake(ctx, w.pool)
	return nil
}

func (w *Worker) handleSTTTranscribe(ctx context.Context, job *Job) error {
	if job.CallID == nil || job.TurnID == nil {
		return &permanentJobError{msg: "stt_transcribe job missing call_id or turn_id"}
	}
	callID := *job.CallID
	turnID := *job.TurnID

	var systemID, talkgroupID int64
	var collectorID, callAudioStatus string
	var transmissionID uuid.UUID
	var callGen, turnGen int64
	var turnIdx int
	var turnStartedAt time.Time
	var tgPrompt, sysPrompt *string
	var blobBackend, blobKey string

	// Resolve turn audio blob (either dedicated 'turn' blob or shared parent 'cropped' blob).
	err := w.pool.QueryRow(ctx, `
		SELECT c.system_id, c.talkgroup_id, c.collector_id, c.transmission_id, c.audio_status, c.processing_generation,
		       t.turn_idx, t.turn_started_at, t.processing_generation, tg.stt_prompt, s.stt_prompt,
		       COALESCE(tb.storage_backend, cb.storage_backend),
		       COALESCE(tb.object_key, cb.object_key)
		FROM call_turns t
		JOIN calls c ON c.id = t.call_id
		JOIN systems s ON s.id = c.system_id
		JOIN talkgroups tg ON tg.id = c.talkgroup_id
		LEFT JOIN audio_blobs tb ON tb.turn_id = t.id AND tb.variant = 'turn' AND tb.is_current AND tb.expired_at IS NULL
		LEFT JOIN audio_blobs cb ON cb.call_id = c.id AND cb.variant = 'cropped' AND cb.is_current AND cb.expired_at IS NULL
		WHERE t.id = $1 AND t.call_id = $2
	`, turnID, callID).Scan(
		&systemID, &talkgroupID, &collectorID, &transmissionID, &callAudioStatus, &callGen,
		&turnIdx, &turnStartedAt, &turnGen, &tgPrompt, &sysPrompt, &blobBackend, &blobKey,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return &permanentJobError{msg: "turn or playable audio not found"}
	}
	if err != nil {
		return err
	}
	if turnGen != job.Generation {
		return w.completeObsoleteJob(ctx, job)
	}
	if blobKey == "" {
		return &permanentJobError{msg: "playable audio blob missing for turn"}
	}

	store, err := w.stores.Get(blobBackend)
	if err != nil {
		return err
	}
	rc, _, err := store.Open(ctx, blobKey)
	if err != nil {
		return err
	}
	wavBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return err
	}

	prompt := ResolveSTTPrompt(tgPrompt, sysPrompt, w.cfg.STTPrompt)
	res, err := w.stt.Transcribe(ctx, fmt.Sprintf("turn-%d.wav", turnID), wavBytes, prompt)
	if err != nil {
		return err
	}
	w.recordSTTSuccess(ctx)

	// Publish turn transcript + parent call rollup atomically under parent -> job -> feed lock order.
	tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock parent call first!
	var lockedCallGen int64
	if err := tx.QueryRow(ctx, "SELECT processing_generation FROM calls WHERE id = $1 FOR UPDATE", callID).Scan(&lockedCallGen); err != nil {
		return err
	}
	var lockedTurnGen int64
	if err := tx.QueryRow(ctx, "SELECT processing_generation FROM call_turns WHERE id = $1 AND call_id = $2 FOR UPDATE", turnID, callID).Scan(&lockedTurnGen); err != nil {
		return err
	}
	if lockedTurnGen != job.Generation {
		return w.completeObsoleteJobTx(ctx, tx, job)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'done', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased' AND lease_expires_at > now()
	`, job.ID, job.LeaseToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("job lease expired before STT publication")
	}

	if _, err := tx.Exec(ctx, `
		UPDATE call_turns
		SET stt_status = 'done',
		    stt_model = $2,
		    stt_ms = $3,
		    transcript = $4
		WHERE id = $1
	`, turnID, res.Model, res.DurationMs, res.Text); err != nil {
		return err
	}

	if err := rollupCallSTTTx(ctx, tx, callID); err != nil {
		return err
	}

	if strings.TrimSpace(res.Text) != "" {
		if w.newsEnabled() {
			if _, err := tx.Exec(ctx, "INSERT INTO news_queue VALUES ($1) ON CONFLICT DO NOTHING", turnID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE talkgroups
			SET last_chat_at = GREATEST(COALESCE(last_chat_at, $2), $2), updated_at = now()
			WHERE id = $1
		`, talkgroupID, turnStartedAt); err != nil {
			return err
		}
	}

	var rolledSTTStatus string
	_ = tx.QueryRow(ctx, "SELECT stt_status FROM calls WHERE id = $1", callID).Scan(&rolledSTTStatus)

	if err := enqueueCollectorUpdateTx(ctx, tx, collectorID, transmissionID, callID, &collectorv1.CallResult{
		TransmissionId:  transmissionID.String(),
		CallId:          callID.String(),
		AudioGeneration: lockedCallGen,
		AudioStatus:     toProtoAudioStatus(callAudioStatus),
		SttStatus:       toProtoSTTStatus(rolledSTTStatus),
		Turn: &collectorv1.TurnResult{
			TurnIdx:    int32(turnIdx),
			Generation: job.Generation,
			SttStatus:  collectorv1.SttStatus_STT_STATUS_DONE,
			SttModel:   res.Model,
			Transcript: res.Text,
		},
	}); err != nil {
		return err
	}

	callCopy := callID
	if err := db.PublishFeedChanges(ctx, tx, db.FeedChange{
		SystemID:    &systemID,
		TalkgroupID: &talkgroupID,
		CallID:      &callCopy,
		EntityType:  "call_turn",
		EntityID:    fmt.Sprintf("%d", turnID),
		Operation:   "upsert",
	}); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	db.NotifyFeedWake(ctx, w.pool)
	return nil
}

// rollupCallSTTTx recomputes parent calls.stt_status, transcript, stt_model, and stt_ms
// from all call_turns under an already-held parent call FOR UPDATE lock.
func rollupCallSTTTx(ctx context.Context, tx pgx.Tx, callID uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		SELECT t.turn_idx, t.stt_status, t.stt_model, t.stt_ms, t.transcript,
		       COALESCE(NULLIF(t.observed_alias, ''), NULLIF(u.alias, ''), u.identity_value, '')
		FROM call_turns t
		LEFT JOIN units u ON u.id = t.unit_id
		WHERE t.call_id = $1
		ORDER BY t.turn_idx ASC
	`, callID)
	if err != nil {
		return err
	}
	type tRow struct {
		status     string
		model      string
		ms         int
		transcript string
		speaker    string
	}
	var turns []tRow
	for rows.Next() {
		var idx int
		var tr tRow
		if err := rows.Scan(&idx, &tr.status, &tr.model, &tr.ms, &tr.transcript, &tr.speaker); err != nil {
			rows.Close()
			return err
		}
		turns = append(turns, tr)
	}
	rows.Close()

	anyPending := false
	anyError := false
	allSkipped := len(turns) > 0
	totalMs := 0
	commonModel := ""
	mixedModel := false
	var parts []string

	for _, t := range turns {
		totalMs += t.ms
		switch t.status {
		case "pending":
			anyPending = true
			allSkipped = false
		case "error":
			anyError = true
			allSkipped = false
		case "done":
			allSkipped = false
			if t.model != "" {
				if commonModel == "" {
					commonModel = t.model
				} else if commonModel != t.model {
					mixedModel = true
				}
			}
		case "skipped_dead_air":
		default:
			allSkipped = false
		}

		txt := strings.TrimSpace(t.transcript)
		if txt != "" {
			if len(turns) > 1 && t.speaker != "" {
				parts = append(parts, fmt.Sprintf("[%s] %s", t.speaker, txt))
			} else {
				parts = append(parts, txt)
			}
		}
	}

	parentStatus := "done"
	switch {
	case anyPending:
		parentStatus = "pending"
	case anyError:
		parentStatus = "error"
	case allSkipped:
		parentStatus = "skipped_dead_air"
	}
	if mixedModel {
		commonModel = ""
	}

	_, err = tx.Exec(ctx, `
		UPDATE calls
		SET stt_status = $2,
		    stt_model = $3,
		    stt_ms = $4,
		    transcript = $5
		WHERE id = $1
	`, callID, parentStatus, commonModel, totalMs, strings.Join(parts, "\n"))
	return err
}

func (w *Worker) handleBlobGC(ctx context.Context, job *Job) error {
	// 1. Clean expired unreferenced blob_uploads older than 24 hours.
	rows, err := w.pool.Query(ctx, `
		SELECT id, storage_backend, object_key
		FROM blob_uploads
		WHERE state IN ('writing', 'abandoned', 'deleting')
		  AND blob_id IS NULL
		  AND lease_expires_at < now() - interval '24 hours'
		LIMIT 100
	`)
	if err == nil {
		type orphan struct {
			id      uuid.UUID
			backend string
			key     string
		}
		var orphans []orphan
		for rows.Next() {
			var o orphan
			if err := rows.Scan(&o.id, &o.backend, &o.key); err == nil {
				orphans = append(orphans, o)
			}
		}
		rows.Close()

		for _, o := range orphans {
			tag, err := w.pool.Exec(ctx, `
				UPDATE blob_uploads SET state = 'deleting', updated_at = now()
				WHERE id = $1 AND state IN ('writing', 'abandoned', 'deleting') AND blob_id IS NULL
			`, o.id)
			if err != nil || tag.RowsAffected() != 1 {
				continue
			}
			if st, err := w.stores.Get(o.backend); err == nil {
				if err := st.Delete(ctx, o.key); err == nil {
					_, _ = w.pool.Exec(ctx, "UPDATE blob_uploads SET state = 'deleted', updated_at = now() WHERE id = $1", o.id)
				}
			}
		}
	}

	// 2. Expire raw audio blobs past expires_at that are NOT pinned by active or recoverable dead jobs.
	expRows, err := w.pool.Query(ctx, `
		SELECT b.id, b.storage_backend, b.object_key
		FROM audio_blobs b
		WHERE b.variant = 'raw'
		  AND b.expires_at IS NOT NULL
		  AND b.expires_at <= now()
		  AND b.expired_at IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM processing_jobs j
			WHERE j.call_id = b.call_id
			  AND j.job_type = 'audio_crop'
			  AND (j.status IN ('queued', 'leased') OR (j.status = 'dead' AND j.abandoned_at IS NULL))
		  )
		LIMIT 100
	`)
	if err == nil {
		type expBlob struct {
			id      uuid.UUID
			backend string
			key     string
		}
		var toExpire []expBlob
		for expRows.Next() {
			var eb expBlob
			if err := expRows.Scan(&eb.id, &eb.backend, &eb.key); err == nil {
				toExpire = append(toExpire, eb)
			}
		}
		expRows.Close()

		for _, eb := range toExpire {
			if st, err := w.stores.Get(eb.backend); err == nil {
				if err := st.Delete(ctx, eb.key); err == nil {
					_, _ = w.pool.Exec(ctx, "UPDATE audio_blobs SET expired_at = now() WHERE id = $1", eb.id)
				}
			}
		}
	}

	// 3. Prune feed_changes older than 7 days and expired operator_actions.
	_, _ = w.pool.Exec(ctx, "DELETE FROM feed_changes WHERE created_at < now() - interval '7 days'")
	_, _ = w.pool.Exec(ctx, "DELETE FROM operator_actions WHERE expires_at < now()")

	return w.completeSimpleJob(ctx, job)
}

func (w *Worker) handleReconcile(ctx context.Context, job *Job) error {
	// 1. Mark expired leased jobs that exhausted max_attempts as dead.
	_, _ = w.pool.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'dead', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
		    last_error = CASE WHEN last_error = '' THEN 'lease expired after max_attempts' ELSE last_error END,
		    updated_at = now()
		WHERE status = 'leased' AND lease_expires_at <= now() AND attempts >= max_attempts
	`)

	// 2. Correlate any unmatched radio_events with calls sharing (collector_id, transmission_id).
	_, _ = w.pool.Exec(ctx, `
		UPDATE radio_events e
		SET call_id = c.id, updated_at = now()
		FROM calls c
		WHERE e.call_id IS NULL
		  AND e.collector_id = c.collector_id
		  AND e.transmission_id = c.transmission_id
	`)

	return w.completeSimpleJob(ctx, job)
}

func (w *Worker) handleSTTBulk(ctx context.Context, job *Job) error {
	var spec struct {
		TurnIDs []int64 `json:"turn_ids"`
	}
	if err := json.Unmarshal(job.Payload, &spec); err != nil {
		return &permanentJobError{msg: "invalid stt_bulk payload: " + err.Error()}
	}

	tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, tid := range spec.TurnIDs {
		var callID uuid.UUID
		var newGen int64
		err := tx.QueryRow(ctx, `
			UPDATE call_turns
			SET processing_generation = processing_generation + 1,
			    stt_status = 'pending'
			WHERE id = $1 AND NOT is_dead_air
			RETURNING call_id, processing_generation
		`, tid).Scan(&callID, &newGen)
		if err != nil {
			continue
		}
		dedupeKey := fmt.Sprintf("stt_transcribe:%d:%d", tid, newGen)
		_, _ = tx.Exec(ctx, `
			INSERT INTO processing_jobs (job_type, dedupe_key, call_id, turn_id, priority, status, generation)
			VALUES ('stt_transcribe', $1, $2, $3, 50, 'queued', $4)
			ON CONFLICT DO NOTHING
		`, dedupeKey, callID, tid, newGen)
		_, _ = tx.Exec(ctx, "UPDATE calls SET stt_status = 'pending' WHERE id = $1", callID)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'done', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased'
	`, job.ID, job.LeaseToken)
	if err != nil || tag.RowsAffected() != 1 {
		return errors.New("stt_bulk lease lost")
	}
	return tx.Commit(ctx)
}

func (w *Worker) completeSimpleJob(ctx context.Context, job *Job) error {
	_, err := w.pool.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'done', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased'
	`, job.ID, job.LeaseToken)
	return err
}

func (w *Worker) completeObsoleteJob(ctx context.Context, job *Job) error {
	return w.completeSimpleJob(ctx, job)
}

func (w *Worker) completeObsoleteJobTx(ctx context.Context, tx pgx.Tx, job *Job) error {
	_, err := tx.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'done', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased'
	`, job.ID, job.LeaseToken)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func enqueueCollectorUpdateTx(ctx context.Context, tx pgx.Tx, collectorID string, txID, callID uuid.UUID, result *collectorv1.CallResult) error {
	payload, err := proto.Marshal(result)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(payload)

	// Ensure cursor row exists and lock it to allocate strictly monotonic per-collector sequence.
	if _, err := tx.Exec(ctx, `
		INSERT INTO collector_update_cursors (collector_id) VALUES ($1) ON CONFLICT (collector_id) DO NOTHING
	`, collectorID); err != nil {
		return err
	}
	var seq int64
	if err := tx.QueryRow(ctx, `
		UPDATE collector_update_cursors
		SET next_sequence = next_sequence + 1, updated_at = now()
		WHERE collector_id = $1
		RETURNING next_sequence
	`, collectorID).Scan(&seq); err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO collector_updates (collector_id, update_sequence, transmission_id, call_id, payload, payload_sha256)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, collectorID, seq, txID, callID, payload, sum[:])
	return err
}

func toProtoAudioStatus(s string) collectorv1.AudioStatus {
	switch s {
	case "pending":
		return collectorv1.AudioStatus_AUDIO_STATUS_PENDING
	case "done":
		return collectorv1.AudioStatus_AUDIO_STATUS_DONE
	case "dead_air":
		return collectorv1.AudioStatus_AUDIO_STATUS_DEAD_AIR
	case "error":
		return collectorv1.AudioStatus_AUDIO_STATUS_ERROR
	default:
		return collectorv1.AudioStatus_AUDIO_STATUS_UNSPECIFIED
	}
}

func toProtoSTTStatus(s string) collectorv1.SttStatus {
	switch s {
	case "pending":
		return collectorv1.SttStatus_STT_STATUS_PENDING
	case "done":
		return collectorv1.SttStatus_STT_STATUS_DONE
	case "skipped_dead_air":
		return collectorv1.SttStatus_STT_STATUS_SKIPPED_DEAD_AIR
	case "error":
		return collectorv1.SttStatus_STT_STATUS_ERROR
	default:
		return collectorv1.SttStatus_STT_STATUS_UNSPECIFIED
	}
}
