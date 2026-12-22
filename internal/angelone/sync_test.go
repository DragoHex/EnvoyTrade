package angelone

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"envoytrade/internal/crypto"
	"envoytrade/internal/domain"

	"github.com/DragoHex/goangelone"
	"github.com/DragoHex/goangelone/models"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type fakeSyncAPI struct {
	posFn  func(ctx context.Context) ([]models.Position, error)
	holdFn func(ctx context.Context) ([]models.Holding, error)
	rmsFn  func(ctx context.Context) (*models.RMSLimit, error)
}

func (f *fakeSyncAPI) GetPositions(ctx context.Context) ([]models.Position, error) {
	return f.posFn(ctx)
}
func (f *fakeSyncAPI) GetHoldings(ctx context.Context) ([]models.Holding, error) {
	return f.holdFn(ctx)
}
func (f *fakeSyncAPI) GetUserMargins(ctx context.Context) (*models.RMSLimit, error) {
	return f.rmsFn(ctx)
}

type fakeSyncStore struct {
	fakeRenewerStore
	positions []domain.PositionSyncParam
	holdings  []domain.HoldingSyncParam
	margins   *domain.MarginSyncParam
}

func (f *fakeSyncStore) SyncAccountHoldings(ctx context.Context, id uuid.UUID, h []domain.HoldingSyncParam) error {
	f.holdings = h
	return nil
}
func (f *fakeSyncStore) SyncAccountPositions(ctx context.Context, id uuid.UUID, p []domain.PositionSyncParam) error {
	f.positions = p
	return nil
}
func (f *fakeSyncStore) SyncAccountMargins(ctx context.Context, id uuid.UUID, m domain.MarginSyncParam) error {
	f.margins = &m
	return nil
}
func (f *fakeSyncStore) SetAccountAuthStatusIfTokenMatch(ctx context.Context, id uuid.UUID, expectedToken, authStatus, authError, status string) (bool, error) {
	if f.saved == nil {
		f.saved = make(map[uuid.UUID]savedTokenRecord)
	}
	rec, ok := f.saved[id]
	if !ok {
		rec.token = f.authInfo[id].AccessToken
	}
	if rec.token != expectedToken {
		return false, nil
	}
	rec.authStatus = authStatus
	rec.authError = authError
	f.saved[id] = rec
	return true, nil
}

func TestSync_SuccessWithDecimalHoldingsAndCFPositions(t *testing.T) {
	accID := uuid.New()
	tok := `{"jwtToken":"` + makeTestJWT(t, "A123", time.Now().Add(8*time.Hour).Unix()) + `","refreshToken":"ref","feedToken":"feed","clientCode":"A123"}`
	exp := time.Now().Add(8 * time.Hour)

	store := &fakeSyncStore{
		fakeRenewerStore: fakeRenewerStore{
			authInfo: map[uuid.UUID]domain.AccountAuthInfo{
				accID: {
					ID:              accID,
					Broker:          "angelone",
					BrokerAccountID: "A123",
					ApiKey:          "key-1",
					AccessToken:     tok,
					TokenExpiresAt:  &exp,
					AuthStatus:      "authenticated",
				},
			},
		},
	}

	syncer := &PortfolioSyncer{
		Store: store,
		APIFactory: func(apiKey string, sess *SessionJSON, proxyURL, publicIP string) (SyncAPI, error) {
			return &fakeSyncAPI{
				posFn: func(ctx context.Context) ([]models.Position, error) {
					return []models.Position{
						{
							TradingSymbol: "NIFTY03NOV2621000PE",
							ProductType:   "CARRYFORWARD",
							CFBuyQty:      65,
							CFBuyAmount:   decimal.NewFromFloat(6500),
							Pnl:           decimal.NewFromFloat(250),
						},
					}, nil
				},
				holdFn: func(ctx context.Context) ([]models.Holding, error) {
					return []models.Holding{
						{
							TradingSymbol:      "SGBDEC25",
							Quantity:           decimal.RequireFromString("12.500"),
							AuthorisedQuantity: decimal.RequireFromString("10"),
							AveragePrice:       decimal.NewFromFloat(5000),
							LTP:                decimal.NewFromFloat(5200),
						},
					}, nil
				},
				rmsFn: func(ctx context.Context) (*models.RMSLimit, error) {
					return &models.RMSLimit{
						Net:             decimal.NewFromFloat(150000),
						AvailableCash:   decimal.NewFromFloat(100000),
						AvailableMargin: decimal.NewFromFloat(140000),
						Collateral:      decimal.NewFromFloat(50000),
						M2MRealized:     decimal.NewFromFloat(250),
						M2MUnrealized:   decimal.NewFromFloat(100),
					}, nil
				},
			}, nil
		},
	}

	if err := syncer.SyncAccountPortfolio(context.Background(), accID); err != nil {
		t.Fatalf("SyncAccountPortfolio error = %v", err)
	}
	if len(store.positions) != 1 || store.positions[0].Product != "NRML" || store.positions[0].Quantity != 65 {
		t.Errorf("unexpected positions: %+v", store.positions)
	}
	if len(store.holdings) != 1 || store.holdings[0].SellableQuantity != 10 {
		t.Errorf("unexpected holdings: %+v", store.holdings)
	}
	if store.margins == nil || !store.margins.TotalMtm.Equal(decimal.NewFromFloat(350)) || !store.margins.AvailableCash.Equal(decimal.NewFromFloat(100000)) {
		t.Errorf("unexpected margins: %+v", store.margins)
	}
	if store.saved[accID].authStatus != "authenticated" {
		t.Errorf("authStatus = %q, want authenticated", store.saved[accID].authStatus)
	}
}

