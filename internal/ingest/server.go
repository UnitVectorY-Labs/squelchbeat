package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/audio"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/db"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/storage"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	MaxFrameBytes        = 1 << 20        // 1 MiB
	MaxChunkBytes        = 64 * 1024      // 64 KiB
	MaxConcurrentUploads = 2
	HeartbeatIntervalMs  = 5000
	ConnectionLeaseTTL   = 30 * time.Second
	ConnectionRenewEvery = 10 * time.Second
	UploadDeadline       = 5 * time.Minute
	ReversePartSize      = 64 * 1024
)

// Server implements squelchbeat.collector.v1.CollectorService.
type Server struct {
	collectorv1.UnimplementedCollectorServiceServer

	pool          *pgxpool.Pool
	stores        *storage.Registry
	tokens        *TokenRegistry
	maxAudioBytes int64
	logger        *slog.Logger

	mu      sync.Mutex
	streams map[*activeStream]struct{}
}

type activeStream struct {
	cred         *CollectorCredential
	connectionID uuid.UUID
	sessionID    uuid.UUID
	cancel       context.CancelFunc
}

// NewServer constructs an ingest Server.
func NewServer(pool *pgxpool.Pool, stores *storage.Registry, tokens *TokenRegistry, cfg *config.Config, logger *slog.Logger) *Server {
	s := &Server{
		pool:          pool,
		stores:        stores,
		tokens:        tokens,
		maxAudioBytes: int64(cfg.IngestMaxAudioMB) * 1024 * 1024,
		logger:        logger,
		streams:       make(map[*activeStream]struct{}),
	}
	tokens.SetRevokeHook(func(revoked map[[32]byte]struct{}) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for st := range s.streams {
			if _, ok := revoked[st.cred.Digest]; ok {
				s.logger.Warn("revoking active stream after credential reload", "collector_id", st.cred.CollectorID)
				st.cancel()
			}
		}
	})
	return s
}

// NewGRPCServer builds the configured *grpc.Server with health service and keepalive.
func (s *Server) NewGRPCServer() (*grpc.Server, *health.Server) {
	gs := grpc.NewServer(
		grpc.MaxRecvMsgSize(MaxFrameBytes+64*1024),
		grpc.MaxSendMsgSize(MaxFrameBytes+64*1024),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    60 * time.Second,
			Timeout: 20 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             15 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	collectorv1.RegisterCollectorServiceServer(gs, s)

	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus("liveness", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(collectorv1.CollectorService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(gs, hs)
	return gs, hs
}

// Run starts the gRPC listener and health readiness loop until ctx is cancelled.
func (s *Server) Run(ctx context.Context, addr string) error {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	gs, hs := s.NewGRPCServer()

	// Readiness monitor goroutine
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				ok := s.pool.Ping(checkCtx) == nil && s.stores.PingAll(checkCtx) == nil
				cancel()
				if ok {
					hs.SetServingStatus(collectorv1.CollectorService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
				} else {
					hs.SetServingStatus(collectorv1.CollectorService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_NOT_SERVING)
				}
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("ingest gRPC server listening", "addr", addr)
		errCh <- gs.Serve(lis)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		s.logger.Info("shutting down ingest gRPC server")
		hs.SetServingStatus(collectorv1.CollectorService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_NOT_SERVING)
		done := make(chan struct{})
		go func() {
			gs.GracefulStop()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			gs.Stop()
		}
		return nil
	}
}

type uploadState struct {
	uploadID       string
	transmissionID uuid.UUID
	callID         uuid.UUID
	blobID         uuid.UUID
	uploadLedgerID uuid.UUID
	backendID      string
	objectKey      string
	begin          *collectorv1.BeginCall
	fingerprint    []byte
	expectedSize   int64
	expectedSHA    []byte
	receivedBytes  int64
	buf            *bytes.Buffer
	hasher         hash.Hash
	deadline       time.Time
}

func (s *Server) authenticate(ctx context.Context) (*CollectorCredential, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing metadata")
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return nil, status.Error(codes.Unauthenticated, "missing authorization header")
	}
	raw := strings.TrimSpace(vals[0])
	if !strings.HasPrefix(strings.ToLower(raw), "bearer ") {
		return nil, status.Error(codes.Unauthenticated, "expected Bearer token")
	}
	token := strings.TrimSpace(raw[7:])
	cred, ok := s.tokens.Authenticate(token)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "invalid collector token")
	}
	return cred, nil
}

