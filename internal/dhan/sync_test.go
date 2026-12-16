package dhan_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"envoytrade/internal/dhan"
	"envoytrade/internal/domain"

	"github.com/DragoHex/godhan/models"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type fakeSyncStore struct {
	authInfo             domain.AccountAuthInfo
	authInfoErr          error
	syncedPos            []domain.PositionSyncParam
	syncedHold           []domain.HoldingSyncParam
	syncedMargin         domain.MarginSyncParam
	statusUpdated        string
	errorUpdated         string
	expiresAtUpdated     *time.Time
	accountStatusUpdated domain.AccountStatus
}

func (s *fakeSyncStore) AccountAuthInfo(ctx context.Context, id uuid.UUID) (domain.AccountAuthInfo, error) {
	if s.authInfoErr != nil {
		return domain.AccountAuthInfo{}, s.authInfoErr
	}
	return s.authInfo, nil
}

func (s *fakeSyncStore) SetAccountAccessToken(ctx context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error {
	s.authInfo.AccessToken = token
	s.authInfo.TokenExpiresAt = expiresAt
	s.authInfo.AuthStatus = authStatus
	s.authInfo.AuthError = authError
	s.statusUpdated = authStatus
	s.errorUpdated = authError
	s.expiresAtUpdated = expiresAt
	return nil
}

func (s *fakeSyncStore) SetAccountAuthStatusIfTokenMatch(ctx context.Context, id uuid.UUID, expectedToken, authStatus, authError string) (bool, error) {
	if s.authInfo.AccessToken != expectedToken {
		return false, nil
	}
	s.authInfo.AuthStatus = authStatus
	s.authInfo.AuthError = authError
	s.statusUpdated = authStatus
	s.errorUpdated = authError
	s.expiresAtUpdated = s.authInfo.TokenExpiresAt
	if authStatus == "authenticated" {
		s.accountStatusUpdated = domain.AccountStatusActive
	} else if authStatus == "error" {
		s.accountStatusUpdated = domain.AccountStatusError
	}
	return true, nil
}

func (s *fakeSyncStore) SetAccountStatus(ctx context.Context, id uuid.UUID, status domain.AccountStatus) error {
	s.accountStatusUpdated = status
	return nil
}

func (s *fakeSyncStore) SyncAccountHoldings(ctx context.Context, accountID uuid.UUID, holdings []domain.HoldingSyncParam) error {
	s.syncedHold = holdings
	return nil
}

func (s *fakeSyncStore) SyncAccountPositions(ctx context.Context, accountID uuid.UUID, positions []domain.PositionSyncParam) error {
	s.syncedPos = positions
	return nil
}

func (s *fakeSyncStore) SyncAccountMargins(ctx context.Context, accountID uuid.UUID, m domain.MarginSyncParam) error {
	s.syncedMargin = m
	return nil
}

func (s *fakeSyncStore) ProxyIPByAddress(ctx context.Context, ipAddress string) (domain.ProxyIP, error) {
	return domain.ProxyIP{}, domain.ErrNotFound
}

type fakeDhanSyncAPI struct {
	positions []models.Position
	holdings  []models.Holding
	funds     models.FundLimitResponse
	err       error
}

func (f *fakeDhanSyncAPI) GetPositions(ctx context.Context) ([]models.Position, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.positions, nil
}

func (f *fakeDhanSyncAPI) GetHoldings(ctx context.Context) ([]models.Holding, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.holdings, nil
}

func (f *fakeDhanSyncAPI) GetFundLimits(ctx context.Context) (*models.FundLimitResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &f.funds, nil
}

func TestPortfolioSyncer_SyncAccountPortfolio_Positive(t *testing.T) {
	accountID := uuid.New()
	store := &fakeSyncStore{
		authInfo: domain.AccountAuthInfo{
			ID:              accountID,
			Broker:          "dhan",
			BrokerAccountID: "1000000001",
			AccessToken:     "valid-jwt-token",
			AuthStatus:      "unauthenticated",
		},
	}

	api := &fakeDhanSyncAPI{
		positions: []models.Position{
			{
				TradingSymbol:    "TATASTEEL",
				ProductType:      "INTRADAY",
				NetQty:           50,
				BuyAvg:           decimal.NewFromFloat(120.0),
				RealizedProfit:   decimal.NewFromFloat(100.0),
				UnrealizedProfit: decimal.NewFromFloat(50.0),
			},
		},
		holdings: []models.Holding{
			{
				TradingSymbol: "RELIANCE",
				AvailableQty:  10,
				AvgCostPrice:  decimal.NewFromFloat(2800.0),
			},
		},
		funds: models.FundLimitResponse{
			AvailableBalance: decimal.NewFromFloat(50000.0),
			CollateralAmount: decimal.NewFromFloat(25000.0),
		},
	}

	syncer := &dhan.PortfolioSyncer{
		Store: store,
		APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
			return api, nil
		},
	}

	err := syncer.SyncAccountPortfolio(context.Background(), accountID)
	if err != nil {
		t.Fatalf("SyncAccountPortfolio failed: %v", err)
	}

	// Verify positions synced
	if len(store.syncedPos) != 1 || store.syncedPos[0].Instrument != "TATASTEEL" || store.syncedPos[0].Quantity != 50 {
		t.Errorf("positions not synced properly: %+v", store.syncedPos)
	}

	// Verify holdings synced
	if len(store.syncedHold) != 1 || store.syncedHold[0].Instrument != "RELIANCE" || store.syncedHold[0].SellableQuantity != 10 {
		t.Errorf("holdings not synced properly: %+v", store.syncedHold)
	}

	// Verify margins synced
	if !store.syncedMargin.AvailableCash.Equal(decimal.NewFromFloat(50000.0)) {
		t.Errorf("margins cash = %s, want 50000.0", store.syncedMargin.AvailableCash)
	}

	// Verify auth status updated to authenticated
	if store.statusUpdated != "authenticated" {
		t.Errorf("statusUpdated = %s, want authenticated", store.statusUpdated)
	}
}

