//go:build integration

// These tests require Docker (testcontainers-go spins up a real
// Postgres). Run with: go test -tags integration ./internal/store/postgres/...
package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"envoytrade/internal/domain"
	"envoytrade/internal/store/postgres"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func newTestStore(t *testing.T) *postgres.Store {
	t.Helper()
	store, _ := newTestStoreWithPool(t)
	return store
}

// newTestStoreWithPool also returns the underlying pool for tests that
// need to assert on columns no Store method exposes (e.g. dispatch_state).
func newTestStoreWithPool(t *testing.T) (*postgres.Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()

	container, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("envoytrade_test"),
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

func masterFillDispatchState(t *testing.T, pool *pgxpool.Pool, fillID int64) (string, *time.Time) {
	t.Helper()
	var state string
	var dispatchedAt *time.Time
	err := pool.QueryRow(context.Background(),
		`SELECT dispatch_state, dispatched_at FROM master_fills WHERE id = $1`, fillID,
	).Scan(&state, &dispatchedAt)
	if err != nil {
		t.Fatalf("read dispatch_state: %v", err)
	}
	return state, dispatchedAt
}

func seedAccount(t *testing.T, s *postgres.Store, role string) uuid.UUID {
	t.Helper()
	id, _ := seedAccountWithSecret(t, s, role, "test-secret")
	return id
}

// seedAccountWithSecret seeds an account with a caller-chosen api_secret
// and returns its id and broker_user_id (== id.String(), the value
// CreateAccount is given as the broker's user id).
func seedAccountWithSecret(t *testing.T, s *postgres.Store, role string, apiSecret string) (uuid.UUID, string) {
	t.Helper()
	id := uuid.New()
	ip := fmt.Sprintf("10.0.%d.%d", id[0], id[1])
	if err := s.CreateAccount(context.Background(), id, "Account "+id.String()[:8], role, "zerodha", id.String(), "test-api-key", apiSecret, ip); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if role == "master" {
		if err := s.CreateGroup(context.Background(), id, "Group "+id.String()[:8], id); err != nil {
			t.Fatalf("CreateGroup: %v", err)
		}
	}
	return id, id.String()
}

func seedAccountWithoutGroup(t *testing.T, s *postgres.Store, role string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ip := fmt.Sprintf("10.0.%d.%d", id[0], id[1])
	if err := s.CreateAccount(context.Background(), id, "Account "+id.String()[:8], role, "zerodha", id.String(), "test-api-key", "test-secret", ip); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	return id
}

func TestMigrate_AppliesCleanlyOnEmptyDatabase(t *testing.T) {
	newTestStore(t) // Migrate runs inside newTestStore; failure fails the test.
}

func TestEnabledFollowLinks_FiltersByMasterAndEnabled(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	otherMaster := seedAccount(t, s, "master")
	enabledFollower := seedAccount(t, s, "follower")
	disabledFollower := seedAccount(t, s, "follower")
	otherMasterFollower := seedAccount(t, s, "follower")

	links := []domain.FollowLink{
		{FollowerID: enabledFollower, MasterID: master, CloneFactor: decimal.NewFromFloat(0.5), Enabled: true},
		{FollowerID: disabledFollower, MasterID: master, CloneFactor: decimal.NewFromFloat(0.5), Enabled: false},
		{FollowerID: otherMasterFollower, MasterID: otherMaster, CloneFactor: decimal.NewFromFloat(0.5), Enabled: true},
	}
	for _, l := range links {
		if err := s.CreateFollowLink(ctx, l); err != nil {
			t.Fatalf("CreateFollowLink: %v", err)
		}
	}

	got, err := s.EnabledFollowLinks(ctx, master)
	if err != nil {
		t.Fatalf("EnabledFollowLinks: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d links, want 1", len(got))
	}
	if got[0].FollowerID != enabledFollower {
		t.Fatalf("got follower %v, want %v", got[0].FollowerID, enabledFollower)
	}
}

func TestInsertMasterFill_DuplicateIsRejected(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	fill := domain.MasterFill{
		MasterID:        master,
		BrokerOrderID:   "231000000123456",
		Exchange:        "NSE",
		Tradingsymbol:   "INFY",
		InstrumentToken: 12345,
		TransactionType: "BUY",
		Product:         "MIS",
		OrderType:       "MARKET",
		FilledQuantity:  100,
		AveragePrice:    decimal.NewFromFloat(1500.25),
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
		RawPayload:      []byte(`{}`),
	}

	if _, err := s.InsertMasterFill(ctx, fill); err != nil {
		t.Fatalf("first InsertMasterFill: %v", err)
	}
	if _, err := s.InsertMasterFill(ctx, fill); err != domain.ErrDuplicate {
		t.Fatalf("second InsertMasterFill err = %v, want ErrDuplicate", err)
	}
}

func TestInsertFollowerOrder_DuplicateTagAndDuplicatePairAreRejected(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	order := domain.FollowerOrder{
		MasterFillID:   fillID,
		FollowerID:     follower,
		IdempotencyTag: domain.IdempotencyTag(fillID, follower),
		IntendedQty:    50,
		LotSize:        1,
		SizingReason:   domain.ReasonOK,
	}
	if _, err := s.InsertFollowerOrder(ctx, order); err != nil {
		t.Fatalf("first InsertFollowerOrder: %v", err)
	}
	if _, err := s.InsertFollowerOrder(ctx, order); err != domain.ErrDuplicate {
		t.Fatalf("duplicate (fill,follower) InsertFollowerOrder err = %v, want ErrDuplicate", err)
	}

	// Same tag, different (fill, follower) pair would violate the tag's
	// own unique constraint even if the pair constraint didn't fire —
	// exercised implicitly above since the tag is derived from the pair.
}

func TestInsertFollowerOrdersBatch_AtomicityAndConflictHandling(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	f1 := seedAccount(t, s, "follower")
	f2 := seedAccount(t, s, "follower")
	f3 := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "B1", Exchange: "NSE", Tradingsymbol: "RELIANCE",
		InstrumentToken: 1, TransactionType: "BUY", Product: "CNC", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(2500), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	orders := []domain.FollowerOrder{
		{
			MasterFillID:    fillID,
			FollowerID:      f1,
			IdempotencyTag:  domain.IdempotencyTag(fillID, f1),
			IntendedQty:     100,
			LotSize:         1,
			SizingReason:    domain.ReasonOK,
			Origin:          "copy_trade",
			Tradingsymbol:   "RELIANCE",
			Exchange:        "NSE",
			Product:         "CNC",
			TransactionType: "BUY",
			OrderType:       "MARKET",
		},
		{
			MasterFillID:    fillID,
			FollowerID:      f2,
			IdempotencyTag:  domain.IdempotencyTag(fillID, f2),
			IntendedQty:     200,
			LotSize:         1,
			SizingReason:    domain.ReasonOK,
			Origin:          "copy_trade",
			Tradingsymbol:   "RELIANCE",
			Exchange:        "NSE",
			Product:         "CNC",
			TransactionType: "BUY",
			OrderType:       "MARKET",
		},
		{
			MasterFillID:    fillID,
			FollowerID:      f3,
			IdempotencyTag:  domain.IdempotencyTag(fillID, f3),
			IntendedQty:     50,
			LotSize:         1,
			SizingReason:    domain.ReasonCapped,
			Origin:          "copy_trade",
			Tradingsymbol:   "RELIANCE",
			Exchange:        "NSE",
			Product:         "CNC",
			TransactionType: "BUY",
			OrderType:       "MARKET",
		},
	}

	// First batch insert: all 3 should be inserted
	res, err := s.InsertFollowerOrdersBatch(ctx, orders)
	if err != nil {
		t.Fatalf("InsertFollowerOrdersBatch: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("expected 3 inserted orders, got %d", len(res))
	}
	for _, o := range orders {
		id, ok := res[o.IdempotencyTag]
		if !ok || id <= 0 {
			t.Errorf("missing or invalid id for tag %s", o.IdempotencyTag)
		}
	}

	// Second batch insert (redelivery of identical tags): ON CONFLICT DO NOTHING -> returns empty map
	res2, err := s.InsertFollowerOrdersBatch(ctx, orders)
	if err != nil {
		t.Fatalf("InsertFollowerOrdersBatch second run: %v", err)
	}
	if len(res2) != 0 {
		t.Fatalf("expected 0 inserted orders on duplicate redelivery, got %d", len(res2))
	}

	// Edge case 1: Empty slice should return empty map immediately with nil error
	emptyRes, err := s.InsertFollowerOrdersBatch(ctx, nil)
	if err != nil {
		t.Fatalf("InsertFollowerOrdersBatch(nil): %v", err)
	}
	if len(emptyRes) != 0 {
		t.Fatalf("expected 0 entries for empty orders slice, got %d", len(emptyRes))
	}

	// Edge case 2: Partial overlap (1 existing tag + 1 new tag)
	f4 := uuid.New()
	if err := s.CreateAccount(ctx, f4, "Follower 4", "follower", "kite", "FOLLOW04", "k4", "s4", "127.0.0.4"); err != nil {
		t.Fatalf("create follower 4: %v", err)
	}
	mixedOrders := []domain.FollowerOrder{
		orders[0], // existing tag: should be skipped
		{
			MasterFillID:    fillID,
			FollowerID:      f4,
			IdempotencyTag:  domain.IdempotencyTag(fillID, f4),
			IntendedQty:     30,
			LotSize:         1,
			SizingReason:    domain.ReasonOK,
			Origin:          "copy_trade",
			Tradingsymbol:   "RELIANCE",
			Exchange:        "NSE",
			Product:         "CNC",
			TransactionType: "BUY",
			OrderType:       "MARKET",
		},
	}
	mixedRes, err := s.InsertFollowerOrdersBatch(ctx, mixedOrders)
	if err != nil {
		t.Fatalf("InsertFollowerOrdersBatch partial overlap: %v", err)
	}
	if len(mixedRes) != 1 {
		t.Fatalf("expected 1 newly inserted order, got %d", len(mixedRes))
	}
	if _, ok := mixedRes[domain.IdempotencyTag(fillID, f4)]; !ok {
		t.Fatalf("expected new follower 4 order to be inserted")
	}

	// Edge case 3: Foreign key violation (non-existent follower UUID) should fail and rollback atomically
	badFollowerID := uuid.New()
	badOrders := []domain.FollowerOrder{
		{
			MasterFillID:    fillID,
			FollowerID:      badFollowerID,
			IdempotencyTag:  domain.IdempotencyTag(fillID, badFollowerID),
			IntendedQty:     10,
			LotSize:         1,
			SizingReason:    domain.ReasonOK,
			Tradingsymbol:   "RELIANCE",
			Exchange:        "NSE",
			Product:         "CNC",
			TransactionType: "BUY",
			OrderType:       "MARKET",
		},
	}
	_, err = s.InsertFollowerOrdersBatch(ctx, badOrders)
	if err == nil {
		t.Fatalf("expected foreign key error for non-existent follower, got nil")
	}
}

func TestStore_OrderTx_SynchronousCommitIsOff(t *testing.T) {
	ctx := context.Background()
	store, pool := newTestStoreWithPool(t)

	// Baseline: pool level synchronous_commit should default to 'on'
	var defaultSyncCommit string
	if err := pool.QueryRow(ctx, "SHOW synchronous_commit").Scan(&defaultSyncCommit); err != nil {
		t.Fatalf("query default synchronous_commit: %v", err)
	}
	if defaultSyncCommit != "on" {
		t.Errorf("default pool synchronous_commit = %s, want 'on'", defaultSyncCommit)
	}

	// Order tx should set synchronous_commit to 'off' within transaction
	tx, err := store.BeginOrderTx(ctx)
	if err != nil {
		t.Fatalf("BeginOrderTx: %v", err)
	}
	defer tx.Rollback(ctx)

	var txSyncCommit string
	if err := tx.QueryRow(ctx, "SHOW synchronous_commit").Scan(&txSyncCommit); err != nil {
		t.Fatalf("query tx synchronous_commit: %v", err)
	}
	if txSyncCommit != "off" {
		t.Errorf("order tx synchronous_commit = %s, want 'off'", txSyncCommit)
	}

	// After rollback/commit, pool level remains 'on'
	_ = tx.Rollback(ctx)
	var afterSyncCommit string
	if err := pool.QueryRow(ctx, "SHOW synchronous_commit").Scan(&afterSyncCommit); err != nil {
		t.Fatalf("query after synchronous_commit: %v", err)
	}
	if afterSyncCommit != "on" {
		t.Errorf("after tx synchronous_commit = %s, want 'on'", afterSyncCommit)
	}
}

func TestOrderEvents_RetrievedInInsertionOrder(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}
	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID, FollowerID: follower,
		IdempotencyTag: domain.IdempotencyTag(fillID, follower),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	eventTypes := []string{"signal_received", "sized", "api_request", "api_response"}
	for _, et := range eventTypes {
		err := s.AppendOrderEvent(ctx, domain.OrderEvent{
			FollowerOrderID: &orderID,
			MasterFillID:    &fillID,
			AccountID:       follower,
			EventType:       et,
			Payload:         []byte(`{}`),
		})
		if err != nil {
			t.Fatalf("AppendOrderEvent(%s): %v", et, err)
		}
	}

	events, err := s.OrderEventsByFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("OrderEventsByFollowerOrder: %v", err)
	}
	if len(events) != len(eventTypes) {
		t.Fatalf("got %d events, want %d", len(events), len(eventTypes))
	}
	for i, et := range eventTypes {
		if events[i].EventType != et {
			t.Fatalf("event[%d].EventType = %q, want %q", i, events[i].EventType, et)
		}
	}
}

func TestInstrumentLotSize_ReturnsSeededLotSize(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.UpsertInstrument(ctx, domain.Instrument{
		InstrumentToken: 101, Exchange: "MCX", Tradingsymbol: "GOLD24DECFUT",
		LotSize: 100, TickSize: decimal.NewFromInt(1),
	}); err != nil {
		t.Fatalf("UpsertInstrument: %v", err)
	}

	got, err := s.InstrumentLotSize(ctx, "MCX", "GOLD24DECFUT")
	if err != nil {
		t.Fatalf("InstrumentLotSize: %v", err)
	}
	if got != 100 {
		t.Fatalf("lot size = %d, want 100", got)
	}
}

