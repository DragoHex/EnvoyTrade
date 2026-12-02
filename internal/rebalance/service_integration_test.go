//go:build integration

package rebalance_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"
	"envoytrade/internal/kite/fake"
	"envoytrade/internal/rebalance"
	"envoytrade/internal/store/postgres"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

type intBrokerResolver struct {
	brokers map[uuid.UUID]broker.Broker
}

func (r *intBrokerResolver) ResolveBroker(_ context.Context, accountID uuid.UUID) (broker.Broker, error) {
	if b, ok := r.brokers[accountID]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("broker not found for %s", accountID)
}

type placeFailBroker struct {
	*fake.Broker
	placeErr error
}

func (b *placeFailBroker) PlaceOrder(ctx context.Context, variety string, params broker.OrderParams) (broker.OrderResponse, error) {
	if b.placeErr != nil {
		return broker.OrderResponse{}, b.placeErr
	}
	return b.Broker.PlaceOrder(ctx, variety, params)
}

type seqOrderBroker struct {
	*fake.Broker
	seq int
}

func (b *seqOrderBroker) PlaceOrder(ctx context.Context, variety string, params broker.OrderParams) (broker.OrderResponse, error) {
	b.seq++
	resp, err := b.Broker.PlaceOrder(ctx, variety, params)
	if err != nil {
		return resp, err
	}
	return broker.OrderResponse{OrderID: fmt.Sprintf("%s-%d", b.OrderID, b.seq)}, nil
}

func setupRebalanceIntegrationDB(t *testing.T) (*postgres.Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()

	container, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("envoytrade_test"),
		tcpostgres.WithUsername("envoytrade"),
		tcpostgres.WithPassword("envoytrade"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Logf("terminate postgres container: %v", err)
		}
	})

	connStr, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}

	pool, err := postgres.NewPool(ctx, connStr)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	store := postgres.New(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	return store, pool
}

