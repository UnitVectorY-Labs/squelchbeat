package collector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	chunkBytes              = 64 * 1024
	initialReconnectBackoff = 1 * time.Second
	maxReconnectBackoff     = 5 * time.Minute
	minHealthySession       = 10 * time.Second
)

// HeartbeatBuilder supplies the collector's current receiver state for periodic heartbeats.
type HeartbeatBuilder func(offline bool, stats OutboxStats) *collectorv1.Heartbeat

// Shipper streams outbox calls, RF events, and heartbeats over the bidirectional gRPC contract.
type Shipper struct {
	CollectorID string
	Target      string
	TokenFile   string
	Insecure    bool
	Outbox      *Outbox
	HeartbeatFn HeartbeatBuilder
	Logger      *slog.Logger

	hbSeq int64

	// Optional hooks for deterministic testing.
	sessionFn func(ctx context.Context, onConnected func()) error
	nowFn     func() time.Time
	sleepFn   func(ctx context.Context, d time.Duration) bool
	randN     func(n int64) int64
}

func (s *Shipper) readToken() (string, error) {
	b, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return "", fmt.Errorf("read ingest token file %s: %w", s.TokenFile, err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("ingest token file is empty")
	}
	return tok, nil
}

// Run maintains a persistent bidirectional gRPC stream with jittered exponential backoff until ctx is cancelled.
func (s *Shipper) Run(ctx context.Context) error {
	backoff := initialReconnectBackoff
	runSess := s.sessionFn
	if runSess == nil {
		runSess = s.runSession
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		var connectedAt time.Time
		err := runSess(ctx, func() {
			connectedAt = s.now()
		})
		if ctx.Err() != nil {
			return nil
		}
		if !connectedAt.IsZero() && s.now().Sub(connectedAt) >= minHealthySession {
			backoff = initialReconnectBackoff
		}
		delay := s.jitteredBackoff(backoff)
		s.Logger.Warn("ingest stream disconnected, retrying", "err", err, "backoff", delay)
		if !s.sleep(ctx, delay) {
			return nil
		}
		backoff *= 2
		if backoff > maxReconnectBackoff {
			backoff = maxReconnectBackoff
		}
	}
}

func (s *Shipper) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Shipper) sleep(ctx context.Context, d time.Duration) bool {
	if s.sleepFn != nil {
		return s.sleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Shipper) jitteredBackoff(base time.Duration) time.Duration {
	if base > maxReconnectBackoff {
		base = maxReconnectBackoff
	}
	maxJitter := int64(base / 3)
	if maxJitter <= 0 {
		return base
	}
	randFn := s.randN
	if randFn == nil {
		randFn = cryptoRandInt64N
	}
	delay := base + time.Duration(randFn(maxJitter))
	if delay > maxReconnectBackoff {
		return maxReconnectBackoff
	}
	return delay
}

func cryptoRandInt64N(n int64) int64 {
	if n <= 0 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0
	}
	return v.Int64()
}