func TestInstrumentLotSize_UnknownSymbolReturnsErrNotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	_, err := s.InstrumentLotSize(ctx, "NFO", "DOESNOTEXIST")
	if err != domain.ErrNotFound {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
}

func TestUpsertInstrument_RefreshesLotSizeOnConflict(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	ins := domain.Instrument{
		InstrumentToken: 202, Exchange: "NFO", Tradingsymbol: "NIFTY24DECFUT",
		LotSize: 50, TickSize: decimal.NewFromFloat(0.05),
	}
	if err := s.UpsertInstrument(ctx, ins); err != nil {
		t.Fatalf("first UpsertInstrument: %v", err)
	}

	// A contract revision (or exchange-mandated lot size change) refreshes
	// the same instrument_token rather than creating a second row.
	ins.LotSize = 75
	if err := s.UpsertInstrument(ctx, ins); err != nil {
		t.Fatalf("second UpsertInstrument: %v", err)
	}

	got, err := s.InstrumentLotSize(ctx, "NFO", "NIFTY24DECFUT")
	if err != nil {
		t.Fatalf("InstrumentLotSize: %v", err)
	}
	if got != 75 {
		t.Fatalf("lot size = %d, want 75 (refreshed)", got)
	}
}

func TestInstrumentTickSize_PrefersKiteAndNonZero(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Seed dhan (0.0000), kotakneo (0.05), and kite (0.50) for the same symbol.
	for _, ins := range []domain.Instrument{
		{InstrumentToken: 301, Broker: "dhan", Exchange: "MCX", Tradingsymbol: "GOLD24DECFUT", LotSize: 1, TickSize: decimal.Zero},
		{InstrumentToken: 302, Broker: "kotakneo", Exchange: "MCX", Tradingsymbol: "GOLD24DECFUT", LotSize: 1, TickSize: decimal.NewFromFloat(0.05)},
		{InstrumentToken: 303, Broker: "kite", Exchange: "MCX", Tradingsymbol: "GOLD24DECFUT", LotSize: 1, TickSize: decimal.NewFromFloat(0.50)},
	} {
		if err := s.UpsertInstrument(ctx, ins); err != nil {
			t.Fatalf("UpsertInstrument(%s): %v", ins.Broker, err)
		}
	}

	got, err := s.InstrumentTickSize(ctx, "MCX", "GOLD24DECFUT")
	if err != nil {
		t.Fatalf("InstrumentTickSize: %v", err)
	}
	want := decimal.NewFromFloat(0.50)
	if !got.Equal(want) {
		t.Fatalf("tick size = %s, want %s (kite preferred)", got.String(), want.String())
	}
}

func TestInstrumentTickSize_UnknownOrZeroReturnsErrNotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.UpsertInstrument(ctx, domain.Instrument{
		InstrumentToken: 304, Broker: "dhan", Exchange: "NSE", Tradingsymbol: "INFY",
		LotSize: 1, TickSize: decimal.Zero,
	}); err != nil {
		t.Fatalf("UpsertInstrument: %v", err)
	}

	if _, err := s.InstrumentTickSize(ctx, "NSE", "INFY"); err != domain.ErrNotFound {
		t.Fatalf("zero tick err = %v, want domain.ErrNotFound", err)
	}
	if _, err := s.InstrumentTickSize(ctx, "NFO", "DOESNOTEXIST"); err != domain.ErrNotFound {
		t.Fatalf("missing symbol err = %v, want domain.ErrNotFound", err)
	}
}

func TestInstrumentTickSize_AliasesAndCaseInsensitive(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.UpsertInstrument(ctx, domain.Instrument{
		InstrumentToken: 305, Broker: "kite", Exchange: "BFO", Tradingsymbol: "SENSEX26N1282100PE",
		LotSize: 20, TickSize: decimal.NewFromFloat(0.05),
	}); err != nil {
		t.Fatalf("UpsertInstrument: %v", err)
	}

	got, err := s.InstrumentTickSize(ctx, "BSE", "sensex26n1282100pe")
	if err != nil {
		t.Fatalf("InstrumentTickSize(BSE alias): %v", err)
	}
	if !got.Equal(decimal.NewFromFloat(0.05)) {
		t.Fatalf("tick size = %s, want 0.05", got.String())
	}
}

func TestAccountByBrokerUserID_ReturnsSeededAccount(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	id, brokerUserID := seedAccountWithSecret(t, s, "follower", "the-secret")

	gotID, role, apiSecret, err := s.AccountByBrokerUserID(ctx, brokerUserID)
	if err != nil {
		t.Fatalf("AccountByBrokerUserID: %v", err)
	}
	if gotID != id {
		t.Errorf("id = %v, want %v", gotID, id)
	}
	if role != "follower" {
		t.Errorf("role = %q, want follower", role)
	}
	if apiSecret != "the-secret" {
		t.Errorf("apiSecret = %q, want the-secret", apiSecret)
	}
}

func TestAccountByBrokerUserID_UnknownUserReturnsErrNotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	_, _, _, err := s.AccountByBrokerUserID(ctx, "GHOST")
	if err != domain.ErrNotFound {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
}

func TestAccountByBrokerAndUserID_ReturnsMatchingBrokerAccount(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	id, brokerUserID := seedAccountWithSecret(t, s, "follower", "secret-z")

	gotID, role, apiSecret, err := s.AccountByBrokerAndUserID(ctx, "zerodha", brokerUserID)
	if err != nil {
		t.Fatalf("AccountByBrokerAndUserID: %v", err)
	}
	if gotID != id || role != "follower" || apiSecret != "secret-z" {
		t.Errorf("got (%v, %q, %q), want (%v, follower, secret-z)", gotID, role, apiSecret, id)
	}
}

func TestAccountByBrokerAndUserID_MultiBrokerSameUserID_ResolvesCorrectly(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	commonUserID := "SHARED_USER_123"
	id1 := uuid.New()
	id2 := uuid.New()

	if err := s.CreateAccount(ctx, id1, "Zero Acc", "follower", "zerodha", commonUserID, "key-z", "secret-z", "10.0.1.1"); err != nil {
		t.Fatalf("CreateAccount 1: %v", err)
	}
	if err := s.CreateAccount(ctx, id2, "Test Acc", "follower", "testbroker", commonUserID, "key-t", "secret-t", "10.0.1.2"); err != nil {
		t.Fatalf("CreateAccount 2: %v", err)
	}

	gotID1, _, secret1, err1 := s.AccountByBrokerAndUserID(ctx, "zerodha", commonUserID)
	if err1 != nil || gotID1 != id1 || secret1 != "secret-z" {
		t.Errorf("lookup zerodha = (%v, %v), want (%v, secret-z)", gotID1, err1, id1)
	}

	gotID2, _, secret2, err2 := s.AccountByBrokerAndUserID(ctx, "testbroker", commonUserID)
	if err2 != nil || gotID2 != id2 || secret2 != "secret-t" {
		t.Errorf("lookup testbroker = (%v, %v), want (%v, secret-t)", gotID2, err2, id2)
	}

	_, _, _, errUnknown := s.AccountByBrokerAndUserID(ctx, "nonexistent", commonUserID)
	if errUnknown != domain.ErrNotFound {
		t.Errorf("lookup unknown broker = %v, want domain.ErrNotFound", errUnknown)
	}
}

func TestUpdateFollowerOrderStatus_UpdatesMatchingRow(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}
	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID, FollowerID: follower,
		IdempotencyTag: domain.IdempotencyTag(fillID, follower),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}
	if err := s.UpdateFollowerOrderPlaced(ctx, orderID, "F-ORDER-1", 50); err != nil {
		t.Fatalf("UpdateFollowerOrderPlaced: %v", err)
	}

	gotID, err := s.UpdateFollowerOrderStatus(ctx, "F-ORDER-1", domain.TerminalComplete, 50, decimal.NewFromInt(101))
	if err != nil {
		t.Fatalf("UpdateFollowerOrderStatus: %v", err)
	}
	if gotID != orderID {
		t.Fatalf("id = %d, want %d", gotID, orderID)
	}

	got, err := s.GetFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetFollowerOrder: %v", err)
	}
	if got.TerminalStatus != domain.TerminalComplete {
		t.Errorf("TerminalStatus = %q, want %q", got.TerminalStatus, domain.TerminalComplete)
	}
	if got.FilledQty != 50 {
		t.Errorf("FilledQty = %d, want 50", got.FilledQty)
	}
	if !got.AveragePrice.Equal(decimal.NewFromInt(101)) {
		t.Errorf("AveragePrice = %v, want 101", got.AveragePrice)
	}
}

func TestUpdateFollowerOrderStatus_UnknownBrokerOrderIDReturnsErrNotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	_, err := s.UpdateFollowerOrderStatus(ctx, "DOES-NOT-EXIST", domain.TerminalComplete, 1, decimal.NewFromInt(1))
	if err != domain.ErrNotFound {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
}

func TestSetMasterFillDispatchState_SetsDispatchedAtOnlyForDispatched(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	if err := s.SetMasterFillDispatchState(ctx, fillID, domain.DispatchDead); err != nil {
		t.Fatalf("SetMasterFillDispatchState(dead): %v", err)
	}
	state, dispatchedAt := masterFillDispatchState(t, pool, fillID)
	if state != string(domain.DispatchDead) {
		t.Fatalf("dispatch_state = %q, want %q", state, domain.DispatchDead)
	}
	if dispatchedAt != nil {
		t.Fatalf("dispatched_at = %v, want nil for a non-dispatched state", dispatchedAt)
	}

	if err := s.SetMasterFillDispatchState(ctx, fillID, domain.DispatchDispatched); err != nil {
		t.Fatalf("SetMasterFillDispatchState(dispatched): %v", err)
	}
	state, dispatchedAt = masterFillDispatchState(t, pool, fillID)
	if state != string(domain.DispatchDispatched) {
		t.Fatalf("dispatch_state = %q, want %q", state, domain.DispatchDispatched)
	}
	if dispatchedAt == nil {
		t.Fatalf("dispatched_at = nil, want set after transitioning to dispatched")
	}
}

func TestFollowerOrdersByMasterFill_OnlyReturnsMatchingFillInIDOrder(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	followerA := seedAccount(t, s, "follower")
	followerB := seedAccount(t, s, "follower")

	fillID1, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill(1): %v", err)
	}
	fillID2, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "2", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill(2): %v", err)
	}

	orderA1, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID1, FollowerID: followerA,
		IdempotencyTag: domain.IdempotencyTag(fillID1, followerA),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder(fill1, A): %v", err)
	}
	orderB1, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID1, FollowerID: followerB,
		IdempotencyTag: domain.IdempotencyTag(fillID1, followerB),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder(fill1, B): %v", err)
	}
	if _, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID2, FollowerID: followerA,
		IdempotencyTag: domain.IdempotencyTag(fillID2, followerA),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	}); err != nil {
		t.Fatalf("InsertFollowerOrder(fill2, A): %v", err)
	}

	got, err := s.FollowerOrdersByMasterFill(ctx, fillID1)
	if err != nil {
		t.Fatalf("FollowerOrdersByMasterFill: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d orders, want 2", len(got))
	}
	if got[0].ID != orderA1 || got[1].ID != orderB1 {
		t.Fatalf("got ids [%d %d], want [%d %d] in ascending order", got[0].ID, got[1].ID, orderA1, orderB1)
	}
}

func TestUpdateFollowerOrderPlaced_IncrementsAttemptCountAndSetsBrokerOrderID(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}
	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID, FollowerID: follower,
		IdempotencyTag: domain.IdempotencyTag(fillID, follower),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	if err := s.UpdateFollowerOrderPlaced(ctx, orderID, "F-ORDER-1", 50); err != nil {
		t.Fatalf("UpdateFollowerOrderPlaced: %v", err)
	}

	got, err := s.GetFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetFollowerOrder: %v", err)
	}
	if got.BrokerOrderID != "F-ORDER-1" {
		t.Errorf("BrokerOrderID = %q, want F-ORDER-1", got.BrokerOrderID)
	}
	if got.PlacedQty == nil || *got.PlacedQty != 50 {
		t.Errorf("PlacedQty = %v, want 50", got.PlacedQty)
	}
	if got.AttemptCount != 1 {
		t.Errorf("AttemptCount = %d, want 1", got.AttemptCount)
	}
}

func TestUpdateFollowerOrderPlaced_ConsumesStashedUpdateInSameTx(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}
	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID, FollowerID: follower,
		IdempotencyTag: domain.IdempotencyTag(fillID, follower),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	// 1. Stash postback before placement response commits
	expectedPrice := decimal.NewFromFloat(123.45)
	if err := s.StashPendingOrderUpdate(ctx, "F-STASH-1", domain.TerminalComplete, 50, expectedPrice, []byte(`{"status":"COMPLETE"}`)); err != nil {
		t.Fatalf("StashPendingOrderUpdate: %v", err)
	}

	// 2. Worker placement returns and calls UpdateFollowerOrderPlaced
	if err := s.UpdateFollowerOrderPlaced(ctx, orderID, "F-STASH-1", 50); err != nil {
		t.Fatalf("UpdateFollowerOrderPlaced: %v", err)
	}

	// 3. Verify follower order was immediately marked COMPLETE with stashed price & qty (0ms delay)
	got, err := s.GetFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetFollowerOrder: %v", err)
	}
	if got.BrokerOrderID != "F-STASH-1" {
		t.Errorf("BrokerOrderID = %q, want F-STASH-1", got.BrokerOrderID)
	}
	if got.TerminalStatus != domain.TerminalComplete {
		t.Errorf("TerminalStatus = %q, want %q", got.TerminalStatus, domain.TerminalComplete)
	}
	if got.FilledQty != 50 {
		t.Errorf("FilledQty = %d, want 50", got.FilledQty)
	}
	if !got.AveragePrice.Equal(expectedPrice) {
		t.Errorf("AveragePrice = %v, want %v", got.AveragePrice, expectedPrice)
	}

	// 4. Verify stashed row was deleted
	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM pending_order_updates WHERE broker_order_id = $1`, "F-STASH-1").Scan(&count); err != nil {
		t.Fatalf("query pending_order_updates count: %v", err)
	}
	if count != 0 {
		t.Errorf("pending_order_updates count = %d, want 0 (must be consumed)", count)
	}

	// 5. Verify audit event was written
	events, err := s.OrderEventsByFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("OrderEventsByFollowerOrder: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("expected status_update audit event, got none")
	}
	if events[len(events)-1].EventType != "status_update" {
		t.Errorf("last event type = %q, want status_update", events[len(events)-1].EventType)
	}
}

func TestSweepPendingOrderUpdates(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()

	// Insert stale update (>24h old) and fresh update (<24h old)
	_, err := pool.Exec(ctx, `
		INSERT INTO pending_order_updates (broker_order_id, status, filled_quantity, average_price, raw_payload, received_at)
		VALUES ($1, 'COMPLETE', 10, 100, '{}', now() - INTERVAL '25 hours')`, "STALE-1")
	if err != nil {
		t.Fatalf("insert stale pending update: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO pending_order_updates (broker_order_id, status, filled_quantity, average_price, raw_payload, received_at)
		VALUES ($1, 'COMPLETE', 10, 100, '{}', now())`, "FRESH-1")
	if err != nil {
		t.Fatalf("insert fresh pending update: %v", err)
	}

	cutoff := time.Now().Add(-24 * time.Hour)
	deleted, err := s.SweepPendingOrderUpdates(ctx, cutoff)
	if err != nil {
		t.Fatalf("SweepPendingOrderUpdates: %v", err)
	}

	foundStale := false
	for _, id := range deleted {
		if id == "STALE-1" {
			foundStale = true
		}
		if id == "FRESH-1" {
			t.Errorf("fresh pending order update FRESH-1 was unexpectedly swept")
		}
	}
	if !foundStale {
		t.Errorf("SweepPendingOrderUpdates did not return STALE-1, got %v", deleted)
	}
}

