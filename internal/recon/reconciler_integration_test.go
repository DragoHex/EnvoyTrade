//go:build integration

package recon_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"
	"envoytrade/internal/engine"
	"envoytrade/internal/listener"
	"envoytrade/internal/recon"
	"envoytrade/internal/store/postgres"
	"envoytrade/internal/testbroker"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"testbroker/sdk"
)

type recordingDispatcher struct {
	mu   sync.Mutex
	jobs []domain.Job
}

func (d *recordingDispatcher) Dispatch(_ uuid.UUID, job domain.Job) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.jobs = append(d.jobs, job)
	return true
}

func (d *recordingDispatcher) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.jobs)
}

type accountBrokerReader struct {
	mu      sync.Mutex
	brokers map[uuid.UUID]*testbroker.Broker
}

func (r *accountBrokerReader) GetMasterOrders(ctx context.Context, masterID uuid.UUID) ([]broker.Order, error) {
	r.mu.Lock()
	b := r.brokers[masterID]
	r.mu.Unlock()
	return b.GetOrders(ctx)
}

func (r *accountBrokerReader) GetFollowerOrders(ctx context.Context, followerID uuid.UUID) ([]broker.Order, error) {
	r.mu.Lock()
	b := r.brokers[followerID]
	r.mu.Unlock()
	return b.GetOrders(ctx)
}

func (r *accountBrokerReader) GetFollowerOrderHistory(ctx context.Context, followerID uuid.UUID, brokerOrderID string) ([]broker.Order, error) {
	r.mu.Lock()
	b := r.brokers[followerID]
	r.mu.Unlock()
	return b.GetOrderHistory(ctx, brokerOrderID)
}