func TestSync_TransparentReAuthAndUnreachablePreservation(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "test-key-32-bytes-long-for-test!")
	encPass, _ := crypto.Encrypt("pin")
	encTotp, _ := crypto.Encrypt("JBSWY3DPEHPK3PXP")
	accID := uuid.New()
	oldTok := `{"jwtToken":"old-jwt","refreshToken":"ref","feedToken":"feed","clientCode":"A123"}`
	exp := time.Now().Add(4 * time.Hour)

	t.Run("401 re-authenticates and retries once", func(t *testing.T) {
		store := &fakeSyncStore{
			fakeRenewerStore: fakeRenewerStore{
				authInfo: map[uuid.UUID]domain.AccountAuthInfo{
					accID: {
						ID:                  accID,
						Broker:              "angelone",
						BrokerAccountID:     "A123",
						ApiKey:              "key-1",
						AccessToken:         oldTok,
						TokenExpiresAt:      &exp,
						EncryptedPassword:   encPass,
						EncryptedTotpSecret: encTotp,
						AuthStatus:          "authenticated",
					},
				},
			},
		}

		renewer := NewRenewer(store, nil)
		renewer.RetryDelay = 1 * time.Millisecond
		refreshCount := 0
		onRefresh := func(ctx context.Context, id uuid.UUID) error {
			refreshCount++
			return nil
		}
		renewer.OnTokenRefreshed = onRefresh
		renewer.RenewFunc = func(ctx context.Context, creds RenewCredentials) (*SessionJSON, error) {
			return &SessionJSON{
				JWTToken:     makeTestJWT(t, "A123", time.Now().Add(8*time.Hour).Unix()),
				RefreshToken: "ref-2",
				FeedToken:    "feed-2",
				ClientCode:   "A123",
			}, nil
		}

		calls := 0
		syncer := &PortfolioSyncer{
			Store:            store,
			Renewer:          renewer,
			OnTokenRefreshed: onRefresh,
			APIFactory: func(apiKey string, sess *SessionJSON, proxyURL, publicIP string) (SyncAPI, error) {
				return &fakeSyncAPI{
					posFn: func(ctx context.Context) ([]models.Position, error) {
						calls++
						if calls == 1 {
							return nil, &goangelone.APIError{StatusCode: 401, ErrorCode: "AG8002", Message: "Token expired"}
						}
						return []models.Position{}, nil
					},
					holdFn: func(ctx context.Context) ([]models.Holding, error) { return []models.Holding{}, nil },
					rmsFn:  func(ctx context.Context) (*models.RMSLimit, error) { return &models.RMSLimit{}, nil },
				}, nil
			},
		}

		if err := syncer.SyncAccountPortfolio(context.Background(), accID); err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if calls != 2 {
			t.Errorf("expected 2 position calls, got %d", calls)
		}
		if refreshCount != 1 {
			t.Errorf("expected OnTokenRefreshed to fire exactly once, got %d", refreshCount)
		}
	})

	t.Run("unreachable gateway preserves existing token", func(t *testing.T) {
		store := &fakeSyncStore{
			fakeRenewerStore: fakeRenewerStore{
				authInfo: map[uuid.UUID]domain.AccountAuthInfo{
					accID: {
						ID:              accID,
						Broker:          "angelone",
						BrokerAccountID: "A123",
						ApiKey:          "key-1",
						AccessToken:     oldTok,
						TokenExpiresAt:  &exp,
						AuthStatus:      "authenticated",
					},
				},
			},
		}

		syncer := &PortfolioSyncer{
			Store: store,
			APIFactory: func(apiKey string, sess *SessionJSON, proxyURL, publicIP string) (SyncAPI, error) {
				return &fakeSyncAPI{
					posFn: func(ctx context.Context) ([]models.Position, error) {
						return nil, &goangelone.APIError{StatusCode: 502, Message: "Bad Gateway"}
					},
				}, nil
			},
		}

		err := syncer.SyncAccountPortfolio(context.Background(), accID)
		if !errors.Is(err, domain.ErrBrokerUnreachable) {
			t.Fatalf("expected ErrBrokerUnreachable, got %v", err)
		}
		if _, modified := store.saved[accID]; modified {
			t.Errorf("expected token NOT to be wiped or modified on ErrBrokerUnreachable")
		}
	})
}