func TestUpdateFollowerOrderFailed_SetsTerminalStatusAndLastError(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: master, BrokerOrderID: "1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}
	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID: fillID, FollowerID: follower,
		IdempotencyTag: domain.IdempotencyTag(fillID, follower),
		IntendedQty:    50, LotSize: 1, SizingReason: domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	if err := s.UpdateFollowerOrderFailed(ctx, orderID, domain.TerminalDeadLettered, "no capital"); err != nil {
		t.Fatalf("UpdateFollowerOrderFailed: %v", err)
	}

	got, err := s.GetFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetFollowerOrder: %v", err)
	}
	if got.TerminalStatus != domain.TerminalDeadLettered {
		t.Errorf("TerminalStatus = %q, want %q", got.TerminalStatus, domain.TerminalDeadLettered)
	}
	if got.LastError != "no capital" {
		t.Errorf("LastError = %q, want %q", got.LastError, "no capital")
	}
	if got.AttemptCount != 1 {
		t.Errorf("AttemptCount = %d, want 1", got.AttemptCount)
	}
}

func TestAccounts_ListsAllWithFollowLinkFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")
	maxQty := 10
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID: follower, MasterID: master,
		CloneFactor: decimal.NewFromFloat(0.5), MaxQtyPerOrder: maxQty, Enabled: true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	accounts, err := s.Accounts(ctx, nil)
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accounts) != 2 {
		t.Fatalf("got %d accounts, want 2", len(accounts))
	}

	var gotMaster, gotFollower *domain.Account
	for i := range accounts {
		switch accounts[i].ID {
		case master:
			gotMaster = &accounts[i]
		case follower:
			gotFollower = &accounts[i]
		}
	}
	if gotMaster == nil || gotFollower == nil {
		t.Fatalf("missing rows: master=%v follower=%v", gotMaster, gotFollower)
	}
	if gotMaster.MasterID != nil || gotMaster.CloneFactor != nil || gotMaster.MaxQtyPerOrder != nil {
		t.Errorf("master row should have nil group fields, got %+v", gotMaster)
	}
	if !gotMaster.Enabled {
		t.Errorf("master row Enabled = false, want true")
	}
	if gotFollower.MasterID == nil || *gotFollower.MasterID != master {
		t.Errorf("follower MasterID = %v, want %v", gotFollower.MasterID, master)
	}
	if gotFollower.CloneFactor == nil || !gotFollower.CloneFactor.Equal(decimal.NewFromFloat(0.5)) {
		t.Errorf("follower CloneFactor = %v, want 0.5", gotFollower.CloneFactor)
	}
	if gotFollower.MaxQtyPerOrder == nil || *gotFollower.MaxQtyPerOrder != maxQty {
		t.Errorf("follower MaxQtyPerOrder = %v, want %d", gotFollower.MaxQtyPerOrder, maxQty)
	}
	if !gotFollower.Enabled {
		t.Errorf("follower Enabled = false, want true")
	}
}

func TestAccounts_FiltersByIDs(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := seedAccount(t, s, "master")
	_ = seedAccount(t, s, "master")

	accounts, err := s.Accounts(ctx, []uuid.UUID{a})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accounts) != 1 || accounts[0].ID != a {
		t.Fatalf("Accounts(ids) = %+v, want just %v", accounts, a)
	}
}

func TestCreateAccount_DuplicateBrokerUserIDReturnsErrDuplicate(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	_, brokerUserID := seedAccountWithSecret(t, s, "master", "secret")

	err := s.CreateAccount(ctx, uuid.New(), "Another Master", "master", "zerodha", brokerUserID, "key2", "secret2", "127.0.0.1")
	if !errors.Is(err, domain.ErrDuplicate) {
		t.Fatalf("CreateAccount duplicate broker_user_id: err = %v, want ErrDuplicate", err)
	}
}

func TestCreateFollowLink_DuplicateFollowerReturnsErrDuplicate(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID: follower, MasterID: master,
		CloneFactor: decimal.NewFromFloat(0.5), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID: follower, MasterID: master,
		CloneFactor: decimal.NewFromFloat(0.5), Enabled: true,
	})
	if !errors.Is(err, domain.ErrDuplicate) {
		t.Fatalf("CreateFollowLink duplicate follower: err = %v, want ErrDuplicate", err)
	}
}

func TestCreateFollowLinksBatch_Success(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	f1 := seedAccount(t, s, "follower")
	f2 := seedAccount(t, s, "follower")
	f3 := seedAccount(t, s, "follower")

	detail, err := s.GroupDetail(ctx, master)
	if err != nil {
		t.Fatalf("GroupDetail: %v", err)
	}

	links := []domain.FollowLink{
		{FollowerID: f1, GroupID: detail.GroupID, CloneFactor: decimal.RequireFromString("1.5"), MaxQtyPerOrder: 50, Enabled: true},
		{FollowerID: f2, GroupID: detail.GroupID, CloneFactor: decimal.RequireFromString("0.5"), MaxQtyPerOrder: 0, Enabled: true},
		{FollowerID: f3, GroupID: detail.GroupID, CloneFactor: decimal.RequireFromString("2.0"), MaxQtyPerOrder: 100, Enabled: true},
	}

	if err := s.CreateFollowLinksBatch(ctx, detail.GroupID, links); err != nil {
		t.Fatalf("CreateFollowLinksBatch: %v", err)
	}

	enabled, err := s.EnabledFollowLinks(ctx, master)
	if err != nil {
		t.Fatalf("EnabledFollowLinks: %v", err)
	}
	if len(enabled) != 3 {
		t.Fatalf("expected 3 links, got %d", len(enabled))
	}

	byFollower := make(map[uuid.UUID]domain.FollowLink)
	for _, l := range enabled {
		byFollower[l.FollowerID] = l
	}

	if l, ok := byFollower[f1]; !ok || !l.CloneFactor.Equal(decimal.RequireFromString("1.5")) || l.MaxQtyPerOrder != 50 {
		t.Errorf("f1 mismatch: %+v", l)
	}
	if l, ok := byFollower[f2]; !ok || !l.CloneFactor.Equal(decimal.RequireFromString("0.5")) || l.MaxQtyPerOrder != 0 {
		t.Errorf("f2 mismatch: %+v", l)
	}
	if l, ok := byFollower[f3]; !ok || !l.CloneFactor.Equal(decimal.RequireFromString("2.0")) || l.MaxQtyPerOrder != 100 {
		t.Errorf("f3 mismatch: %+v", l)
	}
}

func TestCreateFollowLinksBatch_DuplicateInBatch_RollsBackAll(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	f1 := seedAccount(t, s, "follower")
	f2 := seedAccount(t, s, "follower")

	detail, err := s.GroupDetail(ctx, master)
	if err != nil {
		t.Fatalf("GroupDetail: %v", err)
	}

	// Passing f1 twice in the same batch
	links := []domain.FollowLink{
		{FollowerID: f1, GroupID: detail.GroupID, CloneFactor: decimal.NewFromFloat(1.0)},
		{FollowerID: f2, GroupID: detail.GroupID, CloneFactor: decimal.NewFromFloat(1.0)},
		{FollowerID: f1, GroupID: detail.GroupID, CloneFactor: decimal.NewFromFloat(2.0)},
	}

	err = s.CreateFollowLinksBatch(ctx, detail.GroupID, links)
	if !errors.Is(err, domain.ErrDuplicate) {
		t.Fatalf("expected ErrDuplicate, got %v", err)
	}

	// Ensure atomic rollback: f1 and f2 should not be attached
	enabled, err := s.EnabledFollowLinks(ctx, master)
	if err != nil {
		t.Fatalf("EnabledFollowLinks: %v", err)
	}
	if len(enabled) != 0 {
		t.Fatalf("expected 0 links after rollback, got %d", len(enabled))
	}
}

func TestCreateFollowLinksBatch_AlreadyAttached_RollsBackAll(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	f1 := seedAccount(t, s, "follower")
	f2 := seedAccount(t, s, "follower")

	detail, err := s.GroupDetail(ctx, master)
	if err != nil {
		t.Fatalf("GroupDetail: %v", err)
	}

	// f1 is already attached
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID: f1, GroupID: detail.GroupID, CloneFactor: decimal.NewFromFloat(1.0), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	// Batch includes unattached f2 and already-attached f1
	links := []domain.FollowLink{
		{FollowerID: f2, GroupID: detail.GroupID, CloneFactor: decimal.NewFromFloat(1.0), Enabled: true},
		{FollowerID: f1, GroupID: detail.GroupID, CloneFactor: decimal.NewFromFloat(1.0), Enabled: true},
	}

	err = s.CreateFollowLinksBatch(ctx, detail.GroupID, links)
	if !errors.Is(err, domain.ErrDuplicate) {
		t.Fatalf("expected ErrDuplicate, got %v", err)
	}

	// Ensure f2 was NOT attached
	enabled, err := s.EnabledFollowLinks(ctx, master)
	if err != nil {
		t.Fatalf("EnabledFollowLinks: %v", err)
	}
	if len(enabled) != 1 || enabled[0].FollowerID != f1 {
		t.Fatalf("expected only f1 attached, got %+v", enabled)
	}
}

func TestCreateFollowLinksBatch_EdgeCases(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Empty links slice
	if err := s.CreateFollowLinksBatch(ctx, uuid.New(), nil); err != nil {
		t.Errorf("empty batch: expected nil, got %v", err)
	}

	// Nil groupID
	if err := s.CreateFollowLinksBatch(ctx, uuid.Nil, []domain.FollowLink{{FollowerID: uuid.New(), CloneFactor: decimal.NewFromFloat(1.0)}}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("nil groupID: expected ErrNotFound, got %v", err)
	}

	// Non-existent group
	fakeGroup := uuid.New()
	follower := seedAccount(t, s, "follower")
	err := s.CreateFollowLinksBatch(ctx, fakeGroup, []domain.FollowLink{{FollowerID: follower, CloneFactor: decimal.NewFromFloat(1.0)}})
	if !errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("fake group: expected conflict/not found, got %v", err)
	}
}

func TestUpdateFollowLinkTerms_UpdatesFields(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID: follower, MasterID: master,
		CloneFactor: decimal.NewFromFloat(0.5), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	newMaxQty := 25
	if err := s.UpdateFollowLinkTerms(ctx, follower, decimal.NewFromFloat(0.75), &newMaxQty); err != nil {
		t.Fatalf("UpdateFollowLinkTerms: %v", err)
	}

	accounts, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accounts) != 1 {
		t.Fatalf("got %d accounts, want 1", len(accounts))
	}
	got := accounts[0]
	if got.CloneFactor == nil || !got.CloneFactor.Equal(decimal.NewFromFloat(0.75)) {
		t.Errorf("CloneFactor = %v, want 0.75", got.CloneFactor)
	}
	if got.MaxQtyPerOrder == nil || *got.MaxQtyPerOrder != newMaxQty {
		t.Errorf("MaxQtyPerOrder = %v, want %d", got.MaxQtyPerOrder, newMaxQty)
	}
}

func TestUpdateFollowLinkTerms_NotFoundForNonFollower(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	err := s.UpdateFollowLinkTerms(ctx, master, decimal.NewFromFloat(0.5), nil)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpdateFollowLinkTerms on non-follower: err = %v, want ErrNotFound", err)
	}
}

func TestSetAccountStatus_Updates(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	if err := s.SetAccountStatus(ctx, master, domain.AccountStatusError); err != nil {
		t.Fatalf("SetAccountStatus: %v", err)
	}

	accounts, err := s.Accounts(ctx, []uuid.UUID{master})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if accounts[0].Status != "error" {
		t.Errorf("Status = %q, want error", accounts[0].Status)
	}
}

func TestSetAccountStatus_Invalid(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	err := s.SetAccountStatus(ctx, master, domain.AccountStatus("invalid_value"))
	if !errors.Is(err, domain.ErrInvalidAccountStatus) {
		t.Fatalf("SetAccountStatus invalid status: err = %v, want ErrInvalidAccountStatus", err)
	}
}

func TestSetAccountStatus_NotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	err := s.SetAccountStatus(ctx, uuid.New(), domain.AccountStatusError)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SetAccountStatus unknown id: err = %v, want ErrNotFound", err)
	}
}

func TestDeleteAccount_Succeeds(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	if err := s.DeleteAccount(ctx, master); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}

	accounts, err := s.Accounts(ctx, []uuid.UUID{master})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accounts) != 0 {
		t.Fatalf("account still present after delete: %+v", accounts)
	}
}