// Connect implements the bidirectional collector stream.
func (s *Server) Connect(stream grpc.BidiStreamingServer[collectorv1.CollectorFrame, collectorv1.ServerFrame]) error {
	baseCtx := stream.Context()
	cred, err := s.authenticate(baseCtx)
	if err != nil {
		return err
	}

	// First frame must be Hello.
	firstFrame, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	hello := firstFrame.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "first frame must be Hello")
	}
	if len(hello.RequiredCapabilities) > 0 {
		return status.Errorf(codes.Unimplemented, "unsupported required capability %q", hello.RequiredCapabilities[0])
	}
	if hello.CollectorId != cred.CollectorID {
		return status.Error(codes.PermissionDenied, "hello collector_id does not match token")
	}
	sessionID, err := validateUUID(hello.SessionId)
	if err != nil {
		return status.Error(codes.InvalidArgument, "invalid session_id UUID")
	}
	if hello.LastUpdateSequence < 0 {
		return status.Error(codes.InvalidArgument, "last_update_sequence must be >= 0")
	}

	// Acquire/supersede connection lease in PostgreSQL.
	connID := uuid.Must(uuid.NewV7())
	if err := s.acquireConnectionLease(baseCtx, cred.CollectorID, connID, sessionID); err != nil {
		return err
	}

	streamCtx, streamCancel := context.WithCancel(baseCtx)
	defer streamCancel()

	as := &activeStream{
		cred:         cred,
		connectionID: connID,
		sessionID:    sessionID,
		cancel:       streamCancel,
	}
	s.mu.Lock()
	s.streams[as] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.streams, as)
		s.mu.Unlock()
	}()

	var sendMu sync.Mutex
	sendFrame := func(f *collectorv1.ServerFrame) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(f)
	}

	// Send Welcome.
	if err := sendFrame(&collectorv1.ServerFrame{
		RequestId: firstFrame.RequestId,
		Body: &collectorv1.ServerFrame_Welcome{
			Welcome: &collectorv1.Welcome{
				ConnectionId:         connID.String(),
				MaxFrameBytes:        MaxFrameBytes,
				MaxAudioBytes:        s.maxAudioBytes,
				MaxConcurrentUploads: MaxConcurrentUploads,
				HeartbeatIntervalMs:  HeartbeatIntervalMs,
			},
		},
	}); err != nil {
		return err
	}

	s.logger.Info("collector connected", "collector_id", cred.CollectorID, "connection_id", connID.String(), "session_id", sessionID.String())

	// Lease renewal goroutine.
	leaseLostCh := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(ConnectionRenewEvery)
		defer ticker.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-ticker.C:
				renewCtx, cancel := context.WithTimeout(streamCtx, 5*time.Second)
				ok, err := s.renewConnectionLease(renewCtx, cred.CollectorID, connID)
				cancel()
				if err != nil || !ok {
					leaseLostCh <- status.Error(codes.Aborted, "collector connection superseded or lease lost")
					streamCancel()
					return
				}
			}
		}
	}()

	// Reverse delivery goroutine (Server -> Collector CallUpdate).
	var maxSentSeqMu sync.Mutex
	maxSentSeq := hello.LastUpdateSequence
	go s.reverseDeliveryLoop(streamCtx, cred.CollectorID, hello.LastUpdateSequence, sendFrame, &maxSentSeqMu, &maxSentSeq)

	// Receive loop.
	uploads := make(map[string]*uploadState)
	recvCh := make(chan struct {
		frame *collectorv1.CollectorFrame
		err   error
	}, 1)

	go func() {
		for {
			f, err := stream.Recv()
			recvCh <- struct {
				frame *collectorv1.CollectorFrame
				err   error
			}{f, err}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case err := <-leaseLostCh:
			return err
		case <-streamCtx.Done():
			return status.Error(codes.Aborted, "stream cancelled")
		case msg := <-recvCh:
			if msg.err != nil {
				if errors.Is(msg.err, io.EOF) {
					return nil
				}
				return msg.err
			}
			frame := msg.frame
			if err := s.handleFrame(streamCtx, cred, connID, sessionID, frame, uploads, sendFrame, &maxSentSeqMu, &maxSentSeq); err != nil {
				return err
			}
		}
	}
}