func TestPortfolioSyncer_SyncAccountPortfolio_Negative_MissingToken(t *testing.T) {
	accountID := uuid.New()
	store := &fakeSyncStore{
		authInfo: domain.AccountAuthInfo{
			ID:              accountID,
			Broker:          "dhan",
			BrokerAccountID: "1000000001",
			AccessToken:     "", // Missing
		},
	}

	syncer := &dhan.PortfolioSyncer{
		Store: store,
	}

	err := syncer.SyncAccountPortfolio(context.Background(), accountID)
	if err == nil {
		t.Errorf("expected error for missing access token, got nil")
	}
	if store.statusUpdated != "error" {
		t.Errorf("statusUpdated = %s, want error", store.statusUpdated)
	}
}

func TestPortfolioSyncer_SyncAccountPortfolio_TransientNetworkError_PreservesToken(t *testing.T) {
	accountID := uuid.New()
	store := &fakeSyncStore{
		authInfo: domain.AccountAuthInfo{
			ID:              accountID,
			Broker:          "dhan",
			BrokerAccountID: "1000000001",
			AccessToken:     "valid-token",
			AuthStatus:      "authenticated",
		},
	}

	api := &fakeDhanSyncAPI{
		err: errors.New("503 Service Unavailable: connection timed out"),
	}

	syncer := &dhan.PortfolioSyncer{
		Store: store,
		APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
			return api, nil
		},
	}

	err := syncer.SyncAccountPortfolio(context.Background(), accountID)
	if err == nil {
		t.Errorf("expected error for 503, got nil")
	}
	if store.statusUpdated == "error" {
		t.Errorf("transient network error should NOT set status to error, got: %s", store.statusUpdated)
	}
}