func setupIntegrationPostgres(t *testing.T) (*postgres.Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()

	container, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("envoytrade_recon_test"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	connStr, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}

	pool, err := postgres.NewPool(ctx, connStr)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	store := postgres.New(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return store, pool
}

func TestPoller_Integration_TestBroker_LimitOrderFillTimestampScenarios(t *testing.T) {
	ctx := context.Background()
	store, pool := setupIntegrationPostgres(t)

	// Seed master, follower, group, follow_link, and instrument.
	masterID := uuid.New()
	followerID := uuid.New()
	groupID := uuid.New()

	_, err := pool.Exec(ctx, `
		INSERT INTO accounts (id, role, broker, broker_user_id, name, api_key, api_secret, status, active)
		VALUES
			($1, 'master', 'testbroker', 'TB_M1', 'Sachin', 'mk1', 'ms1', 'active', true),
			($2, 'follower', 'testbroker', 'TB_F1', 'Arvind', 'fk1', 'fs1', 'active', true)
	`, masterID, followerID)
	if err != nil {
		t.Fatalf("seed accounts: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO groups (id, name, master_id) VALUES ($1, 'Kraft', $2)`, groupID, masterID)
	if err != nil {
		t.Fatalf("seed group: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO follow_links (follower_id, group_id, clone_factor, enabled)
		VALUES ($1, $2, 1.0, true)
	`, followerID, groupID)
	if err != nil {
		t.Fatalf("seed follow_link: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO instruments (instrument_token, exchange, tradingsymbol, lot_size, tick_size)
		VALUES (1001, 'NFO', 'NIFTY26DEC25900PE', 65, 0.05)
	`)
	if err != nil {
		t.Fatalf("seed instrument: %v", err)
	}

	// Controllable mock testbroker endpoints for master and follower.
	var mu sync.Mutex
	var masterOrders []sdk.Order
	var followerOrders []sdk.Order

	masterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": masterOrders})
	}))
	defer masterSrv.Close()

	followerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": followerOrders})
	}))
	defer followerSrv.Close()

	reader := &accountBrokerReader{
		brokers: map[uuid.UUID]*testbroker.Broker{
			masterID:   testbroker.NewLiveBroker("mk1", "mtok1", masterSrv.URL, nil),
			followerID: testbroker.NewLiveBroker("fk1", "ftok1", followerSrv.URL, nil),
		},
	}

	disp := &recordingDispatcher{}
	eng := engine.New(store, disp)
	masterConsumer := &listener.MasterFillConsumer{Store: store, Engine: eng}
	followerConsumer := &listener.FollowerStatusConsumer{Store: store}
	alerter := &fakeAlerter{}

	poller := recon.NewPoller(store, reader, reader, masterConsumer, alerter, recon.DefaultConfig(), nil)
	poller.FollowerConsumer = followerConsumer

	now := time.Now().In(domain.IST)
	fmtTS := func(t time.Time) string { return t.In(domain.IST).Format("2006-01-02 15:04:05") }

	// Seed scenarios into testbroker order book:
	// 1. Positive: Long-lived LIMIT SELL placed T-2h, filled T-1m -> must be reconciled & copied.
	// 2. Positive: Chronological MARKET BUY at T-10m -> must precede LIMIT SELL at T-1m.
	// 3. Positive: Long-lived LIMIT CANCELLED placed T-2h, cancelled T-2m -> recorded as master_fill (no fan-out).
	// 4. Negative: Stale LIMIT order placed T-2h, filled T-20m (outside 15m PollingWindow) -> skipped.
	// 5. Negative: Non-terminal OPEN LIMIT order placed T-2h -> skipped.
	mu.Lock()
	masterOrders = []sdk.Order{
		{
			OrderID:                 "ORD_LIMIT_SELL_RECENT",
			Exchange:                "NFO",
			Tradingsymbol:           "NIFTY26DEC25900PE",
			TransactionType:         "SELL",
			Product:                 "NRML",
			OrderType:               "LIMIT",
			Status:                  "COMPLETE",
			Quantity:                130,
			FilledQuantity:          130,
			Price:                   184.0,
			AveragePrice:            184.0,
			OrderTimestamp:          fmtTS(now.Add(-2 * time.Hour)),
			ExchangeUpdateTimestamp: fmtTS(now.Add(-1 * time.Minute)),
		},
		{
			OrderID:                 "ORD_MARKET_BUY_EARLIER",
			Exchange:                "NFO",
			Tradingsymbol:           "NIFTY26DEC25900PE",
			TransactionType:         "BUY",
			Product:                 "NRML",
			OrderType:               "MARKET",
			Status:                  "COMPLETE",
			Quantity:                130,
			FilledQuantity:          130,
			AveragePrice:            170.45,
			OrderTimestamp:          fmtTS(now.Add(-10 * time.Minute)),
			ExchangeUpdateTimestamp: fmtTS(now.Add(-10 * time.Minute)),
		},
		{
			OrderID:                 "ORD_LIMIT_CANCEL_RECENT",
			Exchange:                "NFO",
			Tradingsymbol:           "NIFTY26DEC25900PE",
			TransactionType:         "SELL",
			Product:                 "NRML",
			OrderType:               "LIMIT",
			Status:                  "CANCELLED",
			Quantity:                65,
			FilledQuantity:          0,
			OrderTimestamp:          fmtTS(now.Add(-2 * time.Hour)),
			ExchangeUpdateTimestamp: fmtTS(now.Add(-2 * time.Minute)),
		},
		{
			OrderID:                 "ORD_STALE_OUTSIDE_WINDOW",
			Exchange:                "NFO",
			Tradingsymbol:           "NIFTY26DEC25900PE",
			TransactionType:         "BUY",
			Product:                 "NRML",
			OrderType:               "LIMIT",
			Status:                  "COMPLETE",
			Quantity:                65,
			FilledQuantity:          65,
			AveragePrice:            160.0,
			OrderTimestamp:          fmtTS(now.Add(-2 * time.Hour)),
			ExchangeUpdateTimestamp: fmtTS(now.Add(-20 * time.Minute)),
		},
		{
			OrderID:        "ORD_OPEN_NOT_FILLED",
			Exchange:       "NFO",
			Tradingsymbol:  "NIFTY26DEC25900PE",
			OrderType:      "LIMIT",
			Status:         "OPEN",
			Quantity:       65,
			OrderTimestamp: fmtTS(now.Add(-2 * time.Hour)),
		},
	}
	// 7. Edge: Follower delayed LIMIT order placed T-2h, filled T-1m.
	followerOrders = []sdk.Order{
		{
			OrderID:                 "FOL_LIMIT_RECENT",
			Exchange:                "NFO",
			Tradingsymbol:           "NIFTY26DEC25900PE",
			TransactionType:         "BUY",
			Product:                 "NRML",
			OrderType:               "LIMIT",
			Status:                  "COMPLETE",
			Quantity:                65,
			FilledQuantity:          65,
			AveragePrice:            170.50,
			OrderTimestamp:          fmtTS(now.Add(-2 * time.Hour)),
			ExchangeUpdateTimestamp: fmtTS(now.Add(-1 * time.Minute)),
		},
	}
	mu.Unlock()

	if err := poller.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}

	// Verify master_fills rows: 3 terminal recent orders, 0 stale/open.
	var mfCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM master_fills WHERE master_id = $1`, masterID).Scan(&mfCount); err != nil {
		t.Fatalf("count master_fills: %v", err)
	}
	if mfCount != 3 {
		t.Fatalf("master_fills count = %d, want 3", mfCount)
	}

	// Verify chronological order of persisted fills (MARKET BUY at T-10m before LIMIT SELL at T-1m).
	rows, err := pool.Query(ctx, `SELECT broker_order_id, order_timestamp FROM master_fills WHERE master_id = $1 ORDER BY id ASC`, masterID)
	if err != nil {
		t.Fatalf("query master_fills: %v", err)
	}
	var ids []string
	var timestamps []time.Time
	for rows.Next() {
		var id string
		var ts time.Time
		if err := rows.Scan(&id, &ts); err != nil {
			t.Fatalf("scan master_fill: %v", err)
		}
		ids = append(ids, id)
		timestamps = append(timestamps, ts)
	}
	rows.Close()

	if ids[0] != "ORD_MARKET_BUY_EARLIER" || ids[1] != "ORD_LIMIT_CANCEL_RECENT" || ids[2] != "ORD_LIMIT_SELL_RECENT" {
		t.Errorf("unexpected fill order: %v", ids)
	}
	if time.Since(timestamps[2]) > 3*time.Minute {
		t.Errorf("ORD_LIMIT_SELL_RECENT order_timestamp = %v, expected near fill time (~T-1m)", timestamps[2])
	}

	// Verify follower jobs dispatched only for the 2 COMPLETE fills (not CANCELLED).
	if disp.count() != 2 {
		t.Errorf("dispatched follower jobs = %d, want 2", disp.count())
	}

	// Verify follower direct/manual order backfilled by ReconcileFollower.
	var folCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM follower_orders WHERE follower_id = $1 AND broker_order_id = 'FOL_LIMIT_RECENT'`, followerID).Scan(&folCount); err != nil {
		t.Fatalf("count follower order: %v", err)
	}
	if folCount != 1 {
		t.Errorf("follower_orders count for FOL_LIMIT_RECENT = %d, want 1", folCount)
	}

	// 6. Edge: Idempotent re-poll produces no duplicates.
	if err := poller.RunOnce(ctx); err != nil {
		t.Fatalf("second RunOnce failed: %v", err)
	}
	if disp.count() != 2 {
		t.Errorf("dispatched follower jobs after re-poll = %d, want 2 (idempotent)", disp.count())
	}
	_ = decimal.Zero
}
