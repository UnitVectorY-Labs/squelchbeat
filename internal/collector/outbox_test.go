package collector

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	collectorv1 "github.com/UnitVectorY-Labs/squelchbeat/gen/collector/v1"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/audio"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOutboxDurabilityAndRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	ob, err := OpenOutbox(OutboxConfig{
		StateDir:       dir,
		MaxBytes:       10 << 20,
		MinFreeBytes:   1,
		OverflowPolicy: "stop_capture",
	})
	if err != nil {
		t.Fatalf("OpenOutbox: %v", err)
	}

	wav := audio.EncodePCM16WAV(16000, make([]int16, 1600))
	txID := uuid.Must(uuid.NewV7()).String()
	bc := &collectorv1.BeginCall{
		TransmissionId: txID,
		Meta: &collectorv1.CallMetadata{
			SystemSlug:   "county-p25",
			Protocol:     collectorv1.Protocol_PROTOCOL_P25,
			SiteSlug:     "site-a",
			StartedAt:    timestamppb.New(time.Now().Add(-2 * time.Second)),
			EndedAt:      timestamppb.New(time.Now()),
			FreqHz:       855000000,
			TalkgroupNum: 100,
		},
	}

	if err := ob.EnqueueCall("file1.json", bc, wav); err != nil {
		t.Fatalf("EnqueueCall: %v", err)
	}
	if !ob.HasSourceKey("file1.json") {
		t.Fatal("expected HasSourceKey to be true")
	}

	// Simulate crash mid-send.
	ob.MarkCallSending(txID)
	_ = ob.Close()

	// Reopen outbox: sending row must recover to pending.
	ob2, err := OpenOutbox(OutboxConfig{
		StateDir:       dir,
		MaxBytes:       10 << 20,
		MinFreeBytes:   1,
		OverflowPolicy: "stop_capture",
	})
	if err != nil {
		t.Fatalf("reopen OpenOutbox: %v", err)
	}
	defer func() { _ = ob2.Close() }()

	pending, err := ob2.NextPendingCalls(10)
	if err != nil || len(pending) != 1 || pending[0].TransmissionID != txID {
		t.Fatalf("expected 1 recovered pending call, got %+v err=%v", pending, err)
	}

	// Ack must delete local WAV when retention is 0.
	wavPath := filepath.Join(dir, "audio", pending[0].WAVRelPath)
	if _, err := os.Stat(wavPath); err != nil {
		t.Fatalf("expected WAV file to exist before ack: %v", err)
	}
	ob2.MarkCallAcked(txID, uuid.Must(uuid.NewV7()).String())
	if _, err := os.Stat(wavPath); !os.IsNotExist(err) {
		t.Fatalf("expected WAV file to be removed after ack, got err=%v", err)
	}
}