func (s *Server) handleFrame(
	ctx context.Context,
	cred *CollectorCredential,
	connID, sessionID uuid.UUID,
	frame *collectorv1.CollectorFrame,
	uploads map[string]*uploadState,
	sendFrame func(*collectorv1.ServerFrame) error,
	maxSentSeqMu *sync.Mutex,
	maxSentSeq *int64,
) error {
	// Evict any expired uploads before processing.
	now := time.Now()
	for id, u := range uploads {
		if now.After(u.deadline) {
			delete(uploads, id)
			_ = sendFrame(makeRejection(frame.RequestId, id, "", u.transmissionID.String(), codes.DeadlineExceeded, "upload_deadline_exceeded", "", 0))
		}
	}

	switch body := frame.Body.(type) {
	case *collectorv1.CollectorFrame_Hello:
		return status.Error(codes.InvalidArgument, "duplicate Hello frame")

	case *collectorv1.CollectorFrame_Heartbeat:
		receipt, rej := s.handleHeartbeat(ctx, cred, connID, sessionID, frame.RequestId, body.Heartbeat)
		if rej != nil {
			return sendFrame(rej)
		}
		return sendFrame(&collectorv1.ServerFrame{
			RequestId: frame.RequestId,
			Body:      &collectorv1.ServerFrame_HeartbeatReceipt{HeartbeatReceipt: receipt},
		})

	case *collectorv1.CollectorFrame_BeginCall:
		resp := s.handleBeginCall(ctx, cred, connID, frame.RequestId, body.BeginCall, uploads)
		return sendFrame(resp)

	case *collectorv1.CollectorFrame_AudioChunk:
		if rej := s.handleAudioChunk(frame.RequestId, body.AudioChunk, uploads); rej != nil {
			return sendFrame(rej)
		}
		return nil

	case *collectorv1.CollectorFrame_EndCall:
		resp := s.handleEndCall(ctx, cred, connID, frame.RequestId, body.EndCall, uploads)
		return sendFrame(resp)

	case *collectorv1.CollectorFrame_EventBatch:
		resp := s.handleEventBatch(ctx, cred, connID, frame.RequestId, body.EventBatch)
		return sendFrame(resp)

	case *collectorv1.CollectorFrame_UpdateAck:
		maxSentSeqMu.Lock()
		sent := *maxSentSeq
		maxSentSeqMu.Unlock()
		if rej := s.handleUpdateAck(ctx, cred.CollectorID, frame.RequestId, body.UpdateAck, sent); rej != nil {
			return sendFrame(rej)
		}
		return nil

	default:
		return sendFrame(makeRejection(frame.RequestId, "", "", "", codes.InvalidArgument, "empty_frame", "", 0))
	}
}