func (s *Shipper) runSession(ctx context.Context, onConnected func()) error {
	tok, err := s.readToken()
	if err != nil {
		return err
	}

	var dialCreds credentials.TransportCredentials
	if s.Insecure {
		dialCreds = insecure.NewCredentials()
	} else {
		dialCreds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}

	conn, err := grpc.NewClient(s.Target,
		grpc.WithTransportCredentials(dialCreds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                60 * time.Second,
			Timeout:             20 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	client := collectorv1.NewCollectorServiceClient(conn)
	streamCtx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok))
	defer cancel()

	stream, err := client.Connect(streamCtx)
	if err != nil {
		return err
	}

	var sendMu sync.Mutex
	sendFrame := func(f *collectorv1.CollectorFrame) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(f)
	}

	// Send Hello.
	if err := sendFrame(&collectorv1.CollectorFrame{
		RequestId: uuid.Must(uuid.NewV7()).String(),
		Body: &collectorv1.CollectorFrame_Hello{
			Hello: &collectorv1.Hello{
				CollectorId:        s.CollectorID,
				SessionId:          s.Outbox.SessionID().String(),
				LastUpdateSequence: s.Outbox.LastUpdateSequence(),
			},
		},
	}); err != nil {
		return err
	}

	// Wait for Welcome.
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	welcome := first.GetWelcome()
	if welcome == nil {
		return fmt.Errorf("expected Welcome frame, got %T", first.Body)
	}
	s.Logger.Info("connected to squelchbeat ingest", "target", s.Target, "connection_id", welcome.ConnectionId)
	if onConnected != nil {
		onConnected()
	}

	// Channels for coordinating responses with senders.
	uploadReadyCh := make(chan *collectorv1.UploadReady, 8)
	callReceiptCh := make(chan *collectorv1.CallReceipt, 8)
	eventReceiptCh := make(chan *collectorv1.EventReceipt, 8)
	rejectionCh := make(chan *collectorv1.Rejection, 16)
	recvErrCh := make(chan error, 1)

	// Reverse update multipart reassembly state.
	type partialUpdate struct {
		parts     [][]byte
		gotParts  int
		totalSize int64
		sha256    []byte
	}
	partials := make(map[int64]*partialUpdate)

	// Receive loop.
	go func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				recvErrCh <- err
				return
			}
			switch body := f.Body.(type) {
			case *collectorv1.ServerFrame_UploadReady:
				uploadReadyCh <- body.UploadReady
			case *collectorv1.ServerFrame_CallReceipt:
				callReceiptCh <- body.CallReceipt
			case *collectorv1.ServerFrame_EventReceipt:
				eventReceiptCh <- body.EventReceipt
			case *collectorv1.ServerFrame_Rejection:
				rejectionCh <- body.Rejection
			case *collectorv1.ServerFrame_HeartbeatReceipt:
				// acknowledged
			case *collectorv1.ServerFrame_RequestHeartbeat:
				s.sendHeartbeat(sendFrame, false)
			case *collectorv1.ServerFrame_CallUpdate:
				cu := body.CallUpdate
				p, ok := partials[cu.UpdateSequence]
				if !ok {
					p = &partialUpdate{
						parts:     make([][]byte, cu.PartCount),
						totalSize: cu.TotalSizeBytes,
						sha256:    cu.PayloadSha256,
					}
					partials[cu.UpdateSequence] = p
				}
				if int(cu.PartIndex) >= 0 && int(cu.PartIndex) < len(p.parts) && p.parts[cu.PartIndex] == nil {
					p.parts[cu.PartIndex] = cu.Data
					p.gotParts++
				}
				if p.gotParts == len(p.parts) {
					var assembled []byte
					for _, part := range p.parts {
						assembled = append(assembled, part...)
					}
					delete(partials, cu.UpdateSequence)
					sum := sha256.Sum256(assembled)
					if int64(len(assembled)) == p.totalSize && string(sum[:]) == string(p.sha256) {
						if err := s.Outbox.ApplyServerUpdate(cu.UpdateSequence, assembled); err == nil {
							_ = sendFrame(&collectorv1.CollectorFrame{
								RequestId: uuid.Must(uuid.NewV7()).String(),
								Body: &collectorv1.CollectorFrame_UpdateAck{
									UpdateAck: &collectorv1.UpdateAck{ThroughSequence: cu.UpdateSequence},
								},
							})
						}
					}
				}
			}
		}
	}()

	// Send initial heartbeat immediately.
	s.sendHeartbeat(sendFrame, false)

	hbInterval := time.Duration(welcome.HeartbeatIntervalMs) * time.Millisecond
	if hbInterval < 2*time.Second {
		hbInterval = 5 * time.Second
	}
	hbTicker := time.NewTicker(hbInterval)
	defer hbTicker.Stop()

	drainTicker := time.NewTicker(500 * time.Millisecond)
	defer drainTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Best-effort offline heartbeat on graceful shutdown.
			s.sendHeartbeat(sendFrame, true)
			return nil
		case err := <-recvErrCh:
			if errors.Is(err, io.EOF) {
				return errors.New("stream closed by server")
			}
			return err
		case <-hbTicker.C:
			s.sendHeartbeat(sendFrame, false)
		case <-drainTicker.C:
			if err := s.drainEventsOnce(streamCtx, sendFrame, eventReceiptCh, rejectionCh); err != nil {
				return err
			}
			if err := s.drainCallsOnce(streamCtx, sendFrame, uploadReadyCh, callReceiptCh, rejectionCh); err != nil {
				return err
			}
		}
	}
}

