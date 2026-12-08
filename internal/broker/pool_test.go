package broker_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"

	"github.com/google/uuid"
)

type dummyPoolBroker struct {
	id string
}

func (d *dummyPoolBroker) PlaceOrder(ctx context.Context, variety string, params broker.OrderParams) (broker.OrderResponse, error) {
	return broker.OrderResponse{OrderID: d.id}, nil
}
func (d *dummyPoolBroker) GetPositions(ctx context.Context) ([]broker.Position, error) { return nil, nil }
func (d *dummyPoolBroker) GetOpenOrders(ctx context.Context) ([]broker.Order, error)    { return nil, nil }
func (d *dummyPoolBroker) GetOrders(ctx context.Context) ([]broker.Order, error)        { return nil, nil }
func (d *dummyPoolBroker) GetOrderHistory(ctx context.Context, orderID string) ([]broker.Order, error) {
	return nil, nil
}
func (d *dummyPoolBroker) CancelOrder(ctx context.Context, variety, orderID string) (broker.OrderResponse, error) {
	return broker.OrderResponse{OrderID: orderID}, nil
}

func TestAccountPool_CacheHitAndReuse(t *testing.T) {
	var resolveCalls int64
	accID := uuid.New()

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		atomic.AddInt64(&resolveCalls, 1)
		return &dummyPoolBroker{id: fmt.Sprintf("broker-%s-%d", id, atomic.LoadInt64(&resolveCalls))}, nil
	}))

	ctx := context.Background()

	b1, err := pool.ResolveBroker(ctx, accID)
	if err != nil {
		t.Fatalf("first resolve failed: %v", err)
	}

	b2, err := pool.ResolveBroker(ctx, accID)
	if err != nil {
		t.Fatalf("second resolve failed: %v", err)
	}

	if b1 != b2 {
		t.Errorf("expected exact same broker pointer on cache hit, got %p and %p", b1, b2)
	}

	if atomic.LoadInt64(&resolveCalls) != 1 {
		t.Errorf("expected resolver called once, got %d", atomic.LoadInt64(&resolveCalls))
	}
	if pool.Count() != 1 {
		t.Errorf("expected count 1, got %d", pool.Count())
	}
}

func TestAccountPool_Evict(t *testing.T) {
	var resolveCalls int64
	accID := uuid.New()

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		count := atomic.AddInt64(&resolveCalls, 1)
		return &dummyPoolBroker{id: fmt.Sprintf("broker-%s-%d", id, count)}, nil
	}))

	ctx := context.Background()

	b1, _ := pool.ResolveBroker(ctx, accID)
	pool.Evict(accID)

	if pool.Count() != 0 {
		t.Errorf("expected count 0 after evict, got %d", pool.Count())
	}

	b2, _ := pool.ResolveBroker(ctx, accID)

	if b1 == b2 {
		t.Errorf("expected different broker pointer after eviction, got identical %p", b1)
	}

	if atomic.LoadInt64(&resolveCalls) != 2 {
		t.Errorf("expected resolver called twice after evict, got %d", atomic.LoadInt64(&resolveCalls))
	}
}

func TestAccountPool_EvictAll(t *testing.T) {
	acc1 := uuid.New()
	acc2 := uuid.New()

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		return &dummyPoolBroker{id: id.String()}, nil
	}))

	ctx := context.Background()
	_, _ = pool.ResolveBroker(ctx, acc1)
	_, _ = pool.ResolveBroker(ctx, acc2)

	if pool.Count() != 2 {
		t.Fatalf("expected count 2, got %d", pool.Count())
	}

	pool.EvictAll()

	if pool.Count() != 0 {
		t.Fatalf("expected count 0 after EvictAll, got %d", pool.Count())
	}
}

func TestAccountPool_ResolverErrorNotCached(t *testing.T) {
	var resolveCalls int64
	errExpected := errors.New("broker unavailable")
	accID := uuid.New()

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		count := atomic.AddInt64(&resolveCalls, 1)
		if count == 1 {
			return nil, errExpected
		}
		return &dummyPoolBroker{id: "recovered"}, nil
	}))

	ctx := context.Background()

	_, err := pool.ResolveBroker(ctx, accID)
	if !errors.Is(err, errExpected) {
		t.Fatalf("expected errExpected, got %v", err)
	}
	if pool.Count() != 0 {
		t.Errorf("error should not be cached in pool, count=%d", pool.Count())
	}

	// Next call should retry resolver and succeed
	b, err := pool.ResolveBroker(ctx, accID)
	if err != nil {
		t.Fatalf("second resolve should succeed, got %v", err)
	}
	if b == nil {
		t.Fatal("expected non-nil broker")
	}
	if pool.Count() != 1 {
		t.Errorf("expected count 1 after success, got %d", pool.Count())
	}
}