func seedGroupAndFollower(t *testing.T, store *postgres.Store, pool *pgxpool.Pool, cloneFactor string, maxQty *int, enabled bool) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	masterID := uuid.New()
	groupID := uuid.New()
	followerID := uuid.New()

	if err := store.CreateAccount(ctx, masterID, "Master", "master", "kite", "M-"+masterID.String()[:6], "k1", "s1", "10.0.0.1"); err != nil {
		t.Fatalf("CreateAccount master: %v", err)
	}
	if err := store.CreateGroup(ctx, groupID, "Group-"+groupID.String()[:6], masterID); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := store.CreateAccount(ctx, followerID, "Follower", "follower", "kite", "F-"+followerID.String()[:6], "k2", "s2", "10.0.0.2"); err != nil {
		t.Fatalf("CreateAccount follower: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE accounts SET active = $2 WHERE id = $1`, followerID, enabled); err != nil {
		t.Fatalf("set follower enabled: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO follow_links (follower_id, group_id, clone_factor, max_qty_per_order, enabled)
		VALUES ($1, $2, $3::numeric, $4, $5)
	`, followerID, groupID, cloneFactor, maxQty, enabled); err != nil {
		t.Fatalf("insert follow_links: %v", err)
	}
	return groupID, masterID, followerID
}

func seedInstrument(t *testing.T, pool *pgxpool.Pool, token int64, exchange, symbol string, lotSize int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO instruments (instrument_token, broker, exchange, tradingsymbol, lot_size, tick_size)
		VALUES ($1, 'kite', $2, $3, $4, 0.05)
	`, token, exchange, symbol, lotSize); err != nil {
		t.Fatalf("insert instrument %s:%s: %v", exchange, symbol, err)
	}
}

func TestIntegration_Rebalance_MultiSymbolSameSecond_PersistsAllFollowerOrders(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	groupID, masterID, followerID := seedGroupAndFollower(t, store, pool, "1.0", nil, true)
	seedInstrument(t, pool, 1001, "NFO", "NIFTY26OCTFUT", 75)
	seedInstrument(t, pool, 1002, "NSE", "RELIANCE", 1)

	mBroker := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	fBroker := &seqOrderBroker{Broker: &fake.Broker{OrderID: "ORD-REBAL"}}

	svc := rebalance.NewService(store, &intBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:   mBroker,
			followerID: fBroker,
		},
	}, nil, nil)

	res, err := svc.RebalanceGroup(ctx, groupID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup: %v", err)
	}
	if res.Status != "completed" || res.OrdersPlaced != 2 {
		t.Fatalf("expected completed with 2 orders placed, got status=%s orders_placed=%d errors=%v", res.Status, res.OrdersPlaced, res.Errors)
	}

	// Both rebalance orders must be persisted in follower_orders with distinct idempotency_tags.
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM follower_orders
		WHERE follower_id = $1 AND origin = 'rebalance' AND broker_order_id IS NOT NULL AND placed_qty > 0
	`, followerID).Scan(&count); err != nil {
		t.Fatalf("query follower_orders: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 placed follower_orders rows in Postgres for multi-symbol rebalance, got %d", count)
	}
}

func TestIntegration_Rebalance_ShortAndFlipPositions_ClearsImbalance(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	groupID, masterID, followerID := seedGroupAndFollower(t, store, pool, "1.0", nil, true)
	seedInstrument(t, pool, 1001, "NFO", "NIFTY26OCTFUT", 75)

	// Master is short -75, follower is long +75 -> requires SELL 150 to flip to -75.
	mBroker := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: -75},
		},
	}
	fBroker := &fake.Broker{
		OrderID: "ORD-FLIP-1",
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}

	svc := rebalance.NewService(store, &intBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:   mBroker,
			followerID: fBroker,
		},
	}, nil, nil)

	diff, err := svc.ComputeGroupDiff(ctx, groupID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff: %v", err)
	}
	if len(diff.Drifts) != 1 || len(diff.Drifts[0].Symbols) != 1 {
		t.Fatalf("expected 1 drifting symbol, got %+v", diff.Drifts)
	}
	sd := diff.Drifts[0].Symbols[0]
	if sd.TargetQty != -75 || sd.DriftQty != -150 || sd.Action != "SELL" {
		t.Fatalf("unexpected short flip drift: %+v", sd)
	}

	res, err := svc.RebalanceGroup(ctx, groupID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup: %v", err)
	}
	if res.Status != "completed" || res.OrdersPlaced != 1 {
		t.Fatalf("expected 1 order placed, got %+v", res)
	}
	if len(fBroker.Calls) != 1 || fBroker.Calls[0].TransactionType != "SELL" || fBroker.Calls[0].Quantity != 150 {
		t.Errorf("expected SELL 150 broker call, got %+v", fBroker.Calls)
	}

	var hasImbalance bool
	if err := pool.QueryRow(ctx, `SELECT has_imbalance FROM groups WHERE id = $1`, groupID).Scan(&hasImbalance); err != nil {
		t.Fatalf("query groups.has_imbalance: %v", err)
	}
	if hasImbalance {
		t.Errorf("expected groups.has_imbalance = false after rebalance")
	}
}

func TestIntegration_Rebalance_CloneFactorMaxQtyAndBelowOneLot(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	maxQty := 150
	groupID, masterID, followerID := seedGroupAndFollower(t, store, pool, "0.5", &maxQty, true)
	seedInstrument(t, pool, 1001, "NFO", "NIFTY26OCTFUT", 75)
	seedInstrument(t, pool, 1002, "NFO", "BANKNIFTY26OCTFUT", 30)

	// Master has:
	// - NIFTY26OCTFUT: 450 * 0.5 = 225 -> capped at maxQty=150
	// - BANKNIFTY26OCTFUT: 30 * 0.5 = 15 (< 1 lot of 30) -> targetQty = 0 (ReasonBelowOneLot)
	mBroker := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 450},
			{Exchange: "NFO", Tradingsymbol: "BANKNIFTY26OCTFUT", Product: "NRML", Quantity: 30},
		},
	}
	fBroker := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "BANKNIFTY26OCTFUT", Product: "NRML", Quantity: 30},
		},
	}

	svc := rebalance.NewService(store, &intBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:   mBroker,
			followerID: fBroker,
		},
	}, nil, nil)

	diff, err := svc.ComputeGroupDiff(ctx, groupID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff: %v", err)
	}
	if len(diff.Drifts) != 1 {
		t.Fatalf("expected 1 drifting follower, got %d", len(diff.Drifts))
	}

	bySym := map[string]domain.SymbolDrift{}
	for _, s := range diff.Drifts[0].Symbols {
		bySym[s.Tradingsymbol] = s
	}
	if got := bySym["NIFTY26OCTFUT"]; got.TargetQty != 150 || got.DriftQty != 150 || got.Action != "BUY" {
		t.Errorf("NIFTY26OCTFUT drift mismatch: %+v", got)
	}
	if got := bySym["BANKNIFTY26OCTFUT"]; got.TargetQty != 0 || got.DriftQty != -30 || got.Action != "SELL" {
		t.Errorf("BANKNIFTY26OCTFUT below-one-lot drift mismatch: %+v", got)
	}
}

func TestIntegration_Rebalance_BrokerRejection_MarksOrderRejectedAndKeepsImbalance(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	groupID, masterID, followerID := seedGroupAndFollower(t, store, pool, "1.0", nil, true)
	seedInstrument(t, pool, 1001, "NFO", "NIFTY26OCTFUT", 75)

	mBroker := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}
	fBroker := &placeFailBroker{
		Broker:   &fake.Broker{},
		placeErr: errors.New("RMS:Margin Exceeds"),
	}

	svc := rebalance.NewService(store, &intBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:   mBroker,
			followerID: fBroker,
		},
	}, nil, nil)

	res, err := svc.RebalanceGroup(ctx, groupID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup: %v", err)
	}
	if res.Status != "partial" || res.OrdersPlaced != 0 || len(res.Errors) != 1 {
		t.Fatalf("expected partial failure, got %+v", res)
	}

	var status, errMsg string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(terminal_status, ''), COALESCE(last_error, '')
		FROM follower_orders
		WHERE follower_id = $1 AND origin = 'rebalance'
		ORDER BY id DESC LIMIT 1
	`, followerID).Scan(&status, &errMsg); err != nil {
		t.Fatalf("query follower_orders: %v", err)
	}
	if status != "REJECTED" || errMsg == "" {
		t.Errorf("expected REJECTED order with last_error, got terminal_status=%q last_error=%q", status, errMsg)
	}

	var hasImbalance bool
	if err := pool.QueryRow(ctx, `SELECT has_imbalance FROM groups WHERE id = $1`, groupID).Scan(&hasImbalance); err != nil {
		t.Fatalf("query groups.has_imbalance: %v", err)
	}
	if !hasImbalance {
		t.Errorf("expected groups.has_imbalance = true to remain set after broker rejection")
	}
}