func TestDeleteAccount_ConflictWhenReferenced(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID: follower, MasterID: master,
		CloneFactor: decimal.NewFromFloat(0.5), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	if err := s.DeleteAccount(ctx, master); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("DeleteAccount referenced master: err = %v, want ErrConflict", err)
	}
	if err := s.DeleteAccount(ctx, follower); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("DeleteAccount referenced follower: err = %v, want ErrConflict", err)
	}
}

func TestDeleteAccount_NotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	err := s.DeleteAccount(ctx, uuid.New())
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteAccount unknown id: err = %v, want ErrNotFound", err)
	}
}

func TestDeleteFollowLink_Succeeds(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID: follower, MasterID: master,
		CloneFactor: decimal.NewFromFloat(0.5), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	if err := s.DeleteFollowLink(ctx, follower); err != nil {
		t.Fatalf("DeleteFollowLink: %v", err)
	}

	accounts, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if accounts[0].MasterID != nil {
		t.Errorf("MasterID = %v after detach, want nil", accounts[0].MasterID)
	}

	// Now that the follower has no references, it can be deleted.
	if err := s.DeleteAccount(ctx, follower); err != nil {
		t.Fatalf("DeleteAccount after detach: %v", err)
	}
}

func TestDeleteAccount_WithOrderHistory_PreservesOrdersAndFreesIP(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	// Set a known IP on proxy_ips table and follower
	testIP := "192.168.100.55"
	if err := s.UpsertProxyIP(ctx, domain.ProxyIP{
		IPAddress:  testIP,
		IPType:     "ipv4",
		Host:       "proxy.example.com",
		Port:       8080,
		Username:   "user",
		Password:   "pass",
		ValidFrom:  time.Now().Add(-24 * time.Hour),
		ValidUntil: time.Now().Add(24 * time.Hour),
		Plan:       "PRO",
	}); err != nil {
		t.Fatalf("UpsertProxyIP: %v", err)
	}
	if err := s.SetAccountIPAddress(ctx, follower, testIP); err != nil {
		t.Fatalf("SetAccountIPAddress: %v", err)
	}

	// Verify testIP is NOT available while assigned to follower
	availBefore, err := s.AvailableProxyIPs(ctx, "", nil)
	if err != nil {
		t.Fatalf("AvailableProxyIPs before: %v", err)
	}
	for _, ip := range availBefore {
		if ip.IPAddress == testIP {
			t.Fatalf("expected %s to be assigned, but was in available list", testIP)
		}
	}

	// Insert master fill and follower order
	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID:       master,
		BrokerOrderID:  "m-order-1",
		Exchange:       "NSE",
		Tradingsymbol:  "RELIANCE",
		FilledQuantity: 10,
		AveragePrice:   decimal.NewFromInt(2500),
		Status:         "COMPLETE",
		OrderTimestamp: time.Now(),
		RawPayload:     []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID:   fillID,
		FollowerID:     follower,
		IdempotencyTag: "tag-1",
		IntendedQty:    10,
		LotSize:        1,
		SizingReason:   domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	// Now delete the follower. Even though order history exists, this MUST succeed!
	if err := s.DeleteAccount(ctx, follower); err != nil {
		t.Fatalf("DeleteAccount with order history failed: %v, want success", err)
	}

	// 1. Account should no longer appear in Accounts listing
	accs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accs) != 0 {
		t.Fatalf("expected account to be hidden, found: %+v", accs)
	}

	// 2. Proxy IP should immediately be available again
	availAfter, err := s.AvailableProxyIPs(ctx, "", nil)
	if err != nil {
		t.Fatalf("AvailableProxyIPs after: %v", err)
	}
	found := false
	for _, ip := range availAfter {
		if ip.IPAddress == testIP {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected IP %s to be freed and available, but was not found in available list", testIP)
	}

	// 3. Follower order MUST still exist in database
	var gotFollowerID uuid.UUID
	err = pool.QueryRow(ctx, "SELECT follower_id FROM follower_orders WHERE id = $1", orderID).Scan(&gotFollowerID)
	if err != nil {
		t.Fatalf("follower_orders row should still exist in DB, got err = %v", err)
	}
	if gotFollowerID != follower {
		t.Fatalf("gotFollowerID = %v, want %v", gotFollowerID, follower)
	}
}

func TestReactivateAccount_RestoresOrderHistory(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	accs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil || len(accs) == 0 {
		t.Fatalf("Accounts: %v", err)
	}
	brokerUserID := accs[0].BrokerAccountID

	// Create an order
	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID:       master,
		BrokerOrderID:  "m-order-reactivate",
		Exchange:       "NSE",
		Tradingsymbol:  "INFY",
		FilledQuantity: 10,
		AveragePrice:   decimal.NewFromInt(1500),
		Status:         "COMPLETE",
		OrderTimestamp: time.Now(),
		RawPayload:     []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}
	placedQty := 10
	_, err = s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID:   fillID,
		FollowerID:     follower,
		IdempotencyTag: "tag-reactivate-1",
		IntendedQty:    10,
		LotSize:        1,
		SizingReason:   domain.ReasonOK,
		PlacedQty:      &placedQty,
		TerminalStatus: "COMPLETE",
		FilledQty:      10,
		Tradingsymbol:  "INFY",
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	// Delete the follower
	if err := s.DeleteAccount(ctx, follower); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}

	// Account is hidden
	delAccs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil || len(delAccs) != 0 {
		t.Fatalf("expected 0 accounts for deleted follower, got %d", len(delAccs))
	}

	// Re-add the same broker user id with CreateAccountWithCredentials
	newID := uuid.New()
	restoredID, err := s.CreateAccountWithCredentials(ctx, newID, "Restored Account", "follower", "zerodha", brokerUserID, "new-key", "new-secret", "10.0.99.1", "new-pass", "new-totp")
	if err != nil {
		t.Fatalf("CreateAccountWithCredentials (reactivation): %v", err)
	}
	if restoredID != follower {
		t.Fatalf("restoredID = %v, want original ID %v", restoredID, follower)
	}

	// The account should now appear in Accounts listing with new details
	restoredAccs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil || len(restoredAccs) != 1 {
		t.Fatalf("Accounts after reactivation: len = %d, want 1, err = %v", len(restoredAccs), err)
	}
	if restoredAccs[0].Name != "Restored Account" {
		t.Errorf("Name = %v, want Restored Account", restoredAccs[0].Name)
	}
	if restoredAccs[0].IPAddress != "10.0.99.1" {
		t.Errorf("IPAddress = %v, want 10.0.99.1", restoredAccs[0].IPAddress)
	}

	// Order history should immediately be accessible again!
	ordersDetail, err := s.AccountOrders(ctx, follower, "open_orders", 1, 10)
	if err != nil {
		t.Fatalf("AccountOrders: %v", err)
	}
	if len(ordersDetail.OpenOrders) == 0 {
		t.Fatalf("expected order history to be restored, but found 0 open orders")
	}

	// Attempting to re-add while already active should return ErrDuplicate
	_, err = s.CreateAccountWithCredentials(ctx, uuid.New(), "Another Account", "follower", "zerodha", brokerUserID, "k", "s", "10.0.99.2", "p", "t")
	if !errors.Is(err, domain.ErrDuplicate) {
		t.Fatalf("re-adding active account err = %v, want ErrDuplicate", err)
	}
}

func TestDeleteMasterAccount_WithFillsAndEmptyGroup_DissolvesGroupAndPreservesFills(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID:       master,
		BrokerOrderID:  "master-order-x",
		Exchange:       "NSE",
		Tradingsymbol:  "TCS",
		FilledQuantity: 5,
		AveragePrice:   decimal.NewFromInt(3800),
		Status:         "COMPLETE",
		OrderTimestamp: time.Now(),
		RawPayload:     []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	// Master has group with 0 followers. Deleting master must succeed!
	if err := s.DeleteAccount(ctx, master); err != nil {
		t.Fatalf("DeleteAccount master: %v", err)
	}

	// 1. Master is hidden from Accounts
	accs, err := s.Accounts(ctx, []uuid.UUID{master})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accs) != 0 {
		t.Fatalf("expected master to be hidden, got %+v", accs)
	}

	// 2. Group was dissolved
	groups, err := s.Groups(ctx)
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("expected 0 groups after master deletion, got %d", len(groups))
	}

	// 3. master_fills row STILL EXISTS in database
	var gotMasterID uuid.UUID
	err = pool.QueryRow(ctx, "SELECT master_id FROM master_fills WHERE id = $1", fillID).Scan(&gotMasterID)
	if err != nil {
		t.Fatalf("master_fills row should still exist in DB, got err = %v", err)
	}
	if gotMasterID != master {
		t.Fatalf("gotMasterID = %v, want %v", gotMasterID, master)
	}
}

func TestDeleteAccount_WithOrderEvents_PreservesAuditTrail(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID:       master,
		BrokerOrderID:  "m-order-events",
		Exchange:       "NSE",
		Tradingsymbol:  "SBIN",
		FilledQuantity: 20,
		AveragePrice:   decimal.NewFromInt(600),
		Status:         "COMPLETE",
		OrderTimestamp: time.Now(),
		RawPayload:     []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID:   fillID,
		FollowerID:     follower,
		IdempotencyTag: "tag-events-1",
		IntendedQty:    20,
		LotSize:        1,
		SizingReason:   domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	// Append order event for follower account
	if err := s.AppendOrderEvent(ctx, domain.OrderEvent{
		FollowerOrderID: &orderID,
		MasterFillID:    &fillID,
		AccountID:       follower,
		EventType:       "placed",
		Payload:         []byte(`{"status":"placed"}`),
	}); err != nil {
		t.Fatalf("AppendOrderEvent: %v", err)
	}

	// Delete follower with order events
	if err := s.DeleteAccount(ctx, follower); err != nil {
		t.Fatalf("DeleteAccount with order events: %v", err)
	}

	// order_events row MUST still exist in database
	var eventCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM order_events WHERE account_id = $1", follower).Scan(&eventCount)
	if err != nil {
		t.Fatalf("query order_events: %v", err)
	}
	if eventCount != 1 {
		t.Fatalf("order_events count = %d, want 1", eventCount)
	}
}

func TestDeletedAccount_HiddenFromLookupAndOrders(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	follower := seedAccount(t, s, "follower")

	accs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil || len(accs) == 0 {
		t.Fatalf("Accounts: %v", err)
	}
	brokerUserID := accs[0].BrokerAccountID

	// Delete follower
	if err := s.DeleteAccount(ctx, follower); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}

	// 1. AccountByBrokerUserID MUST return ErrNotFound (so postback webhook drops callbacks for deleted account)
	_, _, _, err = s.AccountByBrokerUserID(ctx, brokerUserID)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("AccountByBrokerUserID for deleted account = %v, want ErrNotFound", err)
	}

	// 2. AccountOrders MUST return ErrNotFound
	_, err = s.AccountOrders(ctx, follower, "open_orders", 1, 10)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("AccountOrders for deleted account = %v, want ErrNotFound", err)
	}
}

func TestReactivateAccount_AttachToGroupAndIPConflict(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	// Follower attached to master's group
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID:  follower,
		MasterID:    master,
		CloneFactor: decimal.NewFromFloat(1.0),
		Enabled:     true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	accs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil || len(accs) == 0 {
		t.Fatalf("Accounts: %v", err)
	}
	brokerUserID := accs[0].BrokerAccountID

	// Detach follower and delete it
	if err := s.DeleteFollowLink(ctx, follower); err != nil {
		t.Fatalf("DeleteFollowLink: %v", err)
	}
	if err := s.DeleteAccount(ctx, follower); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}

	// Seed another active account holding IP 10.0.88.88
	activeOther := uuid.New()
	if err := s.CreateAccount(ctx, activeOther, "Other", "follower", "zerodha", "OTHER_USER", "k", "s", "10.0.88.88"); err != nil {
		t.Fatalf("CreateAccount activeOther: %v", err)
	}

	// Attempting to reactivate with 10.0.88.88 MUST return ErrIPAlreadyAssigned
	_, err = s.CreateAccountWithCredentials(ctx, uuid.New(), "Reactivated", "follower", "zerodha", brokerUserID, "k", "s", "10.0.88.88", "p", "t")
	if !errors.Is(err, domain.ErrIPAlreadyAssigned) {
		t.Fatalf("reactivating with taken IP err = %v, want ErrIPAlreadyAssigned", err)
	}

	// Reactivating with free IP 10.0.88.99 succeeds and returns original UUID
	restoredID, err := s.CreateAccountWithCredentials(ctx, uuid.New(), "Reactivated Follower", "follower", "zerodha", brokerUserID, "k", "s", "10.0.88.99", "p", "t")
	if err != nil {
		t.Fatalf("reactivate with free IP: %v", err)
	}
	if restoredID != follower {
		t.Fatalf("restoredID = %v, want original %v", restoredID, follower)
	}

	// Attach restored follower back to group
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		FollowerID:  restoredID,
		MasterID:    master,
		CloneFactor: decimal.NewFromFloat(2.0),
		Enabled:     true,
	}); err != nil {
		t.Fatalf("CreateFollowLink after reactivation: %v", err)
	}

	// Verify GroupDetail shows restored follower
	detail, err := s.GroupDetail(ctx, master)
	if err != nil {
		t.Fatalf("GroupDetail: %v", err)
	}
	if len(detail.Followers) != 1 {
		t.Fatalf("GroupDetail followers count = %d, want 1", len(detail.Followers))
	}
	if detail.Followers[0].AccountID != follower {
		t.Errorf("detail AccountID = %v, want %v", detail.Followers[0].AccountID, follower)
	}
}

func TestSetAccountAPIKey_UpdatesKey(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	accountID, _ := seedAccountWithSecret(t, s, "master", "initial-secret")

	if err := s.SetAccountAPIKey(ctx, accountID, "new-api-key"); err != nil {
		t.Fatalf("SetAccountAPIKey: %v", err)
	}

	accs, err := s.Accounts(ctx, []uuid.UUID{accountID})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accs) != 1 {
		t.Fatalf("Accounts len = %d, want 1", len(accs))
	}
	if accs[0].ApiKey != "new-api-key" {
		t.Errorf("ApiKey = %q, want %q", accs[0].ApiKey, "new-api-key")
	}
	if accs[0].ApiSecret != "initial-secret" {
		t.Errorf("ApiSecret = %q, want %q", accs[0].ApiSecret, "initial-secret")
	}
}

