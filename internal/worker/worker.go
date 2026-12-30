package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/storage"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const sttProviderID = "stt_default"

// Worker runs asynchronous DSP, STT, GC, and reconciliation jobs backed by PostgreSQL.
type Worker struct {
	pool    *pgxpool.Pool
	stores  *storage.Registry
	cfg     *config.Config
	stt     *STTClient
	logger  *slog.Logger
	ownerID string

	leaseDur   time.Duration
	renewEvery time.Duration

	sttSem       chan struct{}
	sttLimiter   *rateLimiter
	claimCounter atomic.Uint64

	// Operational counters
	jobsClaimed   atomic.Int64
	jobsSucceeded atomic.Int64
	jobsFailed    atomic.Int64
	leaseFailures atomic.Int64
}

// Job represents a claimed row from processing_jobs.
type Job struct {
	ID          int64
	JobType     string
	DedupeKey   string
	CallID      *uuid.UUID
	TurnID      *int64
	Priority    int16
	Attempts    int
	MaxAttempts int
	LeaseToken  uuid.UUID
	Generation  int64
	Payload     []byte
}

// New constructs a Worker.
func New(pool *pgxpool.Pool, stores *storage.Registry, cfg *config.Config, logger *slog.Logger) *Worker {
	host, _ := os.Hostname()
	if host == "" {
		host = "worker"
	}
	leaseDur := time.Duration(cfg.WorkerLeaseSec) * time.Second
	renewEvery := leaseDur / 4
	if renewEvery < 5*time.Second {
		renewEvery = 5 * time.Second
	}

	var sttSem chan struct{}
	if cfg.WorkerSTTConcurrency > 0 {
		sttSem = make(chan struct{}, cfg.WorkerSTTConcurrency)
	}

	return &Worker{
		pool:       pool,
		stores:     stores,
		cfg:        cfg,
		stt:        NewSTTClient(cfg.STTAPIURL, cfg.STTAPIKey, cfg.STTModel, cfg.STTLanguage, cfg.STTTimeoutSec),
		logger:     logger,
		ownerID:    fmt.Sprintf("%s:%s", host, uuid.Must(uuid.NewV7()).String()[:8]),
		leaseDur:   leaseDur,
		renewEvery: renewEvery,
		sttSem:     sttSem,
		sttLimiter: newRateLimiter(cfg.WorkerSTTRequestsPerMinute),
	}
}

// Run starts the worker pool, periodic maintenance scheduler, and health/metrics HTTP server.
func (w *Worker) Run(ctx context.Context) error {
	// Start operational HTTP server (:8083)
	var httpSrv *http.Server
	if w.cfg.WorkerAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, r *http.Request) {
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte("ok\n"))
		})
		mux.HandleFunc("GET /readyz", func(rw http.ResponseWriter, r *http.Request) {
			checkCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			if err := w.pool.Ping(checkCtx); err != nil {
				http.Error(rw, "database not ready", http.StatusServiceUnavailable)
				return
			}
			if err := w.stores.PingAll(checkCtx); err != nil {
				http.Error(rw, "storage not ready", http.StatusServiceUnavailable)
				return
			}
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte("ready\n"))
		})
		mux.HandleFunc("GET /metrics", w.handleMetrics)

		httpSrv = &http.Server{
			Addr:              w.cfg.WorkerAddr,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		ln, err := net.Listen("tcp", w.cfg.WorkerAddr)
		if err != nil {
			return fmt.Errorf("listen worker health %s: %w", w.cfg.WorkerAddr, err)
		}
		go func() {
			w.logger.Info("worker operational server listening", "addr", w.cfg.WorkerAddr)
			if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				w.logger.Error("worker health server error", "err", err)
			}
		}()
	}

	// Start periodic maintenance scheduler (blob_gc, reconcile)
	var wg sync.WaitGroup
	if w.newsEnabled() {
		wg.Go(func() { w.runNews(ctx) })
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.schedulerLoop(ctx)
	}()

	// Start worker concurrency loops
	for i := 0; i < w.cfg.WorkerConcurrency; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			w.workerLoop(ctx, slot)
		}(i)
	}

	<-ctx.Done()
	w.logger.Info("shutting down worker, draining active jobs (max 30s)")

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		w.logger.Warn("worker drain timeout exceeded")
	}

	if httpSrv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(shutCtx)
		cancel()
	}
	return nil
}