func TestAccountPool_ConcurrentAccess(t *testing.T) {
	accs := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		return &dummyPoolBroker{id: id.String()}, nil
	}))

	ctx := context.Background()
	var wg sync.WaitGroup

	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			targetID := accs[idx%len(accs)]
			if idx%10 == 0 {
				pool.Evict(targetID)
			} else {
				b, err := pool.ResolveBroker(ctx, targetID)
				if err != nil || b == nil {
					t.Errorf("concurrent resolve error: %v", err)
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestAccountPool_DifferentAccountsResolveConcurrently(t *testing.T) {
	accA := uuid.New()
	accB := uuid.New()
	accC := uuid.New()

	aStarted := make(chan struct{})
	releaseA := make(chan struct{})

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		if id == accA {
			close(aStarted)
			<-releaseA
		}
		return &dummyPoolBroker{id: id.String()}, nil
	}))

	ctx := context.Background()
	// Pre-warm accC so we also verify cache-hit RLock is never blocked by accA.
	if _, err := pool.ResolveBroker(ctx, accC); err != nil {
		t.Fatalf("prewarm accC: %v", err)
	}

	aDone := make(chan error, 1)
	go func() {
		_, err := pool.ResolveBroker(ctx, accA)
		aDone <- err
	}()

	<-aStarted

	bDone := make(chan error, 1)
	go func() {
		if _, err := pool.ResolveBroker(ctx, accC); err != nil {
			bDone <- err
			return
		}
		_, err := pool.ResolveBroker(ctx, accB)
		bDone <- err
	}()

	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("resolve accC/accB failed: %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		close(releaseA)
		t.Fatal("Account B/C blocked while Account A was resolving")
	}

	close(releaseA)
	if err := <-aDone; err != nil {
		t.Fatalf("resolve accA failed: %v", err)
	}
}

func TestAccountPool_SameAccountCoalesces(t *testing.T) {
	accID := uuid.New()
	var calls int64
	gate := make(chan struct{})
	firstEntered := make(chan struct{}, 1)

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		n := atomic.AddInt64(&calls, 1)
		if n == 1 {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			<-gate
		}
		return &dummyPoolBroker{id: fmt.Sprintf("b-%d", n)}, nil
	}))

	const workers = 5
	results := make([]broker.Broker, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = pool.ResolveBroker(context.Background(), accID)
		}(i)
	}

	<-firstEntered
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Fatalf("expected 1 resolver call for concurrent same-account misses, got %d", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d err: %v", i, errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d got different broker pointer %p vs %p", i, results[i], results[0])
		}
	}
}

func TestAccountPool_EvictDuringInFlightResolve_DoesNotCacheStale(t *testing.T) {
	accID := uuid.New()
	var calls int64
	inFlightStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		n := atomic.AddInt64(&calls, 1)
		if n == 1 {
			close(inFlightStarted)
			<-releaseFirst
			return &dummyPoolBroker{id: "stale"}, nil
		}
		return &dummyPoolBroker{id: "fresh"}, nil
	}))

	ctx := context.Background()
	firstDone := make(chan broker.Broker, 1)
	go func() {
		b, _ := pool.ResolveBroker(ctx, accID)
		firstDone <- b
	}()

	<-inFlightStarted

	evictDone := make(chan struct{})
	go func() {
		pool.Evict(accID)
		close(evictDone)
	}()

	select {
	case <-evictDone:
	case <-time.After(300 * time.Millisecond):
		close(releaseFirst)
		t.Fatal("Evict blocked while ResolveBroker was in-flight")
	}

	close(releaseFirst)
	<-firstDone

	if pool.Count() != 0 {
		t.Fatalf("expected stale in-flight broker not to be cached after Evict, count=%d", pool.Count())
	}

	b2, err := pool.ResolveBroker(ctx, accID)
	if err != nil {
		t.Fatalf("second resolve failed: %v", err)
	}
	if b2.(*dummyPoolBroker).id != "fresh" {
		t.Fatalf("expected fresh broker after Evict, got %q", b2.(*dummyPoolBroker).id)
	}
}