func TestSetAccountAPISecret_UpdatesSecret(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	accountID, _ := seedAccountWithSecret(t, s, "follower", "initial-secret")

	if err := s.SetAccountAPISecret(ctx, accountID, "updated-secret"); err != nil {
		t.Fatalf("SetAccountAPISecret: %v", err)
	}

	accs, err := s.Accounts(ctx, []uuid.UUID{accountID})
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	if len(accs) != 1 {
		t.Fatalf("Accounts len = %d, want 1", len(accs))
	}
	if accs[0].ApiSecret != "updated-secret" {
		t.Errorf("ApiSecret = %q, want %q", accs[0].ApiSecret, "updated-secret")
	}
}

func TestDeleteFollowLink_NotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	master := seedAccount(t, s, "master")

	err := s.DeleteFollowLink(ctx, master)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteFollowLink non-follower: err = %v, want ErrNotFound", err)
	}
}

func TestInsertDirectFollowerOrder_InsertsAndFetchesDirectOrder(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	followerID := seedAccount(t, s, "follower")

	upd := domain.OrderUpdate{
		FollowerID:      followerID,
		BrokerOrderID:   "DIRECT-001",
		Tradingsymbol:   "RELIANCE",
		Exchange:        "NSE",
		Product:         "CNC",
		TransactionType: "BUY",
		OrderType:       "MARKET",
		Quantity:        5,
		FilledQuantity:  5,
		AveragePrice:    decimal.NewFromFloat(2500.50),
		Status:          domain.TerminalComplete,
	}

	orderID, err := s.InsertDirectFollowerOrder(ctx, upd)
	if err != nil {
		t.Fatalf("InsertDirectFollowerOrder: %v", err)
	}
	if orderID <= 0 {
		t.Fatalf("got orderID %d, want > 0", orderID)
	}

	order, err := s.GetFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetFollowerOrder: %v", err)
	}
	if order.MasterFillID != 0 {
		t.Errorf("MasterFillID = %d, want 0", order.MasterFillID)
	}
	if order.BrokerOrderID != "DIRECT-001" {
		t.Errorf("BrokerOrderID = %q, want DIRECT-001", order.BrokerOrderID)
	}
	if order.Tradingsymbol != "RELIANCE" || order.Exchange != "NSE" {
		t.Errorf("Tradingsymbol/Exchange = %q/%q", order.Tradingsymbol, order.Exchange)
	}
	if order.Origin != "manual" {
		t.Errorf("Origin = %q, want manual", order.Origin)
	}
	if order.TerminalStatus != domain.TerminalComplete {
		t.Errorf("TerminalStatus = %q, want COMPLETE", order.TerminalStatus)
	}
	if order.FilledQty != 5 {
		t.Errorf("FilledQty = %d, want 5", order.FilledQty)
	}
}

func TestUpdateFollowerOrderByTag_ResolvesInFlightWorkerOrder(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	masterID := seedAccount(t, s, "master")
	followerID := seedAccount(t, s, "follower")
	masterFillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: masterID, BrokerOrderID: "MF-TAG-1", Exchange: "NSE", Tradingsymbol: "INFY",
		InstrumentToken: 1, TransactionType: "BUY", Product: "MIS", OrderType: "MARKET",
		FilledQuantity: 100, AveragePrice: decimal.NewFromInt(100), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	tag := "test-tag-race-12345"
	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID:   masterFillID,
		FollowerID:     followerID,
		IdempotencyTag: tag,
		IntendedQty:    10,
		LotSize:        1,
		SizingReason:   domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	// Postback arrives with tag before worker placement write
	updatedID, err := s.UpdateFollowerOrderByTag(ctx, followerID, tag, "BROKER-ORD-123", domain.TerminalComplete, 10, decimal.NewFromFloat(100.5))
	if err != nil {
		t.Fatalf("UpdateFollowerOrderByTag: %v", err)
	}
	if updatedID != orderID {
		t.Errorf("updatedID = %d, want %d", updatedID, orderID)
	}

	order, err := s.GetFollowerOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetFollowerOrder: %v", err)
	}
	if order.BrokerOrderID != "BROKER-ORD-123" {
		t.Errorf("BrokerOrderID = %q, want BROKER-ORD-123", order.BrokerOrderID)
	}
	if order.TerminalStatus != domain.TerminalComplete {
		t.Errorf("TerminalStatus = %q, want COMPLETE", order.TerminalStatus)
	}
}

func TestStore_Instruments_AllowsMultipleTokensForSameSymbol(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// 1. Verify idempotency of Migrate
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate call failed: %v", err)
	}

	// 2. Insert Kite instrument for NSE:RELIANCE
	kiteIns := domain.Instrument{
		InstrumentToken: 738561,
		Broker:          "kite",
		Exchange:        "NSE",
		Tradingsymbol:   "RELIANCE",
		LotSize:         1,
		TickSize:        decimal.NewFromFloat(0.05),
	}
	if err := s.UpsertInstrument(ctx, kiteIns); err != nil {
		t.Fatalf("failed to insert kite instrument: %v", err)
	}

	// 3. Insert Dhan instrument with same Exchange & Tradingsymbol
	dhanIns := domain.Instrument{
		InstrumentToken: 100000002885,
		Broker:          "dhan",
		Exchange:        "NSE",
		Tradingsymbol:   "RELIANCE",
		LotSize:         1,
		TickSize:        decimal.NewFromFloat(0.05),
		SecurityID:      "2885",
		ExchangeSegment: "NSE_EQ",
	}
	if err := s.UpsertInstrument(ctx, dhanIns); err != nil {
		t.Fatalf("failed to insert dhan instrument with same exchange:tradingsymbol: %v", err)
	}

	// 4. BatchInsertInstruments with multiple weekly option contracts sharing the same tradingsymbol
	// (mirroring Dhan's scrip master behavior for weekly options)
	batch := []domain.Instrument{
		{
			InstrumentToken: 1000001129279,
			Broker:          "dhan",
			Exchange:        "BSE",
			Tradingsymbol:   "SENSEX-Nov2026-68400-PE",
			LotSize:         20,
			TickSize:        decimal.NewFromFloat(5.0),
			SecurityID:      "1129279",
			ExchangeSegment: "BSE_FNO",
		},
		{
			InstrumentToken: 1000001134144,
			Broker:          "dhan",
			Exchange:        "BSE",
			Tradingsymbol:   "SENSEX-Nov2026-68400-PE", // same symbol, distinct token/securityID
			LotSize:         20,
			TickSize:        decimal.NewFromFloat(5.0),
			SecurityID:      "1134144",
			ExchangeSegment: "BSE_FNO",
		},
	}
	if err := s.BatchInsertInstruments(ctx, batch); err != nil {
		t.Fatalf("BatchInsertInstruments failed on weekly option duplicates: %v", err)
	}

	// 5. LotSize resolution returns the expected lot size
	lot, err := s.InstrumentLotSize(ctx, "BSE", "SENSEX-Nov2026-68400-PE")
	if err != nil {
		t.Fatalf("InstrumentLotSize failed: %v", err)
	}
	if lot != 20 {
		t.Errorf("lot size = %d, want 20", lot)
	}
}

func TestReplaceBrokerInstruments_AtomicAndRollback(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Seed existing angelone and kite rows.
	seed := []domain.Instrument{
		{
			InstrumentToken: 3000000003045,
			Broker:          "angelone",
			Exchange:        "NSE",
			Tradingsymbol:   "SBIN-EQ",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "3045",
			ExchangeSegment: "NSE",
		},
		{
			InstrumentToken: 12345,
			Broker:          "kite",
			Exchange:        "NSE",
			Tradingsymbol:   "SBIN",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
		},
	}
	if err := s.BatchInsertInstruments(ctx, seed); err != nil {
		t.Fatalf("seed BatchInsertInstruments: %v", err)
	}

	// Positive: atomic replace swaps angelone rows while leaving kite intact.
	nextAngel := []domain.Instrument{
		{
			InstrumentToken: 3000000010099,
			Broker:          "angelone",
			Exchange:        "NSE",
			Tradingsymbol:   "GODREJCP-EQ",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "10099",
			ExchangeSegment: "NSE",
		},
		{
			InstrumentToken: 3500000010099,
			Broker:          "angelone",
			Exchange:        "CDS",
			Tradingsymbol:   "JPYINR27JAN55.75PE",
			LotSize:         1000,
			TickSize:        decimal.RequireFromString("0.25"),
			SecurityID:      "10099",
			ExchangeSegment: "CDS",
		},
	}
	pruned, err := s.ReplaceBrokerInstruments(ctx, "angelone", nextAngel)
	if err != nil {
		t.Fatalf("ReplaceBrokerInstruments positive: %v", err)
	}
	if pruned != 1 {
		t.Errorf("pruned = %d, want 1", pruned)
	}
	counts, err := s.InstrumentCountByBroker(ctx)
	if err != nil {
		t.Fatalf("InstrumentCountByBroker: %v", err)
	}
	if counts["angelone"] != 2 || counts["kite"] != 1 {
		t.Errorf("counts = %+v, want angelone=2 kite=1", counts)
	}

	// Negative: duplicate instrument_token within the replacement batch fails mid-tx and rolls back the DELETE.
	badBatch := []domain.Instrument{
		{
			InstrumentToken: 3000000099999,
			Broker:          "angelone",
			Exchange:        "NSE",
			Tradingsymbol:   "DUP1-EQ",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "99999",
			ExchangeSegment: "NSE",
		},
		{
			InstrumentToken: 3000000099999,
			Broker:          "angelone",
			Exchange:        "NSE",
			Tradingsymbol:   "DUP2-EQ",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "99999",
			ExchangeSegment: "NSE",
		},
	}
	if _, err := s.ReplaceBrokerInstruments(ctx, "angelone", badBatch); err == nil {
		t.Fatal("expected error when batch contains duplicate instrument_token")
	}
	countsAfter, err := s.InstrumentCountByBroker(ctx)
	if err != nil {
		t.Fatalf("InstrumentCountByBroker after rollback: %v", err)
	}
	if countsAfter["angelone"] != 2 || countsAfter["kite"] != 1 {
		t.Errorf("rollback failed: counts = %+v, want angelone=2 kite=1", countsAfter)
	}
}

func TestDeleteGroup_ReleasingAccounts_Default(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	master := seedAccount(t, s, "master")
	f1 := seedAccount(t, s, "follower")
	f2 := seedAccount(t, s, "follower")

	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		MasterID:       master,
		FollowerID:     f1,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink f1: %v", err)
	}
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		MasterID:       master,
		FollowerID:     f2,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink f2: %v", err)
	}

	deletedIDs, err := s.DeleteGroup(ctx, master, false)
	if err != nil {
		t.Fatalf("DeleteGroup default failed: %v", err)
	}
	if len(deletedIDs) != 0 {
		t.Errorf("deletedIDs = %v, want empty on default release", deletedIDs)
	}

	// Verify group is gone
	_, err = s.GroupDetail(ctx, master)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GroupDetail err = %v, want ErrNotFound", err)
	}

	// Verify master account is still active and exists
	accs, err := s.Accounts(ctx, []uuid.UUID{master})
	if err != nil || len(accs) != 1 {
		t.Fatalf("Accounts master: %v, len = %d", err, len(accs))
	}
	if !accs[0].Active {
		t.Errorf("master account should still be active")
	}

	// Verify follower accounts are still active and detached (MasterID is nil)
	fAccs, err := s.Accounts(ctx, []uuid.UUID{f1, f2})
	if err != nil || len(fAccs) != 2 {
		t.Fatalf("Accounts followers: %v, len = %d", err, len(fAccs))
	}
	for _, f := range fAccs {
		if !f.Active {
			t.Errorf("follower %v should still be active", f.ID)
		}
		if f.MasterID != nil {
			t.Errorf("follower %v MasterID = %v, want nil", f.ID, f.MasterID)
		}
	}
}

func TestDeleteGroup_WithContainedAccounts_True(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	master := seedAccount(t, s, "master")
	f1 := seedAccount(t, s, "follower")
	f2 := seedAccount(t, s, "follower")

	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		MasterID:       master,
		FollowerID:     f1,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink f1: %v", err)
	}
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		MasterID:       master,
		FollowerID:     f2,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink f2: %v", err)
	}

	deletedIDs, err := s.DeleteGroup(ctx, master, true)
	if err != nil {
		t.Fatalf("DeleteGroup with delete_accounts=true failed: %v", err)
	}
	if len(deletedIDs) != 3 {
		t.Fatalf("deletedIDs count = %d, want 3; got %v", len(deletedIDs), deletedIDs)
	}

	// Verify group is gone
	_, err = s.GroupDetail(ctx, master)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GroupDetail err = %v, want ErrNotFound", err)
	}

	// Verify all accounts are soft-deleted (Accounts query filters deleted_at IS NULL)
	accs, err := s.Accounts(ctx, []uuid.UUID{master, f1, f2})
	if err != nil {
		t.Fatalf("Accounts query failed: %v", err)
	}
	if len(accs) != 0 {
		t.Errorf("Accounts returned %d rows, want 0 after soft delete", len(accs))
	}
}

func TestDeleteGroup_NotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	_, err := s.DeleteGroup(ctx, uuid.New(), false)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DeleteGroup non-existent: err = %v, want ErrNotFound", err)
	}
}

func TestSwitchAccountRole_FollowerToMaster(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	master := seedAccount(t, s, "master")
	follower := seedAccount(t, s, "follower")

	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		MasterID:       master,
		FollowerID:     follower,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink: %v", err)
	}

	res, err := s.SwitchAccountRole(ctx, postgres.SwitchAccountRoleParams{
		AccountID:  follower,
		TargetRole: "master",
		ReleaseIP:  false,
	})
	if err != nil {
		t.Fatalf("SwitchAccountRole failed: %v", err)
	}
	if res.PreviousRole != "follower" || res.NewRole != "master" {
		t.Errorf("res = %+v, want follower -> master", res)
	}

	// Verify account role in DB
	role, err := s.AccountRole(ctx, follower)
	if err != nil || role != "master" {
		t.Errorf("AccountRole = %q, err = %v, want master", role, err)
	}

	// Verify follow_link is detached
	accs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil || len(accs) != 1 {
		t.Fatalf("Accounts: %v", err)
	}
	if accs[0].MasterID != nil {
		t.Errorf("follower MasterID = %v, want nil", accs[0].MasterID)
	}
	if accs[0].IPAddress == "" {
		t.Errorf("IPAddress should be preserved when ReleaseIP=false")
	}
}

