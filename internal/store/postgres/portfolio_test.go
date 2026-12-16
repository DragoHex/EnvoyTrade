//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"envoytrade/internal/domain"
	"envoytrade/internal/store/postgres"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

func TestStore_SyncPositionsAndHoldings(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	accID := uuid.New()
	err := store.CreateAccount(ctx, accID, "Test Sync Acc", "follower", "kite", "SYNC123", "test_api_key", "secret", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	positions := []postgres.PositionSyncParam{
		{
			Product:      "NRML",
			Instrument:   "NIFTY26SEP24000CE",
			Quantity:     50,
			BuyPrice:     decimal.NewFromFloat(150.0),
			SellPrice:    decimal.Zero,
			BuyQuantity:  50,
			SellQuantity: 0,
			Ltp:          decimal.NewFromFloat(165.5),
			Mtm:          decimal.NewFromFloat(775.0),
			Pnl:          decimal.NewFromFloat(775.0),
			Action:       "exit",
		},
	}
	if err := store.SyncAccountPositions(ctx, accID, positions); err != nil {
		t.Fatalf("SyncAccountPositions: %v", err)
	}

	holdings := []postgres.HoldingSyncParam{
		{
			Instrument:       "INFY",
			SellableQuantity: 100,
			BuyAveragePrice:  decimal.NewFromFloat(1400.0),
			Ltp:              decimal.NewFromFloat(1450.0),
			Pnl:              decimal.NewFromFloat(5000.0),
			Action:           "exit",
		},
	}
	if err := store.SyncAccountHoldings(ctx, accID, holdings); err != nil {
		t.Fatalf("SyncAccountHoldings: %v", err)
	}

	margin := postgres.MarginSyncParam{
		NetQty:       50,
		TotalMtm:     decimal.NewFromFloat(775.0),
		RealizedPnl:  decimal.Zero,
		AccountValue: decimal.NewFromFloat(100775.0),
		Status:       "online",
	}
	if err := store.SyncAccountMargins(ctx, accID, margin); err != nil {
		t.Fatalf("SyncAccountMargins: %v", err)
	}

	detail, err := store.AccountOrders(ctx, accID, "open_positions", 1, 10)
	if err != nil {
		t.Fatalf("AccountOrders(open_positions): %v", err)
	}
	if len(detail.OpenPositions) != 1 {
		t.Fatalf("OpenPositions len = %d, want 1", len(detail.OpenPositions))
	}
	if detail.OpenPositions[0].Instrument != "NIFTY26SEP24000CE" {
		t.Errorf("Instrument = %s, want NIFTY26SEP24000CE", detail.OpenPositions[0].Instrument)
	}
	if detail.Summary.NetQty != 50 {
		t.Errorf("Summary.NetQty = %d, want 50", detail.Summary.NetQty)
	}

	holdingsDetail, err := store.AccountOrders(ctx, accID, "holdings", 1, 10)
	if err != nil {
		t.Fatalf("AccountOrders(holdings): %v", err)
	}
	if len(holdingsDetail.Holdings) != 1 {
		t.Fatalf("Holdings len = %d, want 1", len(holdingsDetail.Holdings))
	}
	if holdingsDetail.Holdings[0].Instrument != "INFY" {
		t.Errorf("Instrument = %s, want INFY", holdingsDetail.Holdings[0].Instrument)
	}
}

func TestStore_SyncPositions_OvernightPositionsWithPnL(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	accID := uuid.New()
	err := store.CreateAccount(ctx, accID, "Test Overnight Acc", "master", "kite", "MASTER_CRUDE", "test_key", "secret", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Carry-forward overnight position (e.g. CRUDEOIL short CE)
	positions := []postgres.PositionSyncParam{
		{
			Product:      "NRML",
			Instrument:   "CRUDEOIL26OCT10200CE",
			Quantity:     -2,
			BuyPrice:     decimal.Zero,
			SellPrice:    decimal.NewFromFloat(72.65),
			BuyQuantity:  0,
			SellQuantity: 2,
			Ltp:          decimal.NewFromFloat(20.40),
			Mtm:          decimal.NewFromFloat(10450.0), // Computed from PnL
			Pnl:          decimal.NewFromFloat(10450.0),
			Action:       "exit",
		},
	}
	if err := store.SyncAccountPositions(ctx, accID, positions); err != nil {
		t.Fatalf("SyncAccountPositions: %v", err)
	}

	cashVal := decimal.NewFromFloat(50000.0)
	marginVal := decimal.NewFromFloat(250000.0)
	margin := postgres.MarginSyncParam{
		NetQty:          -2,
		TotalMtm:        decimal.NewFromFloat(10450.0),
		RealizedPnl:     decimal.Zero,
		AccountValue:    decimal.NewFromFloat(500000.0),
		AvailableCash:   &cashVal,
		AvailableMargin: &marginVal,
		Status:          "online",
		ProductMtm: map[string]decimal.Decimal{
			"NRML": decimal.NewFromFloat(10450.0),
		},
		MarginBreakdown: &domain.MarginBreakdown{
			Net:         marginVal,
			Cash:        cashVal,
			OpeningCash: cashVal,
			Collateral:  decimal.NewFromFloat(200000.0),
			Utilised:    decimal.Zero,
		},
	}
	if err := store.SyncAccountMargins(ctx, accID, margin); err != nil {
		t.Fatalf("SyncAccountMargins: %v", err)
	}

	detail, err := store.AccountOrders(ctx, accID, "open_positions", 1, 10)
	if err != nil {
		t.Fatalf("AccountOrders(open_positions): %v", err)
	}
	if len(detail.OpenPositions) != 1 {
		t.Fatalf("OpenPositions len = %d, want 1", len(detail.OpenPositions))
	}
	pos := detail.OpenPositions[0]
	if pos.Instrument != "CRUDEOIL26OCT10200CE" {
		t.Errorf("Instrument = %s, want CRUDEOIL26OCT10200CE", pos.Instrument)
	}
	if pos.Qty != -2 {
		t.Errorf("Qty = %d, want -2", pos.Qty)
	}
	expectedPnl := decimal.NewFromFloat(10450.0)
	if !pos.Mtm.Equal(expectedPnl) {
		t.Errorf("pos.Mtm = %s, want %s", pos.Mtm, expectedPnl)
	}
	if !pos.Pnl.Equal(expectedPnl) {
		t.Errorf("pos.Pnl = %s, want %s", pos.Pnl, expectedPnl)
	}
	if !detail.Summary.TotalMtm.Equal(expectedPnl) {
		t.Errorf("detail.Summary.TotalMtm = %s, want %s", detail.Summary.TotalMtm, expectedPnl)
	}
	if detail.Summary.MarginBreakdown == nil {
		t.Fatalf("detail.Summary.MarginBreakdown is nil, want populated breakdown")
	}
	if !detail.Summary.MarginBreakdown.Net.Equal(marginVal) {
		t.Errorf("MarginBreakdown.Net = %s, want %s", detail.Summary.MarginBreakdown.Net, marginVal)
	}
	if !detail.Summary.MarginBreakdown.Cash.Equal(cashVal) {
		t.Errorf("MarginBreakdown.Cash = %s, want %s", detail.Summary.MarginBreakdown.Cash, cashVal)
	}
}

func TestStore_AccountOrders_SummaryStatusDerivedFromAccounts(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	accID := uuid.New()
	err := store.CreateAccount(ctx, accID, "Test Status Acc", "follower", "dhan", "DHAN123", "key", "secret", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	margin := domain.MarginSyncParam{
		NetQty:       10,
		TotalMtm:     decimal.Zero,
		RealizedPnl:  decimal.Zero,
		AccountValue: decimal.NewFromFloat(50000.0),
		Status:       "online",
	}
	if err := store.SyncAccountMargins(ctx, accID, margin); err != nil {
		t.Fatalf("SyncAccountMargins: %v", err)
	}

	// 1. Account in error status MUST return Summary.Status == "error", NOT stale "online"
	if err := store.SetAccountStatus(ctx, accID, domain.AccountStatusError); err != nil {
		t.Fatalf("SetAccountStatus(error): %v", err)
	}
	if err := store.SetAccountAccessToken(ctx, accID, "", nil, "error", "Token expired"); err != nil {
		t.Fatalf("SetAccountAccessToken(error): %v", err)
	}

	detail, err := store.AccountOrders(ctx, accID, "open_positions", 1, 10)
	if err != nil {
		t.Fatalf("AccountOrders: %v", err)
	}
	if detail.Summary.Status != "error" {
		t.Errorf("detail.Summary.Status = %q, want %q", detail.Summary.Status, "error")
	}

	// 2. Unauthenticated account MUST return Summary.Status == "offline"
	if err := store.SetAccountStatus(ctx, accID, domain.AccountStatusActive); err != nil {
		t.Fatalf("SetAccountStatus(active): %v", err)
	}
	if err := store.SetAccountAccessToken(ctx, accID, "", nil, "unauthenticated", ""); err != nil {
		t.Fatalf("SetAccountAccessToken(unauthenticated): %v", err)
	}

	detail, err = store.AccountOrders(ctx, accID, "open_positions", 1, 10)
	if err != nil {
		t.Fatalf("AccountOrders: %v", err)
	}
	if detail.Summary.Status != "offline" {
		t.Errorf("detail.Summary.Status = %q, want %q", detail.Summary.Status, "offline")
	}

	// 3. Active authenticated account MUST return Summary.Status == "online"
	future := time.Now().Add(24 * time.Hour)
	if err := store.SetAccountAccessToken(ctx, accID, "valid_token", &future, "authenticated", ""); err != nil {
		t.Fatalf("SetAccountAccessToken(authenticated): %v", err)
	}

	detail, err = store.AccountOrders(ctx, accID, "open_positions", 1, 10)
	if err != nil {
		t.Fatalf("AccountOrders: %v", err)
	}
	if detail.Summary.Status != "online" {
		t.Errorf("detail.Summary.Status = %q, want %q", detail.Summary.Status, "online")
	}
}

func TestStore_SetAccountAccessToken_SynchronizesAccountStatus(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	accID := uuid.New()
	err := store.CreateAccount(ctx, accID, "Sync Account", "follower", "kotakneo", "KOTAK_SYNC_01", "key", "secret", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// 1. Put account into error status explicitly
	if err := store.SetAccountStatus(ctx, accID, domain.AccountStatusError); err != nil {
		t.Fatalf("SetAccountStatus(error): %v", err)
	}

	// Verify it is currently in error
	accs, err := store.Accounts(ctx, []uuid.UUID{accID})
	if err != nil || len(accs) == 0 {
		t.Fatalf("Accounts: %v", err)
	}
	if accs[0].Status != "error" {
		t.Fatalf("expected initial status error, got %s", accs[0].Status)
	}

	// 2. Calling SetAccountAccessToken with 'authenticated' MUST automatically restore accounts.status = 'active'
	future := time.Now().Add(24 * time.Hour)
	if err := store.SetAccountAccessToken(ctx, accID, "valid_token", &future, "authenticated", ""); err != nil {
		t.Fatalf("SetAccountAccessToken(authenticated): %v", err)
	}

	accs, err = store.Accounts(ctx, []uuid.UUID{accID})
	if err != nil || len(accs) == 0 {
		t.Fatalf("Accounts: %v", err)
	}
	if accs[0].Status != "ok" {
		t.Errorf("domain Account.Status = %q, want 'ok' upon SetAccountAccessToken(authenticated)", accs[0].Status)
	}

	// 3. Calling SetAccountAccessToken with 'error' MUST automatically update accounts.status = 'error'
	if err := store.SetAccountAccessToken(ctx, accID, "", nil, "error", "auth failed"); err != nil {
		t.Fatalf("SetAccountAccessToken(error): %v", err)
	}

	accs, err = store.Accounts(ctx, []uuid.UUID{accID})
	if err != nil || len(accs) == 0 {
		t.Fatalf("Accounts: %v", err)
	}
	if accs[0].Status != "error" {
		t.Errorf("domain Account.Status = %q, want 'error' upon SetAccountAccessToken(error)", accs[0].Status)
	}
}

func TestStore_SetAccountAuthStatusIfTokenMatch(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	accID := uuid.New()
	if err := store.CreateAccount(ctx, accID, "CAS Account", "follower", "dhan", "DHAN_CAS_01", "key", "secret", "127.0.0.1"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	exp := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	if err := store.SetAccountAccessToken(ctx, accID, "token_old", &exp, "authenticated", ""); err != nil {
		t.Fatalf("SetAccountAccessToken: %v", err)
	}

	// Positive: matching expectedToken updates auth_status/auth_error/status without touching access_token or token_expires_at.
	applied, err := store.SetAccountAuthStatusIfTokenMatch(ctx, accID, "token_old", "error", "Broker session expired or token invalid")
	if err != nil {
		t.Fatalf("SetAccountAuthStatusIfTokenMatch(positive): %v", err)
	}
	if !applied {
		t.Fatalf("expected applied=true on matching token, got false")
	}
	info, err := store.AccountAuthInfo(ctx, accID)
	if err != nil {
		t.Fatalf("AccountAuthInfo: %v", err)
	}
	if info.AccessToken != "token_old" {
		t.Errorf("AccessToken = %q, want 'token_old' (must not be overwritten)", info.AccessToken)
	}
	if info.TokenExpiresAt == nil {
		t.Errorf("TokenExpiresAt = nil, want preserved expiry")
	}
	if info.AuthStatus != "error" || info.AuthError != "Broker session expired or token invalid" {
		t.Errorf("got auth=(%q, %q), want ('error', 'Broker session expired or token invalid')", info.AuthStatus, info.AuthError)
	}

	// Negative: token rotated concurrently to token_new; stale CAS with token_old must NOT apply.
	newExp := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	if err := store.SetAccountAccessToken(ctx, accID, "token_new", &newExp, "authenticated", ""); err != nil {
		t.Fatalf("SetAccountAccessToken(token_new): %v", err)
	}
	applied, err = store.SetAccountAuthStatusIfTokenMatch(ctx, accID, "token_old", "error", "stale error")
	if err != nil {
		t.Fatalf("SetAccountAuthStatusIfTokenMatch(negative): %v", err)
	}
	if applied {
		t.Fatalf("expected applied=false when token already rotated, got true")
	}
	info, err = store.AccountAuthInfo(ctx, accID)
	if err != nil {
		t.Fatalf("AccountAuthInfo after stale CAS: %v", err)
	}
	if info.AccessToken != "token_new" || info.AuthStatus != "authenticated" || info.AuthError != "" {
		t.Errorf("stale CAS clobbered state: token=%q authStatus=%q authError=%q", info.AccessToken, info.AuthStatus, info.AuthError)
	}
	accs, err := store.Accounts(ctx, []uuid.UUID{accID})
	if err != nil || len(accs) == 0 {
		t.Fatalf("Accounts: %v", err)
	}
	if accs[0].Status != "ok" {
		t.Errorf("Account.Status = %q, want 'ok'", accs[0].Status)
	}

	// Edge: non-existent account ID returns (false, nil).
	applied, err = store.SetAccountAuthStatusIfTokenMatch(ctx, uuid.New(), "token_new", "error", "missing")
	if err != nil || applied {
		t.Errorf("missing account: got (%v, %v), want (false, nil)", applied, err)
	}
}

