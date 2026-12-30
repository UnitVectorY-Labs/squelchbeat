package collector

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestShipperBackoffResetsAfterHealthySession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	attempt := 0

	s := &Shipper{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		nowFn:  func() time.Time { return now },
		randN:  func(int64) int64 { return 0 },
		sleepFn: func(_ context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			if len(sleeps) >= 6 {
				cancel()
				return false
			}
			return true
		},
		sessionFn: func(_ context.Context, onConnected func()) error {
			attempt++
			switch attempt {
			case 1, 2, 3:
				// Dial failures before Welcome.
				return errors.New("dial timeout")
			case 4:
				// Connects and stays healthy past minHealthySession before server restarts.
				onConnected()
				now = now.Add(minHealthySession + 5*time.Second)
				return errors.New("graceful_stop")
			default:
				// Subsequent dial failures should start fresh from 1s -> 2s.
				return errors.New("dial timeout")
			}
		},
	}

	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}

	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		1 * time.Second, // reset after healthy session
		2 * time.Second,
		4 * time.Second,
	}
	if len(sleeps) != len(want) {
		t.Fatalf("got %d sleeps (%v), want %d (%v)", len(sleeps), sleeps, len(want), want)
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Errorf("sleep[%d] = %v, want %v (all: %v)", i, sleeps[i], want[i], sleeps)
		}
	}
}

func TestShipperBackoffDoesNotResetAfterShortSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration

	s := &Shipper{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		nowFn:  func() time.Time { return now },
		randN:  func(int64) int64 { return 0 },
		sleepFn: func(_ context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			if len(sleeps) >= 4 {
				cancel()
				return false
			}
			return true
		},
		sessionFn: func(_ context.Context, onConnected func()) error {
			// Connects, then immediately drops before minHealthySession.
			onConnected()
			now = now.Add(minHealthySession - time.Second)
			return errors.New("aborted")
		},
	}

	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}

	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
	}
	if len(sleeps) != len(want) {
		t.Fatalf("got %d sleeps (%v), want %d (%v)", len(sleeps), sleeps, len(want), want)
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Errorf("sleep[%d] = %v, want %v (all: %v)", i, sleeps[i], want[i], sleeps)
		}
	}
}

func TestShipperBackoffCapsAtMaxAndAppliesJitter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var sleeps []time.Duration
	s := &Shipper{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		// Always return maximum jitter (n - 1).
		randN: func(n int64) int64 { return n - 1 },
		sleepFn: func(_ context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			if len(sleeps) >= 12 {
				cancel()
				return false
			}
			return true
		},
		sessionFn: func(_ context.Context, _ func()) error {
			return errors.New("unavailable")
		},
	}

	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run returned unexpected error: %v", err)
	}

	if len(sleeps) != 12 {
		t.Fatalf("got %d sleeps, want 12", len(sleeps))
	}
	// First delay with max jitter should be strictly above 1s and within 1s + 1s/3.
	if sleeps[0] <= initialReconnectBackoff || sleeps[0] >= initialReconnectBackoff+initialReconnectBackoff/3 {
		t.Errorf("first jittered delay = %v, want in (%v, %v)", sleeps[0], initialReconnectBackoff, initialReconnectBackoff+initialReconnectBackoff/3)
	}
	// Later delays must never exceed maxReconnectBackoff even with jitter.
	for i, d := range sleeps {
		if d > maxReconnectBackoff {
			t.Errorf("sleep[%d] = %v exceeds maxReconnectBackoff %v", i, d, maxReconnectBackoff)
		}
	}
	if sleeps[len(sleeps)-1] != maxReconnectBackoff {
		t.Errorf("final capped delay = %v, want %v", sleeps[len(sleeps)-1], maxReconnectBackoff)
	}
}

func TestShipperRunExitsOnCancelDuringSleep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	s := &Shipper{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		randN:  func(int64) int64 { return 0 },
		sessionFn: func(_ context.Context, _ func()) error {
			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()
			return errors.New("disconnected")
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- s.Run(ctx)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit promptly after context cancellation")
	}
}

func TestCryptoRandInt64N(t *testing.T) {
	if got := cryptoRandInt64N(0); got != 0 {
		t.Errorf("cryptoRandInt64N(0) = %d, want 0", got)
	}
	if got := cryptoRandInt64N(-5); got != 0 {
		t.Errorf("cryptoRandInt64N(-5) = %d, want 0", got)
	}
	for range 32 {
		got := cryptoRandInt64N(100)
		if got < 0 || got >= 100 {
			t.Fatalf("cryptoRandInt64N(100) = %d, want in [0, 100)", got)
		}
	}
}