func TestPortfolioSyncer_SyncAccountPortfolio_Negative_AuthError(t *testing.T) {
	accountID := uuid.New()
	store := &fakeSyncStore{
		authInfo: domain.AccountAuthInfo{
			ID:              accountID,
			Broker:          "dhan",
			BrokerAccountID: "1000000001",
			AccessToken:     "expired-token",
		},
	}

	api := &fakeDhanSyncAPI{
		err: errors.New("401 Unauthorized: token has expired"),
	}

	syncer := &dhan.PortfolioSyncer{
		Store: store,
		APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
			return api, nil
		},
	}

	err := syncer.SyncAccountPortfolio(context.Background(), accountID)
	if err == nil {
		t.Errorf("expected error for 401, got nil")
	}
	if store.statusUpdated != "error" {
		t.Errorf("statusUpdated = %s, want error", store.statusUpdated)
	}
}

func TestPortfolioSyncer_SyncAccountPortfolio_PreservesOrComputesExpiry(t *testing.T) {
	// Case 1: nil TokenExpiresAt -> computes 24h expiry
	t.Run("nil TokenExpiresAt computes 24h expiry", func(t *testing.T) {
		accountID := uuid.New()
		store := &fakeSyncStore{
			authInfo: domain.AccountAuthInfo{
				ID:              accountID,
				Broker:          "dhan",
				BrokerAccountID: "1000000001",
				AccessToken:     "valid-token",
				AuthStatus:      "pending",
				TokenExpiresAt:  nil,
			},
		}

		api := &fakeDhanSyncAPI{
			funds: models.FundLimitResponse{
				AvailableBalance: decimal.NewFromInt(10000),
			},
		}

		syncer := &dhan.PortfolioSyncer{
			Store: store,
			APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
				return api, nil
			},
		}

		err := syncer.SyncAccountPortfolio(context.Background(), accountID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if store.statusUpdated != "authenticated" {
			t.Errorf("statusUpdated = %s, want authenticated", store.statusUpdated)
		}
		if store.accountStatusUpdated != domain.AccountStatusActive {
			t.Errorf("accountStatusUpdated = %v, want active", store.accountStatusUpdated)
		}
		if store.expiresAtUpdated == nil {
			t.Fatalf("expiresAtUpdated is nil, want non-nil 24h expiry")
		}
		if !store.expiresAtUpdated.After(time.Now().Add(23 * time.Hour)) {
			t.Errorf("expected expiresAtUpdated to be ~24h in future, got %v", store.expiresAtUpdated)
		}
	})

	// Case 2: existing future TokenExpiresAt -> preserved
	t.Run("existing future TokenExpiresAt is preserved", func(t *testing.T) {
		accountID := uuid.New()
		futureExpiry := time.Now().UTC().Add(18 * time.Hour).Truncate(time.Second)
		store := &fakeSyncStore{
			authInfo: domain.AccountAuthInfo{
				ID:              accountID,
				Broker:          "dhan",
				BrokerAccountID: "1000000001",
				AccessToken:     "valid-token",
				AuthStatus:      "pending",
				TokenExpiresAt:  &futureExpiry,
			},
		}

		api := &fakeDhanSyncAPI{
			funds: models.FundLimitResponse{
				AvailableBalance: decimal.NewFromInt(10000),
			},
		}

		syncer := &dhan.PortfolioSyncer{
			Store: store,
			APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
				return api, nil
			},
		}

		err := syncer.SyncAccountPortfolio(context.Background(), accountID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if store.statusUpdated != "authenticated" {
			t.Errorf("statusUpdated = %s, want authenticated", store.statusUpdated)
		}
		if store.accountStatusUpdated != domain.AccountStatusActive {
			t.Errorf("accountStatusUpdated = %v, want active", store.accountStatusUpdated)
		}
		if store.expiresAtUpdated == nil || !store.expiresAtUpdated.Equal(futureExpiry) {
			t.Errorf("expiresAtUpdated = %v, want %v", store.expiresAtUpdated, futureExpiry)
		}
	})
}

