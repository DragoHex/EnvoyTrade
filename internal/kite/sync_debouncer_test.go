package kite_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/kite"

	"github.com/google/uuid"
)

type mockSyncer struct {
	calls atomic.Int32
}

func (m *mockSyncer) SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error {
	m.calls.Add(1)
	time.Sleep(50 * time.Millisecond)
	return nil
}

type configurableSyncer struct {
	fn func(ctx context.Context, accountID uuid.UUID) error
}

func (c *configurableSyncer) SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error {
	return c.fn(ctx, accountID)
}

func TestDebouncedSyncer_CoalescesRapidCalls(t *testing.T) {
	inner := &mockSyncer{}
	debouncer := kite.NewDebouncedSyncer(inner, 50*time.Millisecond)

	accountID := uuid.New()

	// Fire 10 rapid sync calls
	for i := 0; i < 10; i++ {
		_ = debouncer.SyncAccountPortfolio(context.Background(), accountID)
	}

	// Wait for execution to settle
	time.Sleep(250 * time.Millisecond)

	// Calls should have coalesced to at most 2 runs (first one + 1 pending rerun)
	calls := inner.calls.Load()
	if calls > 2 {
		t.Fatalf("expected <= 2 calls due to coalescing, got %d", calls)
	}
	if calls < 1 {
		t.Fatalf("expected at least 1 call, got %d", calls)
	}
}

func TestDebouncedSyncer_SyncNow_ExecutesSynchronously(t *testing.T) {
	var executed atomic.Bool
	inner := &configurableSyncer{
		fn: func(ctx context.Context, _ uuid.UUID) error {
			time.Sleep(20 * time.Millisecond)
			executed.Store(true)
			return nil
		},
	}
	debouncer := kite.NewDebouncedSyncer(inner, 10*time.Millisecond)

	if err := debouncer.SyncNow(context.Background(), uuid.New()); err != nil {
		t.Fatalf("SyncNow failed: %v", err)
	}
	if !executed.Load() {
		t.Fatal("expected SyncNow to complete before returning")
	}
}

func TestDebouncedSyncer_SyncNow_PropagatesError(t *testing.T) {
	wantErr := errors.New("broker timeout")
	inner := &configurableSyncer{
		fn: func(ctx context.Context, _ uuid.UUID) error {
			return wantErr
		},
	}
	debouncer := kite.NewDebouncedSyncer(inner, 10*time.Millisecond)

	err := debouncer.SyncNow(context.Background(), uuid.New())
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected %v, got %v", wantErr, err)
	}
}

func TestDebouncedSyncer_SyncTimeout_UnblocksStuckSync(t *testing.T) {
	var attempts atomic.Int32
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, nil))

	inner := &configurableSyncer{
		fn: func(ctx context.Context, _ uuid.UUID) error {
			n := attempts.Add(1)
			if n == 1 {
				// Hang until syncTimeout cancels ctx
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	}
	debouncer := kite.NewDebouncedSyncer(inner, 5*time.Millisecond)
	debouncer.SyncTimeout = 40 * time.Millisecond
	debouncer.Logger = logger

	id := uuid.New()
	_ = debouncer.SyncAccountPortfolio(context.Background(), id)

	// Wait for first attempt to time out and clear active state
	time.Sleep(120 * time.Millisecond)

	// Second call must NOT be wedged behind first
	_ = debouncer.SyncAccountPortfolio(context.Background(), id)
	time.Sleep(50 * time.Millisecond)

	if attempts.Load() < 2 {
		t.Fatalf("expected second sync to run after timeout cleared active state, attempts=%d", attempts.Load())
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "timed out") {
		t.Fatalf("expected timeout warning in logs, got %q", logs)
	}
}

func TestDebouncedSyncer_PanicRecoveredAndClearsState(t *testing.T) {
	var attempts atomic.Int32
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, nil))

	inner := &configurableSyncer{
		fn: func(ctx context.Context, _ uuid.UUID) error {
			if attempts.Add(1) == 1 {
				panic("unexpected nil margin slice")
			}
			return nil
		},
	}
	debouncer := kite.NewDebouncedSyncer(inner, 5*time.Millisecond)
	debouncer.Logger = logger

	id := uuid.New()
	_ = debouncer.SyncAccountPortfolio(context.Background(), id)
	time.Sleep(60 * time.Millisecond)

	_ = debouncer.SyncAccountPortfolio(context.Background(), id)
	time.Sleep(60 * time.Millisecond)

	if attempts.Load() < 2 {
		t.Fatalf("expected recovery after panic so subsequent sync ran, attempts=%d", attempts.Load())
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "panicked") {
		t.Fatalf("expected panic log entry, got %q", logs)
	}
}

func TestDebouncedSyncer_PerAccountIsolation(t *testing.T) {
	accA := uuid.New()
	accB := uuid.New()
	var bRan atomic.Bool
	releaseA := make(chan struct{})

	inner := &configurableSyncer{
		fn: func(ctx context.Context, accountID uuid.UUID) error {
			if accountID == accA {
				select {
				case <-releaseA:
				case <-ctx.Done():
				}
				return nil
			}
			if accountID == accB {
				bRan.Store(true)
			}
			return nil
		},
	}
	debouncer := kite.NewDebouncedSyncer(inner, 5*time.Millisecond)
	debouncer.SyncTimeout = 500 * time.Millisecond

	_ = debouncer.SyncAccountPortfolio(context.Background(), accA)
	_ = debouncer.SyncAccountPortfolio(context.Background(), accB)

	time.Sleep(50 * time.Millisecond)
	if !bRan.Load() {
		close(releaseA)
		t.Fatal("account B sync was blocked by account A")
	}
	close(releaseA)
}

func TestDebouncedSyncer_StaleActiveReset(t *testing.T) {
	var attempts atomic.Int32
	gate1 := make(chan struct{})
	done2 := make(chan struct{})
	var logBuf bytes.Buffer
	var logMu sync.Mutex

	inner := &configurableSyncer{
		fn: func(ctx context.Context, _ uuid.UUID) error {
			if attempts.Add(1) == 1 {
				// Simulate an inner call ignoring ctx while staleAfter trips
				<-gate1
				return nil
			}
			close(done2)
			return nil
		},
	}
	debouncer := kite.NewDebouncedSyncer(inner, 5*time.Millisecond)
	debouncer.SyncTimeout = 5 * time.Second
	debouncer.StaleAfter = 35 * time.Millisecond
	debouncer.Logger = slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, nil))

	id := uuid.New()
	_ = debouncer.SyncAccountPortfolio(context.Background(), id)
	time.Sleep(60 * time.Millisecond)

	// Next call sees activeSince > StaleAfter, resets stale lock, and dispatches attempt #2
	_ = debouncer.SyncAccountPortfolio(context.Background(), id)

	select {
	case <-done2:
	case <-time.After(300 * time.Millisecond):
		close(gate1)
		t.Fatal("expected stale active reset to allow second sync to run")
	}
	close(gate1)
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
