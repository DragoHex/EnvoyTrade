//go:build integration

package squareoff_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"envoytrade/internal/broker"
	"envoytrade/internal/kite/fake"
	"envoytrade/internal/squareoff"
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

func setupSquareOffIntegrationDB(t *testing.T) (*postgres.Store, *pgxpool.Pool) {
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

func seedGroupAndFollower(t *testing.T, store *postgres.Store, pool *pgxpool.Pool, enabled bool) (uuid.UUID, uuid.UUID, uuid.UUID) {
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
		INSERT INTO follow_links (follower_id, group_id, clone_factor, enabled)
		VALUES ($1, $2, 1.0, $3)
	`, followerID, groupID, enabled); err != nil {
		t.Fatalf("insert follow_links: %v", err)
	}
	return groupID, masterID, followerID
}

func TestIntegration_SquareOff_MultiSymbolSameSecond_PersistsAllFollowerOrders(t *testing.T) {
	store, pool := setupSquareOffIntegrationDB(t)
	ctx := context.Background()

	_, _, followerID := seedGroupAndFollower(t, store, pool, true)

	fBroker := &seqOrderBroker{
		Broker: &fake.Broker{
			OrderID: "ORD-SQ",
			Positions: []broker.Position{
				{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
				{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: -10},
			},
		},
	}

	svc := squareoff.NewService(store, &intBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{
			followerID: fBroker,
		},
	}, nil, nil)

	res, err := svc.SquareOffAccount(ctx, followerID, nil)
	if err != nil {
		t.Fatalf("SquareOffAccount: %v", err)
	}
	if res.Status != "completed" || res.PositionsSquaredOff != 2 {
		t.Fatalf("expected 2 positions squared off, got %+v", res)
	}

	var count int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM follower_orders
		WHERE follower_id = $1 AND origin = 'square_off' AND broker_order_id IS NOT NULL AND placed_qty > 0
	`, followerID).Scan(&count); err != nil {
		t.Fatalf("query follower_orders: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 placed follower_orders rows in Postgres for multi-symbol square-off, got %d", count)
	}
}

func TestIntegration_SquareOff_SelectiveSymbols_PreservesGroupImbalance(t *testing.T) {
	store, pool := setupSquareOffIntegrationDB(t)
	ctx := context.Background()

	groupID, masterID, followerID := seedGroupAndFollower(t, store, pool, true)
	if err := store.SetGroupImbalance(ctx, groupID, true); err != nil {
		t.Fatalf("SetGroupImbalance: %v", err)
	}

	mBroker := &fake.Broker{
		OrderID: "ORD-M-SQ",
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	fBroker := &fake.Broker{
		OrderID: "ORD-F-SQ",
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 20},
		},
	}

	svc := squareoff.NewService(store, &intBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:   mBroker,
			followerID: fBroker,
		},
	}, nil, nil)

	// Selective square-off on RELIANCE (with whitespace & lowercase to test normalization)
	res, err := svc.SquareOffGroup(ctx, groupID, []string{" reliance "})
	if err != nil {
		t.Fatalf("SquareOffGroup: %v", err)
	}
	if res.Status != "completed" || res.PositionsSquaredOff != 2 {
		t.Fatalf("expected 2 positions squared off, got %+v", res)
	}
	if len(mBroker.Calls) != 1 || mBroker.Calls[0].Tradingsymbol != "RELIANCE" {
		t.Errorf("expected only RELIANCE squared off on master, got %+v", mBroker.Calls)
	}

	var hasImbalance bool
	if err := pool.QueryRow(ctx, `SELECT has_imbalance FROM groups WHERE id = $1`, groupID).Scan(&hasImbalance); err != nil {
		t.Fatalf("query groups.has_imbalance: %v", err)
	}
	if !hasImbalance {
		t.Errorf("expected groups.has_imbalance = true to be preserved after selective symbol square-off")
	}
}

func TestIntegration_SquareOff_BrokerRejection_MarksOrderRejectedAndKeepsImbalance(t *testing.T) {
	store, pool := setupSquareOffIntegrationDB(t)
	ctx := context.Background()

	groupID, masterID, followerID := seedGroupAndFollower(t, store, pool, true)
	if err := store.SetGroupImbalance(ctx, groupID, true); err != nil {
		t.Fatalf("SetGroupImbalance: %v", err)
	}

	mBroker := &fake.Broker{}
	fBroker := &placeFailBroker{
		Broker: &fake.Broker{
			Positions: []broker.Position{
				{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
			},
		},
		placeErr: errors.New("RMS:Margin Exceeds"),
	}

	svc := squareoff.NewService(store, &intBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:   mBroker,
			followerID: fBroker,
		},
	}, nil, nil)

	res, err := svc.SquareOffGroup(ctx, groupID, nil)
	if err != nil {
		t.Fatalf("SquareOffGroup: %v", err)
	}
	if res.Status != "partial" || len(res.Errors) != 1 {
		t.Fatalf("expected partial failure, got %+v", res)
	}

	var status string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(terminal_status, '') FROM follower_orders
		WHERE follower_id = $1 AND origin = 'square_off'
		ORDER BY id DESC LIMIT 1
	`, followerID).Scan(&status); err != nil {
		t.Fatalf("query follower_orders: %v", err)
	}
	if status != "REJECTED" {
		t.Errorf("expected REJECTED terminal_status, got %q", status)
	}

	var hasImbalance bool
	if err := pool.QueryRow(ctx, `SELECT has_imbalance FROM groups WHERE id = $1`, groupID).Scan(&hasImbalance); err != nil {
		t.Fatalf("query groups.has_imbalance: %v", err)
	}
	if !hasImbalance {
		t.Errorf("expected groups.has_imbalance = true to remain set after square-off rejection")
	}
}