func (w *Worker) handleMetrics(rw http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	var queued, leased, dead int64
	_ = w.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE status = 'queued'),
			COUNT(*) FILTER (WHERE status = 'leased'),
			COUNT(*) FILTER (WHERE status = 'dead' AND abandoned_at IS NULL)
		FROM processing_jobs
	`).Scan(&queued, &leased, &dead)

	out := map[string]any{
		"owner_id":       w.ownerID,
		"jobs_claimed":   w.jobsClaimed.Load(),
		"jobs_succeeded": w.jobsSucceeded.Load(),
		"jobs_failed":    w.jobsFailed.Load(),
		"lease_failures": w.leaseFailures.Load(),
		"queue_queued":   queued,
		"queue_leased":   leased,
		"queue_dead":     dead,
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(out)
}

func (w *Worker) schedulerLoop(ctx context.Context) {
	w.scheduleMaintenanceJobs(ctx)
	reconcileTicker := time.NewTicker(1 * time.Minute)
	gcTicker := time.NewTicker(15 * time.Minute)
	defer reconcileTicker.Stop()
	defer gcTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-reconcileTicker.C:
			w.enqueueMaintenanceJob(ctx, "reconcile", "reconcile:periodic", 60)
		case <-gcTicker.C:
			w.enqueueMaintenanceJob(ctx, "blob_gc", "blob_gc:periodic", 40)
		}
	}
}

func (w *Worker) scheduleMaintenanceJobs(ctx context.Context) {
	w.enqueueMaintenanceJob(ctx, "reconcile", "reconcile:periodic", 60)
	w.enqueueMaintenanceJob(ctx, "blob_gc", "blob_gc:periodic", 40)
}

func (w *Worker) enqueueMaintenanceJob(ctx context.Context, jobType, dedupeKey string, priority int16) {
	if !slices.Contains(w.cfg.WorkerJobs, jobType) {
		return
	}
	_, _ = w.pool.Exec(ctx, `
		INSERT INTO processing_jobs (job_type, dedupe_key, priority, status, max_attempts, generation)
		VALUES ($1, $2, $3, 'queued', 3, 1)
		ON CONFLICT DO NOTHING
	`, jobType, dedupeKey, priority)
}

func (w *Worker) eligibleJobTypes(ctx context.Context) ([]string, *uuid.UUID) {
	var allowed []string
	var sttProbeToken *uuid.UUID

	for _, jt := range w.cfg.WorkerJobs {
		if jt == "stt_transcribe" {
			if !w.stt.Configured() || w.cfg.WorkerSTTConcurrency <= 0 {
				continue
			}
			// Don't claim another STT job if STT concurrency slots are already full.
			if w.sttSem != nil && len(w.sttSem) >= cap(w.sttSem) {
				continue
			}
			// Check shared STT dependency gate.
			canClaim, probeTok := w.checkSTTGate(ctx)
			if !canClaim {
				continue
			}
			sttProbeToken = probeTok
		}
		allowed = append(allowed, jt)
	}
	return allowed, sttProbeToken
}

func (w *Worker) checkSTTGate(ctx context.Context) (bool, *uuid.UUID) {
	tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, nil
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var pausedUntil *time.Time
	var authFailed bool
	var probeToken *uuid.UUID
	var probeExpires *time.Time
	err = tx.QueryRow(ctx, `
		SELECT paused_until, auth_failed, probe_token, probe_expires_at
		FROM worker_dependencies
		WHERE provider_id = $1
		FOR UPDATE
	`, sttProviderID).Scan(&pausedUntil, &authFailed, &probeToken, &probeExpires)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, nil
	}
	if authFailed {
		return false, nil
	}
	now := time.Now()
	if pausedUntil == nil || !pausedUntil.After(now) {
		// Pause window elapsed: if already probed or clear, allow normal draining or single half-open probe.
		if pausedUntil != nil {
			// Acquire single recovery probe lease.
			if probeExpires != nil && probeExpires.After(now) {
				return false, nil
			}
			tok := uuid.Must(uuid.NewV7())
			_, err = tx.Exec(ctx, `
				UPDATE worker_dependencies
				SET probe_token = $2, probe_expires_at = now() + interval '90 seconds', updated_at = now()
				WHERE provider_id = $1
			`, sttProviderID, tok)
			if err != nil {
				return false, nil
			}
			if err := tx.Commit(ctx); err != nil {
				return false, nil
			}
			return true, &tok
		}
		return true, nil
	}
	return false, nil
}

func (w *Worker) recordSTTSuccess(ctx context.Context) {
	_, _ = w.pool.Exec(ctx, `
		INSERT INTO worker_dependencies (provider_id, paused_until, pause_reason, auth_failed, probe_token, probe_expires_at, consecutive_failures, updated_at)
		VALUES ($1, NULL, '', false, NULL, NULL, 0, now())
		ON CONFLICT (provider_id) DO UPDATE SET
			paused_until = NULL,
			pause_reason = '',
			auth_failed = false,
			probe_token = NULL,
			probe_expires_at = NULL,
			consecutive_failures = 0,
			updated_at = now()
	`, sttProviderID)
}

func (w *Worker) recordSTTDependencyFailure(ctx context.Context, sttErr *STTError) {
	authFailed := sttErr.Kind == STTErrorAuth
	delay := sttErr.RetryAfter
	if delay < 15*time.Second {
		delay = 30 * time.Second
	}
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	_, _ = w.pool.Exec(ctx, `
		INSERT INTO worker_dependencies (provider_id, paused_until, pause_reason, auth_failed, probe_token, probe_expires_at, consecutive_failures, updated_at)
		VALUES ($1, now() + $2::interval, $3, $4, NULL, NULL, 1, now())
		ON CONFLICT (provider_id) DO UPDATE SET
			paused_until = now() + $2::interval,
			pause_reason = $3,
			auth_failed = $4,
			probe_token = NULL,
			probe_expires_at = NULL,
			consecutive_failures = worker_dependencies.consecutive_failures + 1,
			updated_at = now()
	`, sttProviderID, fmt.Sprintf("%d seconds", int(delay.Seconds())), truncateString(sttErr.Message, 250), authFailed)
}

func (w *Worker) workerLoop(ctx context.Context, _ int) {
	for {
		if ctx.Err() != nil {
			return
		}
		job, err := w.claimNextJob(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			w.logger.Error("claim job error", "err", err)
			sleepCtx(ctx, 2*time.Second)
			continue
		}
		if job == nil {
			sleepCtx(ctx, 500*time.Millisecond)
			continue
		}

		w.jobsClaimed.Add(1)
		w.executeWithLease(ctx, job)
	}
}

func (w *Worker) claimNextJob(ctx context.Context) (*Job, error) {
	types, _ := w.eligibleJobTypes(ctx)
	if len(types) == 0 {
		return nil, nil
	}

	// 1-in-10 backfill fairness: every 10th claim prefers lower-priority backfill work if available.
	// Always prioritize fast audio_crop ahead of slow STT so calls become playable immediately.
	preferBackfill := (w.claimCounter.Add(1) % 10) == 0
	orderClause := "ORDER BY (job_type = 'audio_crop') DESC, priority DESC, available_at ASC, id ASC"
	if preferBackfill {
		orderClause = "ORDER BY (job_type = 'audio_crop') DESC, (priority < 100) DESC, priority DESC, available_at ASC, id ASC"
	}

	leaseToken := uuid.Must(uuid.NewV7())
	query := fmt.Sprintf(`
		UPDATE processing_jobs
		SET status = 'leased',
		    lease_owner = $1,
		    lease_token = $2,
		    lease_expires_at = now() + $3::interval,
		    attempts = attempts + 1,
		    updated_at = now()
		WHERE id = (
			SELECT id FROM processing_jobs
			WHERE job_type = ANY($4::text[])
			  AND abandoned_at IS NULL
			  AND attempts < max_attempts
			  AND (
				(status = 'queued' AND available_at <= now())
				OR (status = 'leased' AND lease_expires_at <= now())
			  )
			%s
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING id, job_type, dedupe_key, call_id, turn_id, priority, attempts, max_attempts, lease_token, generation, payload
	`, orderClause)

	var j Job
	err := w.pool.QueryRow(ctx, query,
		w.ownerID,
		leaseToken,
		fmt.Sprintf("%d seconds", int(w.leaseDur.Seconds())),
		types,
	).Scan(&j.ID, &j.JobType, &j.DedupeKey, &j.CallID, &j.TurnID, &j.Priority, &j.Attempts, &j.MaxAttempts, &j.LeaseToken, &j.Generation, &j.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

func (w *Worker) executeWithLease(parentCtx context.Context, job *Job) {
	// Derive a job context that stays alive during graceful drain (up to 30s) unless lease renewal fails.
	jobCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// If parent cancels, allow up to 25s for in-flight job to complete while renewing lease.
	go func() {
		<-parentCtx.Done()
		select {
		case <-jobCtx.Done():
		case <-time.After(25 * time.Second):
			cancel()
		}
	}()

	// Periodic lease renewal goroutine.
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		ticker := time.NewTicker(w.renewEvery)
		defer ticker.Stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				rCtx, rCancel := context.WithTimeout(context.Background(), 5*time.Second)
				ok, err := w.renewLease(rCtx, job.ID, job.LeaseToken)
				rCancel()
				if err != nil || !ok {
					w.leaseFailures.Add(1)
					w.logger.Warn("job lease lost, cancelling work", "job_id", job.ID, "job_type", job.JobType)
					cancel()
					return
				}
			}
		}
	}()

	err := w.dispatchJob(jobCtx, job)
	cancel()
	<-renewDone

	if err == nil {
		w.jobsSucceeded.Add(1)
		return
	}

	w.jobsFailed.Add(1)
	w.handleJobError(context.Background(), job, err)
}

func (w *Worker) renewLease(ctx context.Context, jobID int64, leaseToken uuid.UUID) (bool, error) {
	tag, err := w.pool.Exec(ctx, `
		UPDATE processing_jobs
		SET lease_expires_at = now() + $3::interval, updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased' AND lease_expires_at > now()
	`, jobID, leaseToken, fmt.Sprintf("%d seconds", int(w.leaseDur.Seconds())))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (w *Worker) dispatchJob(ctx context.Context, job *Job) error {
	switch job.JobType {
	case "audio_crop":
		return w.handleAudioCrop(ctx, job)
	case "stt_transcribe":
		if w.sttSem != nil {
			select {
			case w.sttSem <- struct{}{}:
				defer func() { <-w.sttSem }()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := w.sttLimiter.Wait(ctx); err != nil {
			return err
		}
		return w.handleSTTTranscribe(ctx, job)
	case "blob_gc":
		return w.handleBlobGC(ctx, job)
	case "reconcile":
		return w.handleReconcile(ctx, job)
	case "stt_bulk":
		return w.handleSTTBulk(ctx, job)
	default:
		return &permanentJobError{msg: fmt.Sprintf("unsupported job_type %q", job.JobType)}
	}
}

type permanentJobError struct{ msg string }

func (e *permanentJobError) Error() string { return e.msg }

func (w *Worker) handleJobError(ctx context.Context, job *Job, err error) {
	// If STT dependency outage/auth failure, return job to queued and restore attempt count.
	var sttErr *STTError
	if errors.As(err, &sttErr) && (sttErr.Kind == STTErrorTransient || sttErr.Kind == STTErrorAuth) {
		w.recordSTTDependencyFailure(ctx, sttErr)
		delay := sttErr.RetryAfter
		if delay < 15*time.Second {
			delay = 15 * time.Second
		}
		_, _ = w.pool.Exec(ctx, `
			UPDATE processing_jobs
			SET status = 'queued',
			    attempts = GREATEST(0, attempts - 1),
			    available_at = now() + $3::interval,
			    lease_owner = NULL,
			    lease_token = NULL,
			    lease_expires_at = NULL,
			    last_error = $4,
			    updated_at = now()
			WHERE id = $1 AND lease_token = $2 AND status = 'leased'
		`, job.ID, job.LeaseToken, fmt.Sprintf("%d seconds", int(delay.Seconds())), truncateString(sttErr.Error(), 500))
		return
	}

	var permErr *permanentJobError
	isPermanent := errors.As(err, &permErr) || (errors.As(err, &sttErr) && sttErr.Kind == STTErrorPermanent)
	if isPermanent || job.Attempts >= job.MaxAttempts {
		w.logger.Error("job dead-lettered", "job_id", job.ID, "job_type", job.JobType, "attempts", job.Attempts, "err", err)
		w.markJobDead(ctx, job, err.Error())
		return
	}

	// Exponential jittered backoff: 5s .. 5m.
	baseSec := 5 << min(job.Attempts-1, 6)
	if baseSec > 300 {
		baseSec = 300
	}
	jitter := rand.IntN(max(1, baseSec/3))
	delaySec := min(300, baseSec+jitter)

	w.logger.Warn("job retry scheduled", "job_id", job.ID, "job_type", job.JobType, "attempt", job.Attempts, "delay_sec", delaySec, "err", err)
	_, _ = w.pool.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'queued',
		    available_at = now() + $3::interval,
		    lease_owner = NULL,
		    lease_token = NULL,
		    lease_expires_at = NULL,
		    last_error = $4,
		    updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased'
	`, job.ID, job.LeaseToken, fmt.Sprintf("%d seconds", delaySec), truncateString(err.Error(), 500))
}