func TestSwitchAccountRole_FollowerToMaster_ReleaseIP(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	follower := seedAccount(t, s, "follower")

	res, err := s.SwitchAccountRole(ctx, postgres.SwitchAccountRoleParams{
		AccountID:  follower,
		TargetRole: "master",
		ReleaseIP:  true,
	})
	if err != nil {
		t.Fatalf("SwitchAccountRole failed: %v", err)
	}
	if res.NewIP != "" {
		t.Errorf("res.NewIP = %q, want empty", res.NewIP)
	}

	accs, err := s.Accounts(ctx, []uuid.UUID{follower})
	if err != nil || len(accs) != 1 {
		t.Fatalf("Accounts: %v", err)
	}
	if accs[0].IPAddress != "" {
		t.Errorf("IPAddress = %q, want empty when ReleaseIP=true", accs[0].IPAddress)
	}
}

func TestSwitchAccountRole_MasterToFollower_ReleasesGroupAndFollowers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	master := seedAccount(t, s, "master")
	f1 := seedAccount(t, s, "follower")
	f2 := seedAccount(t, s, "follower")

	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		MasterID:       master,
		FollowerID:     f1,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink f1: %v", err)
	}
	if err := s.CreateFollowLink(ctx, domain.FollowLink{
		MasterID:       master,
		FollowerID:     f2,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink f2: %v", err)
	}

	newFollowerIP := "192.168.99.10"

	// 1. Attempting to switch master to follower while followers are attached must fail with ErrConflict
	_, err := s.SwitchAccountRole(ctx, postgres.SwitchAccountRoleParams{
		AccountID:  master,
		TargetRole: "follower",
		IPAddress:  newFollowerIP,
	})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("SwitchAccountRole with attached followers err = %v, want ErrConflict", err)
	}

	// 2. Detach followers
	if err := s.DeleteFollowLink(ctx, f1); err != nil {
		t.Fatalf("DeleteFollowLink f1: %v", err)
	}
	if err := s.DeleteFollowLink(ctx, f2); err != nil {
		t.Fatalf("DeleteFollowLink f2: %v", err)
	}

	// 3. Now switching master to follower succeeds and removes the empty group
	res, err := s.SwitchAccountRole(ctx, postgres.SwitchAccountRoleParams{
		AccountID:  master,
		TargetRole: "follower",
		IPAddress:  newFollowerIP,
	})
	if err != nil {
		t.Fatalf("SwitchAccountRole master to follower failed after detaching followers: %v", err)
	}
	if res.NewRole != "follower" || res.NewIP != newFollowerIP {
		t.Errorf("res = %+v, want follower with IP %s", res, newFollowerIP)
	}

	// Verify group is gone
	_, err = s.GroupDetail(ctx, master)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GroupDetail err = %v, want ErrNotFound", err)
	}

	// Verify followers f1 and f2 are still active and detached (not deleted)
	fAccs, err := s.Accounts(ctx, []uuid.UUID{f1, f2})
	if err != nil || len(fAccs) != 2 {
		t.Fatalf("Accounts followers count = %d, err = %v", len(fAccs), err)
	}
	for _, f := range fAccs {
		if !f.Active {
			t.Errorf("follower %v should still be active", f.ID)
		}
		if f.MasterID != nil {
			t.Errorf("follower %v MasterID = %v, want nil", f.ID, f.MasterID)
		}
	}

	// Verify former master is now follower with new IP
	mAcc, err := s.Accounts(ctx, []uuid.UUID{master})
	if err != nil || len(mAcc) != 1 {
		t.Fatalf("Accounts former master: %v", err)
	}
	if mAcc[0].Role != "follower" {
		t.Errorf("Role = %q, want follower", mAcc[0].Role)
	}
	if mAcc[0].IPAddress != newFollowerIP {
		t.Errorf("IPAddress = %q, want %q", mAcc[0].IPAddress, newFollowerIP)
	}
}

func TestSwitchAccountRole_ConflictAndNotFound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	master := seedAccount(t, s, "master")

	// Same role returns ErrConflict
	_, err := s.SwitchAccountRole(ctx, postgres.SwitchAccountRoleParams{
		AccountID:  master,
		TargetRole: "master",
	})
	if !errors.Is(err, domain.ErrConflict) {
		t.Errorf("SwitchAccountRole same role: err = %v, want ErrConflict", err)
	}

	// Non-existent account returns ErrNotFound
	_, err = s.SwitchAccountRole(ctx, postgres.SwitchAccountRoleParams{
		AccountID:  uuid.New(),
		TargetRole: "follower",
		IPAddress:  "192.168.1.1",
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("SwitchAccountRole unknown id: err = %v, want ErrNotFound", err)
	}
}

func TestActiveFOInstrumentsForCache_PartitionedAndIndexPriority(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	nearExp := now.AddDate(0, 0, 2)
	monthlyExp := now.AddDate(0, 0, 14)

	// Seed 4,005 dhan rows: 4,002 alphabetical stock options at nearExp + 3 NIFTY index options at monthlyExp
	batch := make([]domain.Instrument, 0, 4020)
	for i := 0; i < 4002; i++ {
		batch = append(batch, domain.Instrument{
			InstrumentToken: int64(1100000000000 + i + 1),
			Broker:          "dhan",
			Exchange:        "NSE",
			Tradingsymbol:   fmt.Sprintf("AARTIIND-Dec2026-%05d-CE", 500+i),
			LotSize:         100,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      fmt.Sprintf("%d", 10000+i),
			ExchangeSegment: "NSE_FNO",
			Expiry:          &nearExp,
		})
	}
	for i := 0; i < 3; i++ {
		batch = append(batch, domain.Instrument{
			InstrumentToken: int64(1100000090000 + i + 1),
			Broker:          "dhan",
			Exchange:        "NSE",
			Tradingsymbol:   fmt.Sprintf("NIFTY-Dec2026-%d-CE", 24000+i*100),
			LotSize:         75,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      fmt.Sprintf("%d", 90000+i),
			ExchangeSegment: "NSE_FNO",
			Expiry:          &monthlyExp,
		})
	}

	// Seed angelone, kite, kotakneo contracts
	batch = append(batch,
		domain.Instrument{
			InstrumentToken: 3100000051001,
			Broker:          "angelone",
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY29DEC2624000CE",
			LotSize:         75,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "51001",
			ExchangeSegment: "NFO",
			Expiry:          &monthlyExp,
		},
		domain.Instrument{
			InstrumentToken: 550001,
			Broker:          "kite",
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY26DEC24000CE",
			LotSize:         75,
			TickSize:        decimal.RequireFromString("0.05"),
			ExchangeSegment: "NFO",
			Expiry:          &monthlyExp,
		},
		domain.Instrument{
			InstrumentToken: 2100000051001,
			Broker:          "kotakneo",
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY26DEC24000CE",
			LotSize:         75,
			TickSize:        decimal.RequireFromString("0.05"),
			ExchangeSegment: "nse_fo",
			Expiry:          &monthlyExp,
		},
	)

	if err := s.BatchInsertInstruments(ctx, batch); err != nil {
		t.Fatalf("BatchInsertInstruments: %v", err)
	}

	loaded, err := s.ActiveFOInstrumentsForCache(ctx)
	if err != nil {
		t.Fatalf("ActiveFOInstrumentsForCache: %v", err)
	}

	counts := map[string]int{}
	hasDhanNifty := false
	for _, ins := range loaded {
		counts[ins.Broker]++
		if ins.Broker == "dhan" && strings.HasPrefix(ins.Tradingsymbol, "NIFTY-") {
			hasDhanNifty = true
		}
	}
	if counts["dhan"] != 4000 {
		t.Errorf("dhan loaded = %d, want 4000 (per-broker cap)", counts["dhan"])
	}
	if !hasDhanNifty {
		t.Error("expected monthly NIFTY index contracts to be prioritized ahead of alphabetical stock options")
	}
	if counts["angelone"] != 1 || counts["kite"] != 1 || counts["kotakneo"] != 1 {
		t.Errorf("non-dhan brokers starved: counts = %+v", counts)
	}
}

func TestInstrumentSecurityIDByBroker_IsolationAndExpiry(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	pastExp := time.Now().UTC().AddDate(0, 0, -5)
	futureExp := time.Now().UTC().AddDate(0, 0, 10)

	seed := []domain.Instrument{
		{
			InstrumentToken: 1000000003045,
			Broker:          "dhan",
			Exchange:        "NSE",
			Tradingsymbol:   "SBIN",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "3045",
			ExchangeSegment: "NSE_EQ",
		},
		{
			InstrumentToken: 3000000003045,
			Broker:          "angelone",
			Exchange:        "NSE",
			Tradingsymbol:   "SBIN-EQ",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "3045",
			ExchangeSegment: "NSE",
		},
		{
			InstrumentToken: 3100000011111,
			Broker:          "angelone",
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTYFUT-SHARED",
			LotSize:         50,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "11111",
			ExchangeSegment: "NFO",
			Expiry:          &pastExp,
		},
		{
			InstrumentToken: 3100000022222,
			Broker:          "angelone",
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTYFUT-SHARED",
			LotSize:         75,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "22222",
			ExchangeSegment: "NFO",
			Expiry:          &futureExp,
		},
	}
	if err := s.BatchInsertInstruments(ctx, seed); err != nil {
		t.Fatalf("BatchInsertInstruments: %v", err)
	}

	// Positive: scoped hits correct broker & prefers active expiry
	secID, exSeg, lot, err := s.InstrumentSecurityIDByBroker(ctx, "angel", "NSE", "SBIN-EQ")
	if err != nil || secID != "3045" || exSeg != "NSE" || lot != 1 {
		t.Errorf("angelone SBIN-EQ = (%q,%q,%d,%v), want (3045,NSE,1,nil)", secID, exSeg, lot, err)
	}
	secID, exSeg, lot, err = s.InstrumentSecurityIDByBroker(ctx, "dhan", "NSE", "SBIN")
	if err != nil || secID != "3045" || exSeg != "NSE_EQ" || lot != 1 {
		t.Errorf("dhan SBIN = (%q,%q,%d,%v), want (3045,NSE_EQ,1,nil)", secID, exSeg, lot, err)
	}
	secID, _, lot, err = s.InstrumentSecurityIDByBroker(ctx, "angelone", "NFO", "NIFTYFUT-SHARED")
	if err != nil || secID != "22222" || lot != 75 {
		t.Errorf("expected active expiry row (22222,75), got (%q,%d,%v)", secID, lot, err)
	}

	// Negative: angelone lookup for "SBIN" must NOT leak dhan's row
	if _, _, _, err := s.InstrumentSecurityIDByBroker(ctx, "angelone", "NSE", "SBIN"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("expected ErrNotFound for angelone SBIN, got %v", err)
	}
	if _, _, _, err := s.InstrumentSecurityIDByBroker(ctx, "dhan", "NSE", "SBIN-EQ"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("expected ErrNotFound for dhan SBIN-EQ, got %v", err)
	}
}

func TestInstrumentSymbolBySecurityIDByBroker_IsolationAndExpiry(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	pastExp := time.Now().UTC().AddDate(0, 0, -5)
	futureExp := time.Now().UTC().AddDate(0, 0, 10)

	seed := []domain.Instrument{
		{
			InstrumentToken: 1100000147951,
			Broker:          "dhan",
			Exchange:        "NFO",
			Tradingsymbol:   "TMPV-Dec2026-270-CE",
			LotSize:         1600,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "147951",
			ExchangeSegment: "NSE_FNO",
			Expiry:          &futureExp,
		},
		{
			InstrumentToken: 1200000000999,
			Broker:          "dhan",
			Exchange:        "MCX",
			Tradingsymbol:   "GOLDM-FUT-DHAN",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("1.00"),
			SecurityID:      "999",
			ExchangeSegment: "MCX_COMM",
			Expiry:          &futureExp,
		},
		{
			InstrumentToken: 2200000000999,
			Broker:          "kotakneo",
			Exchange:        "MCX",
			Tradingsymbol:   "GOLDM-FUT-KOTAK",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("1.00"),
			SecurityID:      "999",
			ExchangeSegment: "MCX_COMM",
			Expiry:          &futureExp,
		},
		{
			InstrumentToken: 1100000055555,
			Broker:          "dhan",
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY-OLD-EXP",
			LotSize:         50,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "55555",
			ExchangeSegment: "NSE_FNO",
			Expiry:          &pastExp,
		},
		{
			InstrumentToken: 1100000055556,
			Broker:          "dhan",
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY-ACTIVE-EXP",
			LotSize:         75,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "55555",
			ExchangeSegment: "NSE_FNO",
			Expiry:          &futureExp,
		},
		{
			InstrumentToken: 1000000011536,
			Broker:          "dhan",
			Exchange:        "NSE",
			Tradingsymbol:   "TCS",
			LotSize:         1,
			TickSize:        decimal.RequireFromString("0.05"),
			SecurityID:      "11536",
			ExchangeSegment: "NSE_EQ",
		},
	}
	if err := s.BatchInsertInstruments(ctx, seed); err != nil {
		t.Fatalf("BatchInsertInstruments: %v", err)
	}

	// Positive: Dhan F&O exact + case-insensitive segment
	ex, sym, lot, tick, err := s.InstrumentSymbolBySecurityIDByBroker(ctx, "dhan", "nse_fno", "147951")
	if err != nil || ex != "NFO" || sym != "TMPV-Dec2026-270-CE" || lot != 1600 || !tick.Equal(decimal.RequireFromString("0.05")) {
		t.Errorf("dhan 147951 = (%q,%q,%d,%s,%v), want (NFO,TMPV-Dec2026-270-CE,1600,0.05,nil)", ex, sym, lot, tick, err)
	}

	// Positive: Broker isolation on shared MCX_COMM segment & security_id
	ex, sym, _, _, err = s.InstrumentSymbolBySecurityIDByBroker(ctx, "dhan", "MCX_COMM", "999")
	if err != nil || ex != "MCX" || sym != "GOLDM-FUT-DHAN" {
		t.Errorf("dhan MCX_COMM:999 = (%q,%q,%v), want (MCX,GOLDM-FUT-DHAN,nil)", ex, sym, err)
	}
	ex, sym, _, _, err = s.InstrumentSymbolBySecurityIDByBroker(ctx, "kotak", "MCX_COMM", "999")
	if err != nil || ex != "MCX" || sym != "GOLDM-FUT-KOTAK" {
		t.Errorf("kotak MCX_COMM:999 = (%q,%q,%v), want (MCX,GOLDM-FUT-KOTAK,nil)", ex, sym, err)
	}

	// Edge: Prefers active non-expired contract when security_id collides across expiries
	_, sym, lot, _, err = s.InstrumentSymbolBySecurityIDByBroker(ctx, "dhan", "NSE_FNO", "55555")
	if err != nil || sym != "NIFTY-ACTIVE-EXP" || lot != 75 {
		t.Errorf("expected active expiry row (NIFTY-ACTIVE-EXP,75), got (%q,%d,%v)", sym, lot, err)
	}

	// Edge: NULL expiry (equity) resolves cleanly
	ex, sym, lot, _, err = s.InstrumentSymbolBySecurityIDByBroker(ctx, "dhan", "NSE_EQ", "11536")
	if err != nil || ex != "NSE" || sym != "TCS" || lot != 1 {
		t.Errorf("dhan NSE_EQ:11536 = (%q,%q,%d,%v), want (NSE,TCS,1,nil)", ex, sym, lot, err)
	}

	// Negative: Unknown security_id, wrong broker, empty inputs
	if _, _, _, _, err := s.InstrumentSymbolBySecurityIDByBroker(ctx, "dhan", "NSE_FNO", "999999"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("expected ErrNotFound for unknown security_id, got %v", err)
	}
	if _, _, _, _, err := s.InstrumentSymbolBySecurityIDByBroker(ctx, "angelone", "NSE_FNO", "147951"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("expected ErrNotFound for wrong broker, got %v", err)
	}
	if _, _, _, _, err := s.InstrumentSymbolBySecurityIDByBroker(ctx, "dhan", "", "147951"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("expected ErrNotFound for empty segment, got %v", err)
	}
}