func TestPooledAngelOneHTTPClient_ReusesTransportAndRejectsInvalidProxy(t *testing.T) {
	// Direct (empty proxyURL) must reuse a single *http.Transport across calls.
	d1, err := pooledAngelOneHTTPClient("")
	if err != nil {
		t.Fatalf("pooledAngelOneHTTPClient(\"\") error: %v", err)
	}
	d2, err := pooledAngelOneHTTPClient("   ")
	if err != nil {
		t.Fatalf("pooledAngelOneHTTPClient(whitespace) error: %v", err)
	}
	if d1.Transport.(*http.Transport) != d2.Transport.(*http.Transport) {
		t.Errorf("expected direct AngelOne clients to share transport pointer")
	}

	// Proxied calls for the same proxy URL must reuse a single *http.Transport.
	p1, err := pooledAngelOneHTTPClient("http://user:pass@10.10.1.1:8080")
	if err != nil {
		t.Fatalf("pooledAngelOneHTTPClient(proxy) error: %v", err)
	}
	p2, err := pooledAngelOneHTTPClient("http://user:pass@10.10.1.1:8080")
	if err != nil {
		t.Fatalf("pooledAngelOneHTTPClient(proxy) second call error: %v", err)
	}
	if p1.Transport.(*http.Transport) != p2.Transport.(*http.Transport) {
		t.Errorf("expected proxied AngelOne clients to share transport pointer")
	}
	if p1.Transport == d1.Transport {
		t.Errorf("proxied and direct transports must remain distinct")
	}

	// Malformed proxy URL must fail cleanly in sync factory.
	if _, err := defaultSyncAPIFactory("key-1", &SessionJSON{}, "://bad-proxy", ""); err == nil {
		t.Errorf("expected error for malformed proxy URL in defaultSyncAPIFactory")
	}
}

func TestSyncAccountPortfolio_CASRaceProtection(t *testing.T) {
	accID := uuid.New()
	oldRaw := `{"jwtToken":"` + makeTestJWT(t, "A123", time.Now().Add(8*time.Hour).Unix()) + `","refreshToken":"ref","feedToken":"feed","clientCode":"A123"}`
	newRaw := `{"jwtToken":"` + makeTestJWT(t, "A123", time.Now().Add(12*time.Hour).Unix()) + `","refreshToken":"ref2","feedToken":"feed2","clientCode":"A123"}`
	future := time.Now().Add(12 * time.Hour)

	store := &fakeSyncStore{
		fakeRenewerStore: fakeRenewerStore{
			authInfo: map[uuid.UUID]domain.AccountAuthInfo{
				accID: {
					ID:              accID,
					Broker:          "angelone",
					BrokerAccountID: "A123",
					ApiKey:          "key-1",
					AccessToken:     oldRaw,
					TokenExpiresAt:  &future,
					AuthStatus:      "authenticated",
				},
			},
			saved: map[uuid.UUID]savedTokenRecord{
				accID: {token: oldRaw, authStatus: "authenticated", expiresAt: &future},
			},
		},
	}

	syncer := &PortfolioSyncer{
		Store: store,
		APIFactory: func(apiKey string, sess *SessionJSON, proxyURL, publicIP string) (SyncAPI, error) {
			return &fakeSyncAPI{
				posFn: func(ctx context.Context) ([]models.Position, error) {
					// Simulate concurrent renewer rotating the token in DB before this in-flight sync fails with 401.
					rec := store.saved[accID]
					rec.token = newRaw
					rec.authStatus = "authenticated"
					store.saved[accID] = rec
					return nil, errors.New("401 unauthorized: Invalid Token")
				},
			}, nil
		},
	}

	if err := syncer.SyncAccountPortfolio(context.Background(), accID); err == nil {
		t.Fatalf("expected error on 401")
	}
	got := store.saved[accID]
	if got.token != newRaw {
		t.Errorf("new token was overwritten! got %q, want %q", got.token, newRaw)
	}
	if got.authStatus != "authenticated" {
		t.Errorf("authStatus = %q, want authenticated (CAS should have skipped stale update)", got.authStatus)
	}
}