func TestAccountPool_EvictAllDuringInFlightResolve_DoesNotCacheStale(t *testing.T) {
	accID := uuid.New()
	var calls int64
	inFlightStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		n := atomic.AddInt64(&calls, 1)
		if n == 1 {
			close(inFlightStarted)
			<-releaseFirst
			return &dummyPoolBroker{id: "stale"}, nil
		}
		return &dummyPoolBroker{id: "fresh"}, nil
	}))

	ctx := context.Background()
	firstDone := make(chan struct{})
	go func() {
		_, _ = pool.ResolveBroker(ctx, accID)
		close(firstDone)
	}()

	<-inFlightStarted

	evictDone := make(chan struct{})
	go func() {
		pool.EvictAll()
		close(evictDone)
	}()

	select {
	case <-evictDone:
	case <-time.After(300 * time.Millisecond):
		close(releaseFirst)
		t.Fatal("EvictAll blocked while ResolveBroker was in-flight")
	}

	close(releaseFirst)
	<-firstDone

	if pool.Count() != 0 {
		t.Fatalf("expected stale in-flight broker not to be cached after EvictAll, count=%d", pool.Count())
	}

	b2, err := pool.ResolveBroker(ctx, accID)
	if err != nil {
		t.Fatalf("second resolve failed: %v", err)
	}
	if b2.(*dummyPoolBroker).id != "fresh" {
		t.Fatalf("expected fresh broker after EvictAll, got %q", b2.(*dummyPoolBroker).id)
	}
}

func TestAccountPool_ResolveBroker_RespectsContextCancelWhileWaitingOnLock(t *testing.T) {
	accID := uuid.New()
	inFlightStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		select {
		case <-inFlightStarted:
		default:
			close(inFlightStarted)
		}
		<-releaseFirst
		return &dummyPoolBroker{id: "ok"}, nil
	}))

	firstDone := make(chan error, 1)
	go func() {
		_, err := pool.ResolveBroker(context.Background(), accID)
		firstDone <- err
	}()

	<-inFlightStarted

	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := pool.ResolveBroker(waitCtx, accID)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		close(releaseFirst)
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 200*time.Millisecond {
		close(releaseFirst)
		t.Fatalf("ResolveBroker waited too long (%v) instead of honoring ctx deadline", elapsed)
	}

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first resolve failed: %v", err)
	}
}

func TestAccountPool_SkipBrokerSync_DoesNotCacheUnsyncedBroker(t *testing.T) {
	accID := uuid.New()
	var calls int64

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		n := atomic.AddInt64(&calls, 1)
		if domain.ShouldSkipBrokerSync(ctx) {
			return &dummyPoolBroker{id: fmt.Sprintf("unsynced-%d", n)}, nil
		}
		return &dummyPoolBroker{id: fmt.Sprintf("synced-%d", n)}, nil
	}))

	b1, err := pool.ResolveBroker(domain.WithSkipBrokerSync(context.Background()), accID)
	if err != nil {
		t.Fatalf("skip-sync resolve failed: %v", err)
	}
	if b1.(*dummyPoolBroker).id != "unsynced-1" {
		t.Fatalf("got %q, want unsynced-1", b1.(*dummyPoolBroker).id)
	}
	if pool.Count() != 0 {
		t.Fatalf("expected pool count 0 after skip-sync miss, got %d", pool.Count())
	}

	b2, err := pool.ResolveBroker(context.Background(), accID)
	if err != nil {
		t.Fatalf("normal resolve failed: %v", err)
	}
	if b2.(*dummyPoolBroker).id != "synced-2" {
		t.Fatalf("got %q, want synced-2", b2.(*dummyPoolBroker).id)
	}
	if pool.Count() != 1 {
		t.Fatalf("expected pool count 1 after normal resolve, got %d", pool.Count())
	}
}

func TestAccountPool_SkipBrokerSync_ReturnsExistingCachedBroker(t *testing.T) {
	accID := uuid.New()
	var calls int64

	pool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		n := atomic.AddInt64(&calls, 1)
		return &dummyPoolBroker{id: fmt.Sprintf("cached-%d", n)}, nil
	}))

	b1, err := pool.ResolveBroker(context.Background(), accID)
	if err != nil {
		t.Fatalf("warm resolve failed: %v", err)
	}

	b2, err := pool.ResolveBroker(domain.WithSkipBrokerSync(context.Background()), accID)
	if err != nil {
		t.Fatalf("skip-sync resolve on warm cache failed: %v", err)
	}
	if b1 != b2 {
		t.Fatalf("expected cached broker pointer %p, got %p", b1, b2)
	}
	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Fatalf("expected 1 resolver call, got %d", got)
	}
}