func TestFollowerAccountByOrderOrTag(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()

	masterID := seedAccount(t, s, "master")
	followerID := seedAccount(t, s, "follower")
	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID: masterID, BrokerOrderID: "M-ORD-FO-1", Exchange: "NSE", Tradingsymbol: "SBIN-EQ",
		InstrumentToken: 1, TransactionType: "BUY", Product: "CNC", OrderType: "MARKET",
		FilledQuantity: 10, AveragePrice: decimal.NewFromInt(500), Status: "COMPLETE",
		OrderTimestamp: time.Now(), RawPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	tag := domain.IdempotencyTag(fillID, followerID)
	orderID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID:   fillID,
		FollowerID:     followerID,
		IdempotencyTag: tag,
		IntendedQty:    10,
		LotSize:        1,
		SizingReason:   domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}

	// Positive: Match by idempotency_tag before broker_order_id is written
	gotID, err := s.FollowerAccountByOrderOrTag(ctx, "", tag)
	if err != nil || gotID != followerID {
		t.Fatalf("match by tag = (%v, %v), want (%v, nil)", gotID, err, followerID)
	}

	// Record broker_order_id and verify match by broker_order_id alone
	if err := s.UpdateFollowerOrderPlaced(ctx, orderID, "AO-BRK-777", 10); err != nil {
		t.Fatalf("UpdateFollowerOrderPlaced: %v", err)
	}
	gotID, err = s.FollowerAccountByOrderOrTag(ctx, "AO-BRK-777", "")
	if err != nil || gotID != followerID {
		t.Fatalf("match by broker_order_id = (%v, %v), want (%v, nil)", gotID, err, followerID)
	}

	// Negative: unknown and empty inputs return domain.ErrNotFound
	if _, err := s.FollowerAccountByOrderOrTag(ctx, "UNKNOWN-ORD", "UNKNOWN-TAG"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown = %v, want ErrNotFound", err)
	}
	if _, err := s.FollowerAccountByOrderOrTag(ctx, "", ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("empty = %v, want ErrNotFound", err)
	}

	// Verify 0002_follower_orders_broker_order_id_idx.sql was applied by Migrate
	var idxCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE tablename = 'follower_orders' AND indexname = 'follower_orders_broker_order_id_idx'`).Scan(&idxCount); err != nil {
		t.Fatalf("query pg_indexes: %v", err)
	}
	if idxCount != 1 {
		t.Errorf("follower_orders_broker_order_id_idx count = %d, want 1", idxCount)
	}
}

func TestSingleActiveMasterByBroker(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// 0 masters -> ErrNotFound
	if _, err := s.SingleActiveMasterByBroker(ctx, "angelone"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("0 masters = %v, want ErrNotFound", err)
	}

	// Seed a kite master (must not affect angelone)
	_ = seedAccount(t, s, "master")
	if _, err := s.SingleActiveMasterByBroker(ctx, "angelone"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other broker master = %v, want ErrNotFound", err)
	}

	// 1 active angelone master -> returns its ID
	aoMaster1 := uuid.New()
	if err := s.CreateAccount(ctx, aoMaster1, "AO Master 1", "master", "angelone", "M-AO-1", "k1", "s1", ""); err != nil {
		t.Fatalf("CreateAccount aoMaster1: %v", err)
	}
	got, err := s.SingleActiveMasterByBroker(ctx, "angelone")
	if err != nil || got != aoMaster1 {
		t.Fatalf("1 master = (%v, %v), want (%v, nil)", got, err, aoMaster1)
	}

	// 2 active angelone masters -> ambiguous -> ErrNotFound
	aoMaster2 := uuid.New()
	if err := s.CreateAccount(ctx, aoMaster2, "AO Master 2", "master", "angelone", "M-AO-2", "k2", "s2", ""); err != nil {
		t.Fatalf("CreateAccount aoMaster2: %v", err)
	}
	if _, err := s.SingleActiveMasterByBroker(ctx, "angelone"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("2 masters = %v, want ErrNotFound", err)
	}
}

func TestDeleteUser_FullCleanupAndAuditPreservation(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()

	// Seed two users: target user to delete and an unrelated user that must stay untouched.
	targetUserID := uuid.New()
	if err := s.CreateUser(ctx, targetUserID, "deluser@example.com", "deluser", "Delete User", "hash1", domain.RoleUser); err != nil {
		t.Fatalf("CreateUser target: %v", err)
	}
	otherUserID := uuid.New()
	if err := s.CreateUser(ctx, otherUserID, "keepuser@example.com", "keepuser", "Keep User", "hash2", domain.RoleUser); err != nil {
		t.Fatalf("CreateUser other: %v", err)
	}

	// Seed proxy IPs (shared inventory that must NOT be deleted).
	now := time.Now().UTC()
	for _, ip := range []string{"10.10.0.1", "10.10.0.2", "10.10.0.3"} {
		if err := s.UpsertProxyIP(ctx, domain.ProxyIP{
			IPAddress:  ip,
			IPType:     "ipv4",
			Host:       "proxy.local",
			Port:       443,
			Username:   "u",
			Password:   "p",
			ValidFrom:  now.Add(-time.Hour),
			ValidUntil: now.Add(24 * time.Hour),
			Plan:       "QUARTERLY",
		}); err != nil {
			t.Fatalf("UpsertProxyIP %s: %v", ip, err)
		}
	}

	// Seed sessions for both users.
	if err := s.CreateSession(ctx, "tok-target-1", targetUserID, "1.1.1.1", "ua", now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession target: %v", err)
	}
	if err := s.CreateSession(ctx, "tok-other-1", otherUserID, "2.2.2.2", "ua", now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}

	// Create accounts for targetUser:
	// 1) masterAcc (with master_fills + order_events + group + proxy IP)
	// 2) followerWithOrders (with follower_orders + follow_link + positions/holdings/margins + proxy IP)
	// 3) followerNoHistory (no order history -> should be hard-deleted)
	targetCtx := domain.ContextWithUser(ctx, &domain.User{ID: targetUserID, Role: domain.RoleUser, Active: true})
	masterAccID, err := s.CreateAccountWithCredentials(targetCtx, uuid.New(), "Target Master", "master", "zerodha", "TM001", "k-m", "s-m", "10.10.0.1", "encp", "enct")
	if err != nil {
		t.Fatalf("CreateAccount master: %v", err)
	}
	followerHistID, err := s.CreateAccountWithCredentials(targetCtx, uuid.New(), "Target Follower Hist", "follower", "zerodha", "TF001", "k-f1", "s-f1", "10.10.0.2", "encp", "enct")
	if err != nil {
		t.Fatalf("CreateAccount followerHist: %v", err)
	}
	followerCleanID, err := s.CreateAccountWithCredentials(targetCtx, uuid.New(), "Target Follower Clean", "follower", "zerodha", "TF002", "k-f2", "s-f2", "", "encp", "enct")
	if err != nil {
		t.Fatalf("CreateAccount followerClean: %v", err)
	}

	// Unrelated user's account with proxy IP.
	otherCtx := domain.ContextWithUser(ctx, &domain.User{ID: otherUserID, Role: domain.RoleUser, Active: true})
	otherAccID, err := s.CreateAccountWithCredentials(otherCtx, uuid.New(), "Other Master", "master", "zerodha", "OM001", "k-o", "s-o", "10.10.0.3", "encp", "enct")
	if err != nil {
		t.Fatalf("CreateAccount other: %v", err)
	}

	// Group and follow links for targetUser.
	grpID := uuid.New()
	if err := s.CreateGroup(targetCtx, grpID, "Target Group", masterAccID); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if err := s.CreateFollowLink(targetCtx, domain.FollowLink{
		MasterID:       masterAccID,
		FollowerID:     followerHistID,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink hist: %v", err)
	}
	if err := s.CreateFollowLink(targetCtx, domain.FollowLink{
		MasterID:       masterAccID,
		FollowerID:     followerCleanID,
		CloneFactor:    decimal.NewFromInt(1),
		MaxQtyPerOrder: 10,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("CreateFollowLink clean: %v", err)
	}

	// Portfolio caches for followerHistID.
	for _, stmt := range []string{
		`INSERT INTO account_positions (account_id, product, instrument, quantity) VALUES ($1, 'MIS', 'NSE:INFY', 10)`,
		`INSERT INTO account_holdings (account_id, instrument, sellable_quantity) VALUES ($1, 'NSE:TCS', 5)`,
		`INSERT INTO account_margins (account_id, net_qty) VALUES ($1, 10)`,
	} {
		if _, err := pool.Exec(ctx, stmt, followerHistID); err != nil {
			t.Fatalf("seed portfolio cache: %v", err)
		}
	}

	// Order history & audit trail for masterAccID and followerHistID.
	fillID, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID:        masterAccID,
		BrokerOrderID:   "BO-M-1",
		Exchange:        "NSE",
		Tradingsymbol:   "INFY",
		InstrumentToken: 123,
		TransactionType: "BUY",
		Product:         "MIS",
		OrderType:       "MARKET",
		FilledQuantity:  10,
		AveragePrice:    decimal.NewFromInt(1500),
		Status:          "COMPLETE",
		OrderTimestamp:  now,
		RawPayload:      []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}
	foID, err := s.InsertFollowerOrder(ctx, domain.FollowerOrder{
		MasterFillID:   fillID,
		FollowerID:     followerHistID,
		IdempotencyTag: "tag-del-user-1",
		IntendedQty:    10,
		LotSize:        1,
		SizingReason:   domain.ReasonOK,
	})
	if err != nil {
		t.Fatalf("InsertFollowerOrder: %v", err)
	}
	if err := s.AppendOrderEvent(ctx, domain.OrderEvent{
		FollowerOrderID: &foID,
		MasterFillID:    &fillID,
		AccountID:       followerHistID,
		EventType:       "placed",
		Payload:         []byte(`{}`),
	}); err != nil {
		t.Fatalf("AppendOrderEvent: %v", err)
	}

	// Act: delete target user.
	deletedAccIDs, err := s.DeleteUser(ctx, targetUserID)
	if err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if len(deletedAccIDs) != 3 {
		t.Fatalf("deletedAccIDs = %v (len %d), want 3", deletedAccIDs, len(deletedAccIDs))
	}

	// 1. User & sessions deleted.
	if _, err := s.GetUserByID(ctx, targetUserID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetUserByID after delete = %v, want ErrNotFound", err)
	}
	sessList, err := s.ListUserSessions(ctx, targetUserID)
	if err != nil || len(sessList) != 0 {
		t.Errorf("ListUserSessions after delete = (%d, %v), want (0, nil)", len(sessList), err)
	}

	// 2. Groups & follow_links deleted.
	var groupCount, linkCount int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM groups WHERE id = $1", grpID).Scan(&groupCount)
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM follow_links WHERE group_id = $1 OR follower_id = ANY($2)", grpID, []uuid.UUID{followerHistID, followerCleanID}).Scan(&linkCount)
	if groupCount != 0 || linkCount != 0 {
		t.Errorf("groupCount=%d, linkCount=%d, want 0, 0", groupCount, linkCount)
	}

	// 3. Portfolio caches deleted.
	var posCount, holdCount, margCount int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM account_positions WHERE account_id = $1", followerHistID).Scan(&posCount)
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM account_holdings WHERE account_id = $1", followerHistID).Scan(&holdCount)
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM account_margins WHERE account_id = $1", followerHistID).Scan(&margCount)
	if posCount != 0 || holdCount != 0 || margCount != 0 {
		t.Errorf("portfolio caches remain: pos=%d hold=%d marg=%d", posCount, holdCount, margCount)
	}

	// 4. History-free account hard-deleted.
	var cleanCount int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM accounts WHERE id = $1", followerCleanID).Scan(&cleanCount)
	if cleanCount != 0 {
		t.Errorf("history-free account count = %d, want 0 (hard-deleted)", cleanCount)
	}

	// 5. History-bearing accounts soft-deleted, detached (user_id IS NULL), IP released, credentials scrubbed.
	for _, accID := range []uuid.UUID{masterAccID, followerHistID} {
		var (
			uidNull    *uuid.UUID
			deletedAt  *time.Time
			ipAddr     string
			active     bool
			apiKey     string
			apiSecret  string
			encPass    string
			encTOTP    string
			accessTok  string
			authStatus string
		)
		err := pool.QueryRow(ctx, `
			SELECT user_id, deleted_at, ip_address, active, api_key, api_secret, encrypted_password, encrypted_totp_secret, access_token, auth_status
			FROM accounts WHERE id = $1`, accID).
			Scan(&uidNull, &deletedAt, &ipAddr, &active, &apiKey, &apiSecret, &encPass, &encTOTP, &accessTok, &authStatus)
		if err != nil {
			t.Fatalf("query soft-deleted account %s: %v", accID, err)
		}
		if uidNull != nil {
			t.Errorf("account %s user_id = %v, want nil", accID, *uidNull)
		}
		if deletedAt == nil {
			t.Errorf("account %s deleted_at is nil, want non-nil", accID)
		}
		if ipAddr != "" || active || apiKey != "" || apiSecret != "" || encPass != "" || encTOTP != "" || accessTok != "" || authStatus != "unauthenticated" {
			t.Errorf("account %s credentials/state not scrubbed: ip=%q active=%v key=%q auth=%q", accID, ipAddr, active, apiKey, authStatus)
		}
	}

	// 6. Proxy IPs preserved and released back to pool.
	var proxyCount int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM proxy_ips WHERE ip_address IN ('10.10.0.1', '10.10.0.2', '10.10.0.3')").Scan(&proxyCount)
	if proxyCount != 3 {
		t.Errorf("proxyCount = %d, want 3 (preserved)", proxyCount)
	}

	// 7. Order history & audit trail preserved.
	var mfCount, foCount, oeCount int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM master_fills WHERE id = $1", fillID).Scan(&mfCount)
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM follower_orders WHERE id = $1", foID).Scan(&foCount)
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM order_events WHERE follower_order_id = $1", foID).Scan(&oeCount)
	if mfCount != 1 || foCount != 1 || oeCount != 1 {
		t.Errorf("audit trail lost: mf=%d fo=%d oe=%d", mfCount, foCount, oeCount)
	}

	// 8. Unrelated user & account untouched.
	if _, err := s.GetUserByID(ctx, otherUserID); err != nil {
		t.Errorf("other user affected: %v", err)
	}
	otherAccs, err := s.AccountsByUserID(ctx, otherUserID)
	if err != nil || len(otherAccs) != 1 || otherAccs[0].ID != otherAccID || otherAccs[0].IPAddress != "10.10.0.3" {
		t.Errorf("other user's accounts affected: %+v, err=%v", otherAccs, err)
	}
}

func TestCreateAccountWithCredentials_ReactivatesDetachedAccount(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	u1 := uuid.New()
	u2 := uuid.New()
	if err := s.CreateUser(ctx, u1, "u1@example.com", "u1", "U1", "h1", domain.RoleUser); err != nil {
		t.Fatalf("CreateUser u1: %v", err)
	}
	if err := s.CreateUser(ctx, u2, "u2@example.com", "u2", "U2", "h2", domain.RoleUser); err != nil {
		t.Fatalf("CreateUser u2: %v", err)
	}

	ctx1 := domain.ContextWithUser(ctx, &domain.User{ID: u1, Role: domain.RoleUser, Active: true})
	accID, err := s.CreateAccountWithCredentials(ctx1, uuid.New(), "M1", "master", "zerodha", "SHARED01", "k1", "s1", "", "p1", "t1")
	if err != nil {
		t.Fatalf("CreateAccount u1: %v", err)
	}
	// Seed a master_fill so DeleteUser soft-deletes & detaches accID (user_id = NULL).
	if _, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID:        accID,
		BrokerOrderID:   "BO-SHARED-1",
		Exchange:        "NSE",
		Tradingsymbol:   "RELIANCE",
		InstrumentToken: 456,
		TransactionType: "BUY",
		Product:         "MIS",
		OrderType:       "MARKET",
		FilledQuantity:  1,
		AveragePrice:    decimal.NewFromInt(2500),
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now().UTC(),
		RawPayload:      []byte(`{}`),
	}); err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	if _, err := s.DeleteUser(ctx, u1); err != nil {
		t.Fatalf("DeleteUser u1: %v", err)
	}

	// New user u2 adds the same (zerodha, SHARED01) -> must reactivate and claim user_id = u2.
	ctx2 := domain.ContextWithUser(ctx, &domain.User{ID: u2, Role: domain.RoleUser, Active: true})
	restoredID, err := s.CreateAccountWithCredentials(ctx2, uuid.New(), "M1 Reborn", "master", "zerodha", "SHARED01", "k2", "s2", "", "p2", "t2")
	if err != nil {
		t.Fatalf("CreateAccount u2 reactivate: %v", err)
	}
	if restoredID != accID {
		t.Errorf("restoredID = %v, want %v", restoredID, accID)
	}

	u2Accs, err := s.AccountsByUserID(ctx, u2)
	if err != nil || len(u2Accs) != 1 || u2Accs[0].ID != accID {
		t.Fatalf("u2 AccountsByUserID = (%+v, %v), want 1 account %v", u2Accs, err, accID)
	}
}

func TestDeleteUser_NotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.DeleteUser(context.Background(), uuid.New())
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteUser unknown = %v, want ErrNotFound", err)
	}
}

func TestDeleteUser_NoAccountsOrGroups(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	u := uuid.New()
	if err := s.CreateUser(ctx, u, "empty@example.com", "emptyu", "Empty", "h", domain.RoleUser); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	accIDs, err := s.DeleteUser(ctx, u)
	if err != nil {
		t.Fatalf("DeleteUser empty user: %v", err)
	}
	if len(accIDs) != 0 {
		t.Errorf("accIDs = %v, want empty", accIDs)
	}
	if _, err := s.GetUserByID(ctx, u); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetUserByID after delete = %v, want ErrNotFound", err)
	}
}

func TestDeleteUser_AlreadySoftDeletedAccount(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	u := uuid.New()
	if err := s.CreateUser(ctx, u, "softdel@example.com", "softdel", "SoftDel", "h", domain.RoleUser); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	uCtx := domain.ContextWithUser(ctx, &domain.User{ID: u, Role: domain.RoleUser, Active: true})
	accID, err := s.CreateAccountWithCredentials(uCtx, uuid.New(), "M", "master", "zerodha", "SD001", "k", "s", "", "p", "t")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if _, err := s.InsertMasterFill(ctx, domain.MasterFill{
		MasterID:        accID,
		BrokerOrderID:   "BO-SD-1",
		Exchange:        "NSE",
		Tradingsymbol:   "TCS",
		InstrumentToken: 789,
		TransactionType: "BUY",
		Product:         "MIS",
		OrderType:       "MARKET",
		FilledQuantity:  1,
		AveragePrice:    decimal.NewFromInt(3500),
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now().UTC(),
		RawPayload:      []byte(`{}`),
	}); err != nil {
		t.Fatalf("InsertMasterFill: %v", err)
	}

	// User already soft-deleted their own account prior to admin deleting the user.
	if err := s.DeleteAccount(ctx, accID); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if _, err := s.DeleteUser(ctx, u); err != nil {
		t.Fatalf("DeleteUser with pre-soft-deleted account: %v", err)
	}
	if _, err := s.GetUserByID(ctx, u); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetUserByID after delete = %v, want ErrNotFound", err)
	}
}

func TestCreateUserWithConsents_PersistsUserAndConsent(t *testing.T) {
	s, _ := newTestStoreWithPool(t)
	ctx := context.Background()

	uID := uuid.New()
	consents := []domain.ConsentRecord{
		{
			ConsentType:     domain.ConsentTypeTermsAndRisk,
			DocumentVersion: domain.CurrentTermsAndRiskVersion,
			IPAddress:       "203.0.113.42",
			UserAgent:       "Mozilla/5.0 TestAgent",
			Source:          "web_signup",
		},
	}

	if err := s.CreateUserWithConsents(ctx, uID, "consent1@example.com", "consent1", "Consent One", "hash", "user", consents); err != nil {
		t.Fatalf("CreateUserWithConsents: %v", err)
	}

	hasCurrent, err := s.HasCurrentConsent(ctx, uID, domain.ConsentTypeTermsAndRisk, domain.CurrentTermsAndRiskVersion)
	if err != nil {
		t.Fatalf("HasCurrentConsent: %v", err)
	}
	if !hasCurrent {
		t.Fatal("HasCurrentConsent = false, want true")
	}

	hasNewer, err := s.HasCurrentConsent(ctx, uID, domain.ConsentTypeTermsAndRisk, "2099-01-01.v2")
	if err != nil {
		t.Fatalf("HasCurrentConsent(newer): %v", err)
	}
	if hasNewer {
		t.Fatal("HasCurrentConsent(newer) = true, want false")
	}

	list, err := s.ListUserConsents(ctx, uID)
	if err != nil {
		t.Fatalf("ListUserConsents: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("len(ListUserConsents) = %d, want 1", len(list))
	}
	c := list[0]
	if c.UserID == nil || *c.UserID != uID {
		t.Errorf("UserID = %v, want %v", c.UserID, uID)
	}
	if c.SubjectUserID != uID {
		t.Errorf("SubjectUserID = %v, want %v", c.SubjectUserID, uID)
	}
	if c.EmailSnapshot != "consent1@example.com" {
		t.Errorf("EmailSnapshot = %q, want consent1@example.com", c.EmailSnapshot)
	}
	if c.IPAddress != "203.0.113.42" || c.UserAgent != "Mozilla/5.0 TestAgent" || c.Source != "web_signup" {
		t.Errorf("metadata mismatch: %+v", c)
	}
}

func TestCreateUserWithConsents_DuplicateRollsBackConsent(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()

	u1 := uuid.New()
	if err := s.CreateUser(ctx, u1, "dupconsent@example.com", "dupuser1", "Dup", "hash", "user"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	u2 := uuid.New()
	consents := []domain.ConsentRecord{
		{
			ConsentType:     domain.ConsentTypeTermsAndRisk,
			DocumentVersion: domain.CurrentTermsAndRiskVersion,
			IPAddress:       "203.0.113.99",
			UserAgent:       "TestAgent",
			Source:          "web_signup",
		},
	}
	err := s.CreateUserWithConsents(ctx, u2, "dupconsent@example.com", "dupuser2", "Dup2", "hash", "user", consents)
	if !errors.Is(err, domain.ErrDuplicate) {
		t.Fatalf("CreateUserWithConsents duplicate err = %v, want ErrDuplicate", err)
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_consents WHERE subject_user_id = $1`, u2).Scan(&count); err != nil {
		t.Fatalf("count user_consents: %v", err)
	}
	if count != 0 {
		t.Errorf("orphaned user_consents count = %d, want 0", count)
	}
}