func TestPortfolioSyncer_SyncAccountPortfolio_MTM(t *testing.T) {
	runSync := func(t *testing.T, positions []models.Position) *fakeSyncStore {
		t.Helper()
		accountID := uuid.New()
		futureExpiry := time.Now().UTC().Add(18 * time.Hour).Truncate(time.Second)
		store := &fakeSyncStore{
			authInfo: domain.AccountAuthInfo{
				ID:              accountID,
				Broker:          "dhan",
				BrokerAccountID: "1000000001",
				AccessToken:     "valid-token",
				AuthStatus:      "authenticated",
				TokenExpiresAt:  &futureExpiry,
			},
		}
		api := &fakeDhanSyncAPI{
			positions: positions,
			funds: models.FundLimitResponse{
				AvailableBalance: decimal.NewFromFloat(100000.00),
			},
		}
		syncer := &dhan.PortfolioSyncer{
			Store: store,
			APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
				return api, nil
			},
		}
		if err := syncer.SyncAccountPortfolio(context.Background(), accountID); err != nil {
			t.Fatalf("SyncAccountPortfolio failed: %v", err)
		}
		return store
	}

	// Positive cases
	t.Run("Positive: Open position only", func(t *testing.T) {
		store := runSync(t, []models.Position{
			{
				TradingSymbol:    "NIFTY26DECFUT",
				ProductType:      "INTRADAY",
				NetQty:           50,
				RealizedProfit:   decimal.Zero,
				UnrealizedProfit: decimal.NewFromFloat(1250.50),
			},
		})
		if !store.syncedMargin.TotalMtm.Equal(decimal.NewFromFloat(1250.50)) {
			t.Errorf("TotalMtm = %s, want 1250.50", store.syncedMargin.TotalMtm)
		}
		if !store.syncedMargin.RealizedPnl.IsZero() {
			t.Errorf("RealizedPnl = %s, want 0", store.syncedMargin.RealizedPnl)
		}
		if got := store.syncedMargin.ProductMtm["MIS"]; !got.Equal(decimal.NewFromFloat(1250.50)) {
			t.Errorf("ProductMtm[MIS] = %s, want 1250.50", got)
		}
		if len(store.syncedPos) != 1 || !store.syncedPos[0].Mtm.Equal(decimal.NewFromFloat(1250.50)) {
			t.Errorf("syncedPos[0].Mtm = %v, want 1250.50", store.syncedPos)
		}
	})

	t.Run("Positive: Closed position only includes realized PnL in TotalMtm", func(t *testing.T) {
		store := runSync(t, []models.Position{
			{
				TradingSymbol:    "BANKNIFTY26DEC52000CE",
				PositionType:     "CLOSED",
				ProductType:      "MARGIN",
				NetQty:           0,
				RealizedProfit:   decimal.NewFromFloat(3200.00),
				UnrealizedProfit: decimal.Zero,
			},
		})
		if !store.syncedMargin.TotalMtm.Equal(decimal.NewFromFloat(3200.00)) {
			t.Errorf("TotalMtm = %s, want 3200.00", store.syncedMargin.TotalMtm)
		}
		if !store.syncedMargin.RealizedPnl.Equal(decimal.NewFromFloat(3200.00)) {
			t.Errorf("RealizedPnl = %s, want 3200.00", store.syncedMargin.RealizedPnl)
		}
		if got := store.syncedMargin.ProductMtm["NRML"]; !got.Equal(decimal.NewFromFloat(3200.00)) {
			t.Errorf("ProductMtm[NRML] = %s, want 3200.00", got)
		}
		if len(store.syncedPos) != 1 || !store.syncedPos[0].Mtm.Equal(decimal.NewFromFloat(3200.00)) {
			t.Errorf("syncedPos[0].Mtm = %v, want 3200.00", store.syncedPos)
		}
	})

	t.Run("Positive: Mixed open, partially closed, and fully closed positions", func(t *testing.T) {
		store := runSync(t, []models.Position{
			{
				TradingSymbol:    "NIFTY26DECFUT",
				ProductType:      "INTRADAY",
				NetQty:           75,
				RealizedProfit:   decimal.NewFromFloat(1500.00),
				UnrealizedProfit: decimal.NewFromFloat(2250.00),
			},
			{
				TradingSymbol:    "GOLD26DECFUT",
				PositionType:     "CLOSED",
				ProductType:      "MARGIN",
				NetQty:           0,
				RealizedProfit:   decimal.NewFromFloat(5000.00),
				UnrealizedProfit: decimal.Zero,
			},
		})
		if !store.syncedMargin.TotalMtm.Equal(decimal.NewFromFloat(8750.00)) {
			t.Errorf("TotalMtm = %s, want 8750.00", store.syncedMargin.TotalMtm)
		}
		if !store.syncedMargin.RealizedPnl.Equal(decimal.NewFromFloat(6500.00)) {
			t.Errorf("RealizedPnl = %s, want 6500.00", store.syncedMargin.RealizedPnl)
		}
		if store.syncedMargin.NetQty != 75 {
			t.Errorf("NetQty = %d, want 75", store.syncedMargin.NetQty)
		}
		if got := store.syncedMargin.ProductMtm["MIS"]; !got.Equal(decimal.NewFromFloat(3750.00)) {
			t.Errorf("ProductMtm[MIS] = %s, want 3750.00", got)
		}
		if got := store.syncedMargin.ProductMtm["NRML"]; !got.Equal(decimal.NewFromFloat(5000.00)) {
			t.Errorf("ProductMtm[NRML] = %s, want 5000.00", got)
		}
	})

	// Negative cases
	t.Run("Negative: Closed loss nets against open gain", func(t *testing.T) {
		store := runSync(t, []models.Position{
			{
				TradingSymbol:    "NIFTY26DEC24000CE",
				ProductType:      "INTRADAY",
				NetQty:           50,
				RealizedProfit:   decimal.Zero,
				UnrealizedProfit: decimal.NewFromFloat(3000.00),
			},
			{
				TradingSymbol:    "NIFTY26DEC24000PE",
				PositionType:     "CLOSED",
				ProductType:      "INTRADAY",
				NetQty:           0,
				RealizedProfit:   decimal.NewFromFloat(-5000.00),
				UnrealizedProfit: decimal.Zero,
			},
		})
		if !store.syncedMargin.TotalMtm.Equal(decimal.NewFromFloat(-2000.00)) {
			t.Errorf("TotalMtm = %s, want -2000.00", store.syncedMargin.TotalMtm)
		}
		if !store.syncedMargin.RealizedPnl.Equal(decimal.NewFromFloat(-5000.00)) {
			t.Errorf("RealizedPnl = %s, want -5000.00", store.syncedMargin.RealizedPnl)
		}
		if got := store.syncedMargin.ProductMtm["MIS"]; !got.Equal(decimal.NewFromFloat(-2000.00)) {
			t.Errorf("ProductMtm[MIS] = %s, want -2000.00", got)
		}
	})

	t.Run("Negative: CNC positions are excluded from synced positions and MTM", func(t *testing.T) {
		store := runSync(t, []models.Position{
			{
				TradingSymbol:    "RELIANCE",
				ProductType:      "CNC",
				NetQty:           10,
				RealizedProfit:   decimal.NewFromFloat(900.00),
				UnrealizedProfit: decimal.NewFromFloat(100.00),
			},
			{
				TradingSymbol:    "NIFTY26DECFUT",
				ProductType:      "MARGIN",
				NetQty:           25,
				RealizedProfit:   decimal.NewFromFloat(200.00),
				UnrealizedProfit: decimal.Zero,
			},
		})
		if len(store.syncedPos) != 1 || store.syncedPos[0].Instrument != "NIFTY26DECFUT" {
			t.Errorf("expected CNC position to be filtered out, got %+v", store.syncedPos)
		}
		if !store.syncedMargin.TotalMtm.Equal(decimal.NewFromFloat(200.00)) {
			t.Errorf("TotalMtm = %s, want 200.00", store.syncedMargin.TotalMtm)
		}
		if !store.syncedMargin.RealizedPnl.Equal(decimal.NewFromFloat(200.00)) {
			t.Errorf("RealizedPnl = %s, want 200.00", store.syncedMargin.RealizedPnl)
		}
		if store.syncedMargin.NetQty != 25 {
			t.Errorf("NetQty = %d, want 25", store.syncedMargin.NetQty)
		}
		if _, exists := store.syncedMargin.ProductMtm["CNC"]; exists {
			t.Errorf("CNC must not appear in ProductMtm: %+v", store.syncedMargin.ProductMtm)
		}
	})

	// Edge cases
	t.Run("Edge: Empty positions", func(t *testing.T) {
		store := runSync(t, nil)
		if !store.syncedMargin.TotalMtm.IsZero() {
			t.Errorf("TotalMtm = %s, want 0", store.syncedMargin.TotalMtm)
		}
		if !store.syncedMargin.RealizedPnl.IsZero() {
			t.Errorf("RealizedPnl = %s, want 0", store.syncedMargin.RealizedPnl)
		}
		if store.syncedMargin.NetQty != 0 {
			t.Errorf("NetQty = %d, want 0", store.syncedMargin.NetQty)
		}
		if len(store.syncedMargin.ProductMtm) != 0 {
			t.Errorf("ProductMtm = %+v, want empty", store.syncedMargin.ProductMtm)
		}
	})

	t.Run("Edge: Empty product type defaults to NRML", func(t *testing.T) {
		store := runSync(t, []models.Position{
			{
				TradingSymbol:    "CRUDEOIL26DECFUT",
				ProductType:      " ",
				NetQty:           0,
				RealizedProfit:   decimal.NewFromFloat(450.00),
				UnrealizedProfit: decimal.Zero,
			},
		})
		if got := store.syncedMargin.ProductMtm["NRML"]; !got.Equal(decimal.NewFromFloat(450.00)) {
			t.Errorf("ProductMtm[NRML] = %s, want 450.00", got)
		}
		if len(store.syncedPos) != 1 || store.syncedPos[0].Product != "NRML" {
			t.Errorf("syncedPos[0].Product = %+v, want NRML", store.syncedPos)
		}
	})

	t.Run("Edge: Zero-sum closed position and decimal precision", func(t *testing.T) {
		store := runSync(t, []models.Position{
			{
				TradingSymbol:    "SBIN-FLAT",
				ProductType:      "intraday",
				NetQty:           0,
				RealizedProfit:   decimal.Zero,
				UnrealizedProfit: decimal.Zero,
			},
			{
				TradingSymbol:    "NIFTY-PREC",
				ProductType:      "intraday",
				NetQty:           25,
				RealizedProfit:   decimal.RequireFromString("123.45"),
				UnrealizedProfit: decimal.RequireFromString("-67.89"),
			},
		})
		want := decimal.RequireFromString("55.56")
		if !store.syncedMargin.TotalMtm.Equal(want) {
			t.Errorf("TotalMtm = %s, want %s", store.syncedMargin.TotalMtm, want)
		}
		if got := store.syncedMargin.ProductMtm["MIS"]; !got.Equal(want) {
			t.Errorf("ProductMtm[MIS] = %s, want %s", got, want)
		}
		if len(store.syncedPos) != 2 || store.syncedPos[0].Product != "MIS" || store.syncedPos[1].Product != "MIS" {
			t.Errorf("syncedPos Products = %+v, want MIS", store.syncedPos)
		}
	})
}

