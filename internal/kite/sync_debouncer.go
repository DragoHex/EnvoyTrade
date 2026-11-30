package kite

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	defaultSyncTimeout = 20 * time.Second
	defaultStaleAfter  = 45 * time.Second
)

// InnerSyncer is what DebouncedSyncer wraps.
type InnerSyncer interface {
	SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error
}

// DebouncedSyncer wraps an InnerSyncer and coalesces rapid sync requests
// for the same account, preventing concurrent or redundant upstream broker calls.
// Every background run is bounded by SyncTimeout and guarded against panics
// and stale in-flight locks.
type DebouncedSyncer struct {
	inner    InnerSyncer
	cooldown time.Duration

	// SyncTimeout bounds each per-account SyncAccountPortfolio invocation (default 20s).
	SyncTimeout time.Duration
	// StaleAfter resets an active flag if an uninterruptible sync gets wedged (default 45s).
	StaleAfter time.Duration
	// Logger logs sync panics, timeouts, and stale resets (defaults to slog.Default()).
	Logger *slog.Logger

	mu          sync.Mutex
	active      map[uuid.UUID]bool
	activeSince map[uuid.UUID]time.Time
	runSeq      map[uuid.UUID]uint64
	pending     map[uuid.UUID]bool
}

// NewDebouncedSyncer constructs a debounced portfolio syncer.
func NewDebouncedSyncer(inner InnerSyncer, cooldown time.Duration) *DebouncedSyncer {
	if cooldown <= 0 {
		cooldown = 500 * time.Millisecond
	}
	return &DebouncedSyncer{
		inner:       inner,
		cooldown:    cooldown,
		SyncTimeout: defaultSyncTimeout,
		StaleAfter:  defaultStaleAfter,
		active:      make(map[uuid.UUID]bool),
		activeSince: make(map[uuid.UUID]time.Time),
		runSeq:      make(map[uuid.UUID]uint64),
		pending:     make(map[uuid.UUID]bool),
	}
}

func (d *DebouncedSyncer) log() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

func (d *DebouncedSyncer) effectiveTimeout() time.Duration {
	if d.SyncTimeout > 0 {
		return d.SyncTimeout
	}
	return defaultSyncTimeout
}

func (d *DebouncedSyncer) effectiveStaleAfter() time.Duration {
	if d.StaleAfter > 0 {
		return d.StaleAfter
	}
	return defaultStaleAfter
}

// SyncAccountPortfolio schedules or runs a sync for accountID. If a sync is
// currently running for this account (and not stale), it marks that another run
// is needed and returns immediately.
func (d *DebouncedSyncer) SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error {
	now := time.Now()
	staleThreshold := d.effectiveStaleAfter()

	d.mu.Lock()
	if d.active[accountID] {
		since := d.activeSince[accountID]
		if since.IsZero() || now.Sub(since) < staleThreshold {
			d.pending[accountID] = true
			d.mu.Unlock()
			return nil
		}
		d.log().Warn("portfolio sync active state stale, resetting",
			"account_id", accountID,
			"stuck_for", now.Sub(since).String(),
		)
	}
	d.runSeq[accountID]++
	seq := d.runSeq[accountID]
	d.active[accountID] = true
	d.activeSince[accountID] = now
	d.pending[accountID] = false
	d.mu.Unlock()

	go d.run(accountID, seq)
	return nil
}

// SyncNow executes a bounded synchronous portfolio sync directly on the inner
// syncer and returns any error to the caller.
func (d *DebouncedSyncer) SyncNow(ctx context.Context, accountID uuid.UUID) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.effectiveTimeout())
		defer cancel()
	}
	return d.inner.SyncAccountPortfolio(ctx, accountID)
}

func (d *DebouncedSyncer) run(accountID uuid.UUID, seq uint64) {
	defer func() {
		if r := recover(); r != nil {
			d.log().Error("portfolio sync panicked", "account_id", accountID, "panic", r)
			d.mu.Lock()
			if d.runSeq[accountID] == seq {
				delete(d.active, accountID)
				delete(d.activeSince, accountID)
				delete(d.pending, accountID)
			}
			d.mu.Unlock()
		}
	}()

	timeout := d.effectiveTimeout()
	for {
		d.mu.Lock()
		d.activeSince[accountID] = time.Now()
		d.mu.Unlock()

		syncCtx, cancel := context.WithTimeout(context.Background(), timeout)
		err := d.inner.SyncAccountPortfolio(syncCtx, accountID)
		timedOut := syncCtx.Err() == context.DeadlineExceeded
		cancel()

		if err != nil && timedOut {
			d.log().Warn("portfolio sync timed out",
				"account_id", accountID,
				"timeout", timeout.String(),
				"error", err,
			)
		}

		if d.cooldown > 0 {
			time.Sleep(d.cooldown)
		}

		d.mu.Lock()
		if d.runSeq[accountID] != seq {
			// Superseded by a stale reset; leave the newer worker's state intact.
			d.mu.Unlock()
			return
		}
		if !d.pending[accountID] {
			delete(d.active, accountID)
			delete(d.activeSince, accountID)
			d.mu.Unlock()
			return
		}
		d.pending[accountID] = false
		d.mu.Unlock()
	}
}