func (s *Server) handleBeginCall(
	ctx context.Context,
	cred *CollectorCredential,
	connID uuid.UUID,
	reqID string,
	bc *collectorv1.BeginCall,
	uploads map[string]*uploadState,
) *collectorv1.ServerFrame {
	if bc == nil || bc.Meta == nil {
		return makeRejection(reqID, "", "", "", codes.InvalidArgument, "missing_metadata", "meta", 0)
	}
	txID, err := validateUUID(bc.TransmissionId)
	if err != nil {
		return makeRejection(reqID, "", "", bc.TransmissionId, codes.InvalidArgument, "invalid_transmission_id", "transmission_id", 0)
	}
	if bc.AudioSizeBytes <= 0 || bc.AudioSizeBytes > s.maxAudioBytes {
		return makeRejection(reqID, "", "", txID.String(), codes.ResourceExhausted, "payload_too_large", "audio_size_bytes", 0)
	}
	if len(bc.AudioSha256) != 32 {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "invalid_sha256", "audio_sha256", 0)
	}

	m := bc.Meta
	if !cred.AllowsSystem(m.SystemSlug) {
		return makeRejection(reqID, "", "", txID.String(), codes.PermissionDenied, "system_not_allowed", "meta.system_slug", 0)
	}
	protoStr, ok := protocolToString(m.Protocol)
	if !ok {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "invalid_protocol", "meta.protocol", 0)
	}
	if m.StartedAt == nil || m.EndedAt == nil || !m.EndedAt.AsTime().After(m.StartedAt.AsTime()) {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "invalid_time_range", "meta.ended_at", 0)
	}
	if m.FreqHz <= 0 {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "invalid_freq_hz", "meta.freq_hz", 0)
	}
	if m.TalkgroupNum < 0 {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "invalid_talkgroup_num", "meta.talkgroup_num", 0)
	}
	if len(m.AlphaTag) > 1024 || len(m.Description) > 1024 || len(m.Category) > 1024 {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "label_too_long", "meta", 0)
	}
	if fp, err := validateProtocolFields(protoStr, m.ColorCode, m.Ran, m.DgId, m.Timeslot, "meta"); err != nil {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, err.Error(), fp, 0)
	}
	if len(m.Turns) > 1024 {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "too_many_turns", "meta.turns", 0)
	}
	if len(m.Turns) > 0 && m.Speaker != nil {
		return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "speaker_and_turns_mutually_exclusive", "meta.speaker", 0)
	}
	if m.Speaker != nil {
		if _, fp, err := validateSpeaker(m.Speaker, "meta.speaker"); err != nil {
			return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, err.Error(), fp, 0)
		}
	}
	prevEnd := int32(0)
	for i, t := range m.Turns {
		if int(t.TurnIdx) != i {
			return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "non_contiguous_turn_idx", fmt.Sprintf("meta.turns[%d].turn_idx", i), 0)
		}
		if t.StartMs < 0 || t.EndMs <= t.StartMs || t.StartMs < prevEnd {
			return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, "invalid_turn_interval", fmt.Sprintf("meta.turns[%d]", i), 0)
		}
		prevEnd = t.EndMs
		if t.Speaker != nil {
			if _, fp, err := validateSpeaker(t.Speaker, fmt.Sprintf("meta.turns[%d].speaker", i)); err != nil {
				return makeRejection(reqID, "", "", txID.String(), codes.InvalidArgument, err.Error(), fp, 0)
			}
		}
	}

	fingerprint := computeCallFingerprint(bc)

	// Fast-path duplicate/tombstone check before accepting audio upload.
	if receipt, rej := s.checkExistingCall(ctx, cred.CollectorID, txID, fingerprint, reqID); receipt != nil || rej != nil {
		if rej != nil {
			return rej
		}
		return &collectorv1.ServerFrame{
			RequestId: reqID,
			Body:      &collectorv1.ServerFrame_CallReceipt{CallReceipt: receipt},
		}
	}

	if len(uploads) >= MaxConcurrentUploads {
		return makeRejection(reqID, "", "", txID.String(), codes.ResourceExhausted, "max_concurrent_uploads", "", 1000)
	}

	// Verify system/site/channel_key contract.
	if _, _, rej := s.validateSystemAndSite(ctx, reqID, txID.String(), m.SystemSlug, m.SiteSlug, m.ChannelKey, protoStr); rej != nil {
		return rej
	}

	uploadID := uuid.Must(uuid.NewV7()).String()
	callID := uuid.Must(uuid.NewV7())
	blobID := uuid.Must(uuid.NewV7())
	ledgerID := uuid.Must(uuid.NewV7())
	backendID := s.stores.DefaultID()
	objectKey := storage.CallObjectKey(m.SystemSlug, m.StartedAt.AsTime(), callID.String(), blobID.String())

	// Record blob_uploads ledger row before accepting audio bytes.
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO blob_uploads (id, storage_backend, object_key, size_bytes, sha256, owner_token, lease_expires_at, state)
		VALUES ($1, $2, $3, $4, $5, $6, now() + interval '5 minutes', 'writing')
	`, ledgerID, backendID, objectKey, bc.AudioSizeBytes, bc.AudioSha256, connID); err != nil {
		s.logger.Error("insert blob_uploads ledger failed", "err", err)
		return makeRejection(reqID, "", "", txID.String(), codes.Internal, "ledger_insert_failed", "", 2000)
	}

	uploads[uploadID] = &uploadState{
		uploadID:       uploadID,
		transmissionID: txID,
		callID:         callID,
		blobID:         blobID,
		uploadLedgerID: ledgerID,
		backendID:      backendID,
		objectKey:      objectKey,
		begin:          bc,
		fingerprint:    fingerprint,
		expectedSize:   bc.AudioSizeBytes,
		expectedSHA:    bc.AudioSha256,
		buf:            bytes.NewBuffer(make([]byte, 0, min(bc.AudioSizeBytes, 256*1024))),
		hasher:         sha256.New(),
		deadline:       time.Now().Add(UploadDeadline),
	}

	return &collectorv1.ServerFrame{
		RequestId: reqID,
		Body: &collectorv1.ServerFrame_UploadReady{
			UploadReady: &collectorv1.UploadReady{
				TransmissionId: txID.String(),
				UploadId:       uploadID,
			},
		},
	}
}

func (s *Server) handleAudioChunk(reqID string, chunk *collectorv1.AudioChunk, uploads map[string]*uploadState) *collectorv1.ServerFrame {
	if chunk == nil {
		return makeRejection(reqID, "", "", "", codes.InvalidArgument, "missing_chunk", "", 0)
	}
	u, ok := uploads[chunk.UploadId]
	if !ok {
		return makeRejection(reqID, chunk.UploadId, "", "", codes.NotFound, "unknown_upload_id", "upload_id", 0)
	}
	if len(chunk.Data) == 0 || len(chunk.Data) > MaxChunkBytes {
		delete(uploads, chunk.UploadId)
		return makeRejection(reqID, chunk.UploadId, "", u.transmissionID.String(), codes.InvalidArgument, "invalid_chunk_size", "data", 0)
	}
	if chunk.OffsetBytes != u.receivedBytes {
		delete(uploads, chunk.UploadId)
		return makeRejection(reqID, chunk.UploadId, "", u.transmissionID.String(), codes.InvalidArgument, "unexpected_chunk_offset", "offset_bytes", 0)
	}
	if u.receivedBytes+int64(len(chunk.Data)) > u.expectedSize {
		delete(uploads, chunk.UploadId)
		return makeRejection(reqID, chunk.UploadId, "", u.transmissionID.String(), codes.InvalidArgument, "audio_size_exceeded", "data", 0)
	}
	u.buf.Write(chunk.Data)
	u.hasher.Write(chunk.Data)
	u.receivedBytes += int64(len(chunk.Data))
	return nil
}

func (s *Server) handleEndCall(
	ctx context.Context,
	cred *CollectorCredential,
	connID uuid.UUID,
	reqID string,
	end *collectorv1.EndCall,
	uploads map[string]*uploadState,
) *collectorv1.ServerFrame {
	if end == nil {
		return makeRejection(reqID, "", "", "", codes.InvalidArgument, "missing_end_call", "", 0)
	}
	u, ok := uploads[end.UploadId]
	if !ok {
		return makeRejection(reqID, end.UploadId, "", "", codes.NotFound, "unknown_upload_id", "upload_id", 0)
	}
	delete(uploads, end.UploadId)

	txStr := u.transmissionID.String()
	if u.receivedBytes != u.expectedSize {
		return makeRejection(reqID, end.UploadId, "", txStr, codes.InvalidArgument, "audio_size_mismatch", "audio_size_bytes", 0)
	}
	gotSHA := u.hasher.Sum(nil)
	if !bytes.Equal(gotSHA, u.expectedSHA) {
		return makeRejection(reqID, end.UploadId, "", txStr, codes.InvalidArgument, "audio_sha256_mismatch", "audio_sha256", 0)
	}

	wavBytes := u.buf.Bytes()
	wavInfo, err := audio.ValidatePCM16WAV(wavBytes)
	if err != nil {
		return makeRejection(reqID, end.UploadId, "", txStr, codes.InvalidArgument, "invalid_wav: "+err.Error(), "audio", 0)
	}

	// Validate turn end_ms against actual WAV sample duration.
	for i, t := range u.begin.Meta.Turns {
		if int(t.EndMs) > wavInfo.DurationMs {
			return makeRejection(reqID, end.UploadId, "", txStr, codes.InvalidArgument,
				fmt.Sprintf("turn end_ms (%d) exceeds wav duration (%d ms)", t.EndMs, wavInfo.DurationMs),
				fmt.Sprintf("meta.turns[%d].end_ms", i), 0)
		}
	}

	// Upload raw WAV to BlobStore before DB commit.
	store, err := s.stores.Get(u.backendID)
	if err != nil {
		return makeRejection(reqID, end.UploadId, "", txStr, codes.Internal, "storage_backend_unavailable", "", 2000)
	}
	if err := store.Put(ctx, u.objectKey, bytes.NewReader(wavBytes), int64(len(wavBytes)), "audio/wav"); err != nil {
		s.logger.Error("blob store put failed", "key", u.objectKey, "err", err)
		return makeRejection(reqID, end.UploadId, "", txStr, codes.Unavailable, "blob_put_failed", "", 2000)
	}

	receipt, rej := s.commitCall(ctx, cred, connID, reqID, u, wavInfo)
	if rej != nil {
		return rej
	}
	db.NotifyFeedWake(ctx, s.pool)
	return &collectorv1.ServerFrame{
		RequestId: reqID,
		Body:      &collectorv1.ServerFrame_CallReceipt{CallReceipt: receipt},
	}
}

func (s *Server) reverseDeliveryLoop(
	ctx context.Context,
	collectorID string,
	startSeq int64,
	sendFrame func(*collectorv1.ServerFrame) error,
	maxSentSeqMu *sync.Mutex,
	maxSentSeq *int64,
) {
	cursor := startSeq
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		rows, err := s.pool.Query(ctx, `
			SELECT update_sequence, payload, payload_sha256
			FROM collector_updates
			WHERE collector_id = $1 AND update_sequence > $2
			ORDER BY update_sequence ASC
			LIMIT 32
		`, collectorID, cursor)
		if err == nil {
			type pendingUpdate struct {
				seq     int64
				payload []byte
				sha     []byte
			}
			var batch []pendingUpdate
			for rows.Next() {
				var pu pendingUpdate
				if err := rows.Scan(&pu.seq, &pu.payload, &pu.sha); err == nil {
					batch = append(batch, pu)
				}
			}
			rows.Close()

			for _, pu := range batch {
				total := len(pu.payload)
				partCount := (total + ReversePartSize - 1) / ReversePartSize
				if partCount == 0 {
					partCount = 1
				}
				for partIdx := 0; partIdx < partCount; partIdx++ {
					start := partIdx * ReversePartSize
					end := start + ReversePartSize
					if end > total {
						end = total
					}
					err := sendFrame(&collectorv1.ServerFrame{
						RequestId: uuid.Must(uuid.NewV7()).String(),
						Body: &collectorv1.ServerFrame_CallUpdate{
							CallUpdate: &collectorv1.CallUpdate{
								UpdateSequence: pu.seq,
								PartIndex:      int32(partIdx),
								PartCount:      int32(partCount),
								TotalSizeBytes: int64(total),
								PayloadSha256:  pu.sha,
								Data:           pu.payload[start:end],
							},
						},
					})
					if err != nil {
						return
					}
				}
				cursor = pu.seq
				maxSentSeqMu.Lock()
				if cursor > *maxSentSeq {
					*maxSentSeq = cursor
				}
				maxSentSeqMu.Unlock()
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func makeRejection(reqID, uploadID, batchID, txID string, code codes.Code, reason, fieldPath string, retryAfterMs int64) *collectorv1.ServerFrame {
	return &collectorv1.ServerFrame{
		RequestId: reqID,
		Body: &collectorv1.ServerFrame_Rejection{
			Rejection: &collectorv1.Rejection{
				RequestId:      reqID,
				UploadId:       uploadID,
				BatchId:        batchID,
				TransmissionId: txID,
				Code:           int32(code),
				Reason:         reason,
				FieldPath:      fieldPath,
				RetryAfterMs:   retryAfterMs,
			},
		},
	}
}

func (s *Server) acquireConnectionLease(ctx context.Context, collectorID string, connID, sessionID uuid.UUID) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return status.Error(codes.Unavailable, "database unavailable")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Require provisioned collector identity.
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM collectors WHERE id = $1 AND retired_at IS NULL)", collectorID).Scan(&exists); err != nil {
		return status.Error(codes.Unavailable, "check collector failed")
	}
	if !exists {
		return status.Errorf(codes.FailedPrecondition, "collector %q is not provisioned", collectorID)
	}

	// Reject Hello sessions older than the latest accepted session before superseding anything.
	var prevSession uuid.UUID
	err = tx.QueryRow(ctx, "SELECT session_id FROM collector_connections WHERE collector_id = $1 FOR UPDATE", collectorID).Scan(&prevSession)
	if err == nil {
		if bytes.Compare(sessionID[:], prevSession[:]) < 0 {
			return status.Error(codes.FailedPrecondition, "stale session_id")
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return status.Error(codes.Unavailable, "read collector connection failed")
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO collector_connections (collector_id, connection_id, session_id, lease_expires_at, updated_at)
		VALUES ($1, $2, $3, now() + $4::interval, now())
		ON CONFLICT (collector_id) DO UPDATE SET
			connection_id = EXCLUDED.connection_id,
			session_id = EXCLUDED.session_id,
			lease_expires_at = EXCLUDED.lease_expires_at,
			updated_at = now()
	`, collectorID, connID, sessionID, fmt.Sprintf("%d seconds", int(ConnectionLeaseTTL.Seconds())))
	if err != nil {
		return status.Error(codes.Unavailable, "upsert connection lease failed")
	}

	// Ensure update cursor row exists.
	_, err = tx.Exec(ctx, `
		INSERT INTO collector_update_cursors (collector_id)
		VALUES ($1)
		ON CONFLICT (collector_id) DO NOTHING
	`, collectorID)
	if err != nil {
		return status.Error(codes.Unavailable, "ensure update cursor failed")
	}

	if err := tx.Commit(ctx); err != nil {
		return status.Error(codes.Unavailable, "commit connection lease failed")
	}
	return nil
}

func (s *Server) renewConnectionLease(ctx context.Context, collectorID string, connID uuid.UUID) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE collector_connections
		SET lease_expires_at = now() + $3::interval, updated_at = now()
		WHERE collector_id = $1 AND connection_id = $2
	`, collectorID, connID, fmt.Sprintf("%d seconds", int(ConnectionLeaseTTL.Seconds())))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