type rotatingHoldingsAPI struct {
	onHoldings func() error
}

func (r *rotatingHoldingsAPI) GetPositions(ctx context.Context) ([]models.Position, error) {
	return []models.Position{}, nil
}

func (r *rotatingHoldingsAPI) GetHoldings(ctx context.Context) ([]models.Holding, error) {
	if err := r.onHoldings(); err != nil {
		return nil, err
	}
	return []models.Holding{}, nil
}

func (r *rotatingHoldingsAPI) GetFundLimits(ctx context.Context) (*models.FundLimitResponse, error) {
	return &models.FundLimitResponse{AvailableBalance: decimal.NewFromInt(1000)}, nil
}

func TestSyncAccountPortfolio_CASRaceProtection(t *testing.T) {
	ctx := context.Background()
	accID := uuid.New()
	expOld := time.Now().Add(24 * time.Hour)
	expNew := time.Now().Add(48 * time.Hour)

	t.Run("Positive: concurrent renewal rotates token mid-sync without clobbering T_new or status", func(t *testing.T) {
		store := &fakeSyncStore{
			authInfo: domain.AccountAuthInfo{
				ID:              accID,
				BrokerAccountID: "1000313245",
				AccessToken:     "T_old",
				TokenExpiresAt:  &expOld,
				AuthStatus:      "authenticated",
			},
			accountStatusUpdated: domain.AccountStatusActive,
		}
		syncer := &dhan.PortfolioSyncer{
			Store: store,
			APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
				return &rotatingHoldingsAPI{
					onHoldings: func() error {
						// Simulate dhan_renewer rotating DB to T_new between GetPositions and GetHoldings.
						_ = store.SetAccountAccessToken(ctx, accID, "T_new", &expNew, "authenticated", "")
						_ = store.SetAccountStatus(ctx, accID, domain.AccountStatusActive)
						return errors.New("dhan api error [DH-906] (HTTP 400): Invalid Token")
					},
				}, nil
			},
		}

		if err := syncer.SyncAccountPortfolio(ctx, accID); err == nil {
			t.Fatal("expected SyncAccountPortfolio to return error from DH-906")
		}
		if store.authInfo.AccessToken != "T_new" {
			t.Errorf("AccessToken = %q, want 'T_new' (stale sync must not overwrite)", store.authInfo.AccessToken)
		}
		if store.authInfo.AuthStatus != "authenticated" {
			t.Errorf("AuthStatus = %q, want 'authenticated'", store.authInfo.AuthStatus)
		}
		if store.accountStatusUpdated != domain.AccountStatusActive {
			t.Errorf("AccountStatus = %q, want active", store.accountStatusUpdated)
		}
	})

	t.Run("Negative: unrotated expired token marks status error via CAS without modifying access_token", func(t *testing.T) {
		store := &fakeSyncStore{
			authInfo: domain.AccountAuthInfo{
				ID:              accID,
				BrokerAccountID: "1000313245",
				AccessToken:     "T_old",
				TokenExpiresAt:  &expOld,
				AuthStatus:      "authenticated",
			},
			accountStatusUpdated: domain.AccountStatusActive,
		}
		syncer := &dhan.PortfolioSyncer{
			Store: store,
			APIFactory: func(clientID, token string, proxyCfg *dhan.ProxyConfig) (dhan.SyncAPI, error) {
				return &fakeDhanSyncAPI{
					err: errors.New("dhan api error [DH-906] (HTTP 400): Invalid Token"),
				}, nil
			},
		}

		if err := syncer.SyncAccountPortfolio(ctx, accID); err == nil {
			t.Fatal("expected error")
		}
		if store.authInfo.AccessToken != "T_old" {
			t.Errorf("AccessToken = %q, want 'T_old'", store.authInfo.AccessToken)
		}
		if store.authInfo.AuthStatus != "error" || store.accountStatusUpdated != domain.AccountStatusError {
			t.Errorf("got authStatus=%q accountStatus=%q, want error/error", store.authInfo.AuthStatus, store.accountStatusUpdated)
		}
	})
}