func (w *Worker) markJobDead(ctx context.Context, job *Job, errMsg string) {
	tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE processing_jobs
		SET status = 'dead',
		    lease_owner = NULL,
		    lease_token = NULL,
		    lease_expires_at = NULL,
		    last_error = $3,
		    updated_at = now()
		WHERE id = $1 AND lease_token = $2 AND status = 'leased'
	`, job.ID, job.LeaseToken, truncateString(errMsg, 500))
	if err != nil || tag.RowsAffected() != 1 {
		return
	}

	switch job.JobType {
	case "audio_crop":
		if job.CallID != nil {
			_, _ = tx.Exec(ctx, `
				UPDATE calls SET audio_status = 'error', stt_status = 'error'
				WHERE id = $1 AND processing_generation = $2
			`, *job.CallID, job.Generation)
		}
	case "stt_transcribe":
		if job.CallID != nil && job.TurnID != nil {
			_, _ = tx.Exec(ctx, `
				UPDATE call_turns SET stt_status = 'error'
				WHERE id = $1 AND call_id = $2 AND processing_generation = $3
			`, *job.TurnID, *job.CallID, job.Generation)
			_ = rollupCallSTTTx(ctx, tx, *job.CallID)
		}
	}
	_ = tx.Commit(ctx)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// Simple token-bucket rate limiter for STT requests per minute.
type rateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	nextAt   time.Time
}

func newRateLimiter(rpm int) *rateLimiter {
	if rpm <= 0 {
		return &rateLimiter{}
	}
	return &rateLimiter{
		interval: time.Minute / time.Duration(rpm),
	}
}

func (r *rateLimiter) Wait(ctx context.Context) error {
	if r == nil || r.interval <= 0 {
		return nil
	}
	r.mu.Lock()
	now := time.Now()
	if now.After(r.nextAt) {
		r.nextAt = now
	}
	wait := time.Until(r.nextAt)
	r.nextAt = r.nextAt.Add(r.interval)
	r.mu.Unlock()

	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