func (s *Shipper) sendHeartbeat(sendFrame func(*collectorv1.CollectorFrame) error, offline bool) {
	if s.HeartbeatFn == nil {
		return
	}
	s.hbSeq++
	stats := s.Outbox.Stats()
	hb := s.HeartbeatFn(offline, stats)
	if hb == nil {
		return
	}
	hb.Sequence = s.hbSeq
	hb.OutboxMetrics = &collectorv1.OutboxMetrics{
		PendingCalls:     stats.PendingCalls,
		PendingEvents:    stats.PendingEvents,
		Bytes:            stats.Bytes,
		DiskFreeBytes:    stats.DiskFreeBytes,
		DroppedItems:     stats.DroppedItems,
		QuarantinedItems: stats.QuarantinedItems,
	}
	if stats.OldestPendingAt != nil {
		hb.OutboxMetrics.OldestPendingAt = timestamppb.New(*stats.OldestPendingAt)
	}
	_ = sendFrame(&collectorv1.CollectorFrame{
		RequestId: uuid.Must(uuid.NewV7()).String(),
		Body:      &collectorv1.CollectorFrame_Heartbeat{Heartbeat: hb},
	})
}

func (s *Shipper) drainEventsOnce(
	ctx context.Context,
	sendFrame func(*collectorv1.CollectorFrame) error,
	receiptCh <-chan *collectorv1.EventReceipt,
	rejCh <-chan *collectorv1.Rejection,
) error {
	pending, err := s.Outbox.NextPendingEvents(50)
	if err != nil || len(pending) == 0 {
		return nil
	}
	batchID := uuid.Must(uuid.NewV7()).String()
	snaps := make([]*collectorv1.EventSnapshot, 0, len(pending))
	ids := make([]int64, 0, len(pending))
	for _, p := range pending {
		snaps = append(snaps, p.Snapshot)
		ids = append(ids, p.ID)
	}
	if err := sendFrame(&collectorv1.CollectorFrame{
		RequestId: uuid.Must(uuid.NewV7()).String(),
		Body: &collectorv1.CollectorFrame_EventBatch{
			EventBatch: &collectorv1.EventBatch{BatchId: batchID, Events: snaps},
		},
	}); err != nil {
		return err
	}

	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			s.Outbox.MarkEventsRetry(ids, "event receipt timeout", 5*time.Second)
			return errors.New("event receipt timeout")
		case r := <-receiptCh:
			if r.BatchId == batchID {
				s.Outbox.MarkEventsAcked(ids)
				return nil
			}
		case rej := <-rejCh:
			if rej.BatchId == batchID {
				if isQuarantineCode(codes.Code(rej.Code), rej.Reason) {
					s.Outbox.MarkEventsQuarantined(ids, rej.Reason)
				} else {
					s.Outbox.MarkEventsRetry(ids, rej.Reason, retryDelay(rej.RetryAfterMs))
				}
				return nil
			}
		}
	}
}