func TestDeleteUser_PreservesConsentAuditWithNullUserID(t *testing.T) {
	s, pool := newTestStoreWithPool(t)
	ctx := context.Background()

	uID := uuid.New()
	consents := []domain.ConsentRecord{
		{
			ConsentType:     domain.ConsentTypeTermsAndRisk,
			DocumentVersion: domain.CurrentTermsAndRiskVersion,
			IPAddress:       "198.51.100.10",
			UserAgent:       "Safari/17",
			Source:          "web_signup",
		},
	}
	if err := s.CreateUserWithConsents(ctx, uID, "keepaudit@example.com", "keepaudit", "Keep Audit", "hash", "user", consents); err != nil {
		t.Fatalf("CreateUserWithConsents: %v", err)
	}

	if _, err := s.DeleteUser(ctx, uID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	var (
		gotUserID   *uuid.UUID
		gotSubject  uuid.UUID
		gotEmail    string
		gotVersion  string
	)
	if err := pool.QueryRow(ctx, `
		SELECT user_id, subject_user_id, email_snapshot, document_version
		FROM user_consents
		WHERE subject_user_id = $1
	`, uID).Scan(&gotUserID, &gotSubject, &gotEmail, &gotVersion); err != nil {
		t.Fatalf("query preserved user_consents: %v", err)
	}
	if gotUserID != nil {
		t.Errorf("user_id = %v, want nil after DeleteUser", gotUserID)
	}
	if gotSubject != uID || gotEmail != "keepaudit@example.com" || gotVersion != domain.CurrentTermsAndRiskVersion {
		t.Errorf("preserved fields mismatch: subject=%v email=%q version=%q", gotSubject, gotEmail, gotVersion)
	}
}

func TestRecordUserConsents_AppendsHistory(t *testing.T) {
	s, _ := newTestStoreWithPool(t)
	ctx := context.Background()

	uID := uuid.New()
	if err := s.CreateUser(ctx, uID, "append@example.com", "appendu", "Append", "hash", "user"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	if err := s.RecordUserConsents(ctx, uID, "append@example.com", []domain.ConsentRecord{
		{
			ConsentType:     domain.ConsentTypeTermsAndRisk,
			DocumentVersion: "2026-01-01.v0",
			IPAddress:       "192.0.2.1",
			UserAgent:       "UA-1",
			Source:          "login_gate",
		},
	}); err != nil {
		t.Fatalf("RecordUserConsents v0: %v", err)
	}

	if err := s.RecordUserConsents(ctx, uID, "append@example.com", []domain.ConsentRecord{
		{
			ConsentType:     domain.ConsentTypeTermsAndRisk,
			DocumentVersion: domain.CurrentTermsAndRiskVersion,
			IPAddress:       "192.0.2.2",
			UserAgent:       "UA-2",
			Source:          "login_gate",
		},
	}); err != nil {
		t.Fatalf("RecordUserConsents v1: %v", err)
	}

	list, err := s.ListUserConsents(ctx, uID)
	if err != nil {
		t.Fatalf("ListUserConsents: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("len(ListUserConsents) = %d, want 2", len(list))
	}
}