func TestIntegration_Rebalance_MasterAccountReturnsNotFound(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	_, masterID, _ := seedGroupAndFollower(t, store, pool, "1.0", nil, true)
	svc := rebalance.NewService(store, &intBrokerResolver{brokers: map[uuid.UUID]broker.Broker{}}, nil, nil)

	if _, err := svc.ComputeAccountDiff(ctx, masterID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("ComputeAccountDiff on master: expected ErrNotFound, got %v", err)
	}
	if _, err := svc.RebalanceAccount(ctx, masterID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("RebalanceAccount on master: expected ErrNotFound, got %v", err)
	}
}

type slowIntBroker struct {
	*fake.Broker
	delay time.Duration
}

func (b *slowIntBroker) GetPositions(ctx context.Context) ([]broker.Position, error) {
	if b.delay > 0 {
		select {
		case <-time.After(b.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.Broker.GetPositions(ctx)
}

func seedAdditionalFollower(t *testing.T, store *postgres.Store, pool *pgxpool.Pool, groupID uuid.UUID, tag string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	fID := uuid.New()
	if err := store.CreateAccount(ctx, fID, "Follower "+tag, "follower", "kite", "F-"+tag+"-"+fID.String()[:6], "k-"+tag, "s-"+tag, "10.0.1."+tag); err != nil {
		t.Fatalf("CreateAccount follower %s: %v", tag, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO follow_links (follower_id, group_id, clone_factor, enabled)
		VALUES ($1, $2, 1.0, true)
	`, fID, groupID); err != nil {
		t.Fatalf("insert follow_link %s: %v", tag, err)
	}
	return fID
}

func TestIntegration_ComputeGroupDiff_ParallelWithAccountPool(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	groupID, masterID, f1 := seedGroupAndFollower(t, store, pool, "1.0", nil, true)
	f2 := seedAdditionalFollower(t, store, pool, groupID, "2")
	f3 := seedAdditionalFollower(t, store, pool, groupID, "3")
	f4 := seedAdditionalFollower(t, store, pool, groupID, "4")
	seedInstrument(t, pool, 1001, "NFO", "NIFTY26OCTFUT", 75)

	brokers := map[uuid.UUID]broker.Broker{
		masterID: &slowIntBroker{
			Broker: &fake.Broker{Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75}}},
			delay:  60 * time.Millisecond,
		},
		f1: &slowIntBroker{Broker: &fake.Broker{}, delay: 60 * time.Millisecond},
		f2: &slowIntBroker{Broker: &fake.Broker{}, delay: 60 * time.Millisecond},
		f3: &slowIntBroker{Broker: &fake.Broker{}, delay: 60 * time.Millisecond},
		f4: &slowIntBroker{Broker: &fake.Broker{}, delay: 60 * time.Millisecond},
	}

	acctPool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		time.Sleep(60 * time.Millisecond)
		b, ok := brokers[id]
		if !ok {
			return nil, domain.ErrNotFound
		}
		return b, nil
	}))

	svc := rebalance.NewService(store, acctPool, nil, nil)

	start := time.Now()
	diff, err := svc.ComputeGroupDiff(ctx, groupID)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ComputeGroupDiff: %v", err)
	}
	// 5 cold-cache resolves (60ms each) + 5 GetPositions (60ms each) would take >= 600ms sequentially.
	if elapsed >= 350*time.Millisecond {
		t.Fatalf("expected parallel AccountPool + GetPositions (<350ms), took %v", elapsed)
	}
	if diff.FollowersEvaluated != 4 || diff.FollowersWithDrift != 4 {
		t.Fatalf("expected 4 drifting followers, got evaluated=%d drift=%d", diff.FollowersEvaluated, diff.FollowersWithDrift)
	}
}

func TestIntegration_AccountPool_StuckReconDoesNotBlockRebalance(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	groupID, masterID, followerID := seedGroupAndFollower(t, store, pool, "1.0", nil, true)
	seedInstrument(t, pool, 1002, "NSE", "RELIANCE", 1)

	stuckAccountID := uuid.New()
	stuckEntered := make(chan struct{})
	releaseStuck := make(chan struct{})

	acctPool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		if id == stuckAccountID {
			close(stuckEntered)
			<-releaseStuck
			return &fake.Broker{}, nil
		}
		if id == masterID {
			return &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}}, nil
		}
		if id == followerID {
			return &fake.Broker{}, nil
		}
		return nil, domain.ErrNotFound
	}))

	reconDone := make(chan error, 1)
	go func() {
		_, err := acctPool.ResolveBroker(ctx, stuckAccountID)
		reconDone <- err
	}()
	<-stuckEntered

	svc := rebalance.NewService(store, acctPool, nil, nil)
	diffDone := make(chan error, 1)
	go func() {
		diff, err := svc.ComputeGroupDiff(ctx, groupID)
		if err == nil && diff.FollowersWithDrift != 1 {
			err = fmt.Errorf("expected 1 drift, got %d", diff.FollowersWithDrift)
		}
		diffDone <- err
	}()

	select {
	case err := <-diffDone:
		if err != nil {
			close(releaseStuck)
			t.Fatalf("ComputeGroupDiff failed while unrelated account stuck: %v", err)
		}
	case <-time.After(1 * time.Second):
		close(releaseStuck)
		t.Fatal("ComputeGroupDiff blocked by unrelated account stuck in AccountPool.ResolveBroker")
	}

	close(releaseStuck)
	if err := <-reconDone; err != nil {
		t.Fatalf("recon resolve failed: %v", err)
	}
}

func TestIntegration_AccountPool_EvictDuringInFlightResolve_RebalanceSeesFresh(t *testing.T) {
	store, pool := setupRebalanceIntegrationDB(t)
	ctx := context.Background()

	_, masterID, followerID := seedGroupAndFollower(t, store, pool, "1.0", nil, true)
	seedInstrument(t, pool, 1002, "NSE", "RELIANCE", 1)

	var followerResolveCount int64
	inFlightEntered := make(chan struct{})
	releaseFirst := make(chan struct{})

	acctPool := broker.NewAccountPool(broker.ResolverFunc(func(ctx context.Context, id uuid.UUID) (broker.Broker, error) {
		if id == masterID {
			return &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}}, nil
		}
		if id == followerID {
			n := atomic.AddInt64(&followerResolveCount, 1)
			if n == 1 {
				close(inFlightEntered)
				<-releaseFirst
				// Stale broker reports 0 positions
				return &fake.Broker{}, nil
			}
			// Fresh broker reports 10 positions (in equilibrium)
			return &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}}, nil
		}
		return nil, domain.ErrNotFound
	}))

	firstDone := make(chan struct{})
	go func() {
		_, _ = acctPool.ResolveBroker(ctx, followerID)
		close(firstDone)
	}()

	<-inFlightEntered
	acctPool.Evict(followerID)
	close(releaseFirst)
	<-firstDone

	svc := rebalance.NewService(store, acctPool, nil, nil)
	drift, err := svc.ComputeAccountDiff(ctx, followerID)
	if err != nil {
		t.Fatalf("ComputeAccountDiff: %v", err)
	}
	if len(drift.Symbols) != 0 {
		t.Fatalf("expected 0 drift from fresh broker after Evict, got %+v", drift.Symbols)
	}
}