func (s *Shipper) drainCallsOnce(
	ctx context.Context,
	sendFrame func(*collectorv1.CollectorFrame) error,
	readyCh <-chan *collectorv1.UploadReady,
	receiptCh <-chan *collectorv1.CallReceipt,
	rejCh <-chan *collectorv1.Rejection,
) error {
	pending, err := s.Outbox.NextPendingCalls(2)
	if err != nil || len(pending) == 0 {
		return nil
	}

	for _, pc := range pending {
		wavBytes, err := s.Outbox.ReadWAV(pc.WAVRelPath)
		if err != nil {
			s.Outbox.MarkCallQuarantined(pc.TransmissionID, "missing local wav: "+err.Error())
			continue
		}
		s.Outbox.MarkCallSending(pc.TransmissionID)

		if err := sendFrame(&collectorv1.CollectorFrame{
			RequestId: uuid.Must(uuid.NewV7()).String(),
			Body:      &collectorv1.CollectorFrame_BeginCall{BeginCall: pc.BeginCall},
		}); err != nil {
			s.Outbox.MarkCallRetry(pc.TransmissionID, err.Error(), 5*time.Second)
			return err
		}

		// Wait for UploadReady, fast-path CallReceipt (duplicate), or Rejection.
		uploadID := ""
		done := false
		timer := time.NewTimer(15 * time.Second)
		for !done && uploadID == "" {
			select {
			case <-ctx.Done():
				timer.Stop()
				s.Outbox.MarkCallRetry(pc.TransmissionID, "context cancelled", 2*time.Second)
				return ctx.Err()
			case <-timer.C:
				s.Outbox.MarkCallRetry(pc.TransmissionID, "begin_call timeout", 5*time.Second)
				return errors.New("begin_call timeout")
			case ur := <-readyCh:
				if ur.TransmissionId == pc.TransmissionID {
					uploadID = ur.UploadId
				}
			case cr := <-receiptCh:
				if cr.TransmissionId == pc.TransmissionID {
					s.Outbox.MarkCallAcked(pc.TransmissionID, cr.CallId)
					done = true
				}
			case rej := <-rejCh:
				if rej.TransmissionId == pc.TransmissionID {
					if isQuarantineCode(codes.Code(rej.Code), rej.Reason) {
						s.Outbox.MarkCallQuarantined(pc.TransmissionID, rej.Reason)
					} else {
						s.Outbox.MarkCallRetry(pc.TransmissionID, rej.Reason, retryDelay(rej.RetryAfterMs))
					}
					done = true
				}
			}
		}
		timer.Stop()
		if done {
			continue
		}

		// Stream 64 KiB AudioChunks.
		for off := 0; off < len(wavBytes); off += chunkBytes {
			end := min(len(wavBytes), off+chunkBytes)
			if err := sendFrame(&collectorv1.CollectorFrame{
				RequestId: uuid.Must(uuid.NewV7()).String(),
				Body: &collectorv1.CollectorFrame_AudioChunk{
					AudioChunk: &collectorv1.AudioChunk{
						UploadId:    uploadID,
						OffsetBytes: int64(off),
						Data:        wavBytes[off:end],
					},
				},
			}); err != nil {
				s.Outbox.MarkCallRetry(pc.TransmissionID, err.Error(), 5*time.Second)
				return err
			}
		}

		// Send EndCall and wait for CallReceipt.
		if err := sendFrame(&collectorv1.CollectorFrame{
			RequestId: uuid.Must(uuid.NewV7()).String(),
			Body:      &collectorv1.CollectorFrame_EndCall{EndCall: &collectorv1.EndCall{UploadId: uploadID}},
		}); err != nil {
			s.Outbox.MarkCallRetry(pc.TransmissionID, err.Error(), 5*time.Second)
			return err
		}

		endTimer := time.NewTimer(30 * time.Second)
		for !done {
			select {
			case <-ctx.Done():
				endTimer.Stop()
				s.Outbox.MarkCallRetry(pc.TransmissionID, "context cancelled", 2*time.Second)
				return ctx.Err()
			case <-endTimer.C:
				s.Outbox.MarkCallRetry(pc.TransmissionID, "call_receipt timeout", 5*time.Second)
				return errors.New("call_receipt timeout")
			case cr := <-receiptCh:
				if cr.TransmissionId == pc.TransmissionID {
					s.Outbox.MarkCallAcked(pc.TransmissionID, cr.CallId)
					s.Logger.Info("call acknowledged", "transmission_id", pc.TransmissionID, "call_id", cr.CallId, "duplicate", cr.Duplicate)
					done = true
				}
			case rej := <-rejCh:
				if rej.TransmissionId == pc.TransmissionID || rej.UploadId == uploadID {
					if isQuarantineCode(codes.Code(rej.Code), rej.Reason) {
						s.Outbox.MarkCallQuarantined(pc.TransmissionID, rej.Reason)
						s.Logger.Warn("call quarantined by server", "transmission_id", pc.TransmissionID, "reason", rej.Reason, "field", rej.FieldPath)
					} else {
						s.Outbox.MarkCallRetry(pc.TransmissionID, rej.Reason, retryDelay(rej.RetryAfterMs))
					}
					done = true
				}
			}
		}
		endTimer.Stop()
	}
	return nil
}

func isQuarantineCode(c codes.Code, reason string) bool {
	if reason == "payload_too_large" {
		return true
	}
	switch c {
	case codes.InvalidArgument, codes.AlreadyExists:
		return true
	case codes.FailedPrecondition:
		return reason != "server_not_ready"
	default:
		return false
	}
}

func retryDelay(ms int64) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return 10 * time.Second
}
