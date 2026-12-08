package angelone

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/crypto"
	"envoytrade/internal/domain"

	"github.com/google/uuid"
)

type fakeRenewerStore struct {
	mu       sync.Mutex
	accounts []domain.Account
	authInfo map[uuid.UUID]domain.AccountAuthInfo
	proxies  map[string]domain.ProxyIP
	saved    map[uuid.UUID]savedTokenRecord
}

type savedTokenRecord struct {
	token      string
	expiresAt  *time.Time
	authStatus string
	authError  string
}

func (f *fakeRenewerStore) Accounts(ctx context.Context, ids []uuid.UUID) ([]domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts, nil
}

func (f *fakeRenewerStore) AccountAuthInfo(ctx context.Context, id uuid.UUID) (domain.AccountAuthInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.authInfo[id]
	if !ok {
		return domain.AccountAuthInfo{}, domain.ErrNotFound
	}
	return info, nil
}

func (f *fakeRenewerStore) ProxyIPByAddress(ctx context.Context, ip string) (domain.ProxyIP, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.proxies[ip]
	if !ok {
		return domain.ProxyIP{}, domain.ErrNotFound
	}
	return p, nil
}

func (f *fakeRenewerStore) SetAccountAccessToken(ctx context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saved == nil {
		f.saved = make(map[uuid.UUID]savedTokenRecord)
	}
	f.saved[id] = savedTokenRecord{
		token:      token,
		expiresAt:  expiresAt,
		authStatus: authStatus,
		authError:  authError,
	}
	info := f.authInfo[id]
	info.AccessToken = token
	info.TokenExpiresAt = expiresAt
	info.AuthStatus = authStatus
	info.AuthError = authError
	f.authInfo[id] = info
	return nil
}

func TestRenewer_SingleflightAndCallback(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "test-key-32-bytes-long-for-test!")
	encPass, _ := crypto.Encrypt("secret-pin")
	encTotp, _ := crypto.Encrypt("JBSWY3DPEHPK3PXP")

	accID := uuid.New()
	store := &fakeRenewerStore{
		authInfo: map[uuid.UUID]domain.AccountAuthInfo{
			accID: {
				ID:                  accID,
				Broker:              "angelone",
				BrokerAccountID:     "A123456",
				ApiKey:              "key-1",
				EncryptedPassword:   encPass,
				EncryptedTotpSecret: encTotp,
				AuthStatus:          "pending",
			},
		},
	}

	var loginCalls atomic.Int32
	var refreshCalls atomic.Int32

	renewer := NewRenewer(store, nil)
	renewer.RetryDelay = 1 * time.Millisecond
	renewer.RenewFunc = func(ctx context.Context, creds RenewCredentials) (*SessionJSON, error) {
		loginCalls.Add(1)
		time.Sleep(25 * time.Millisecond)
		return &SessionJSON{
			JWTToken:     makeTestJWT(t, "A123456", time.Now().Add(12*time.Hour).Unix()),
			RefreshToken: "ref-new",
			FeedToken:    "feed-new",
			ClientCode:   "A123456",
		}, nil
	}
	renewer.OnTokenRefreshed = func(ctx context.Context, id uuid.UUID) error {
		refreshCalls.Add(1)
		return nil
	}

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := renewer.RenewAccount(context.Background(), accID); err != nil {
				t.Errorf("RenewAccount error: %v", err)
			}
		}()
	}
	wg.Wait()

	if loginCalls.Load() != 1 {
		t.Errorf("expected singleflight 1 login call, got %d", loginCalls.Load())
	}
	if refreshCalls.Load() != 1 {
		t.Errorf("expected 1 OnTokenRefreshed call, got %d", refreshCalls.Load())
	}
	saved := store.saved[accID]
	if saved.authStatus != "authenticated" || saved.token == "" {
		t.Errorf("unexpected saved record: %+v", saved)
	}
}

func TestRenewer_UnreachablePreservesToken(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "test-key-32-bytes-long-for-test!")
	encPass, _ := crypto.Encrypt("secret-pin")
	encTotp, _ := crypto.Encrypt("JBSWY3DPEHPK3PXP")

	accID := uuid.New()
	existingTok := `{"jwtToken":"keep-me","refreshToken":"ref","feedToken":"feed","clientCode":"A123456"}`
	exp := time.Now().Add(2 * time.Hour)
	store := &fakeRenewerStore{
		authInfo: map[uuid.UUID]domain.AccountAuthInfo{
			accID: {
				ID:                  accID,
				Broker:              "angelone",
				BrokerAccountID:     "A123456",
				ApiKey:              "key-1",
				AccessToken:         existingTok,
				TokenExpiresAt:      &exp,
				EncryptedPassword:   encPass,
				EncryptedTotpSecret: encTotp,
				AuthStatus:          "authenticated",
			},
		},
	}

	renewer := NewRenewer(store, nil)
	renewer.RetryDelay = 1 * time.Millisecond
	renewer.RenewFunc = func(ctx context.Context, creds RenewCredentials) (*SessionJSON, error) {
		return nil, domain.ErrBrokerUnreachable
	}

	err := renewer.RenewAccount(context.Background(), accID)
	if !errors.Is(err, domain.ErrBrokerUnreachable) {
		t.Fatalf("expected ErrBrokerUnreachable, got %v", err)
	}

	saved := store.saved[accID]
	if saved.token != existingTok {
		t.Errorf("expected existing token preserved, got %q", saved.token)
	}
	if saved.authStatus != "authenticated" {
		t.Errorf("expected authStatus preserved as 'authenticated', got %q", saved.authStatus)
	}
}

func TestRenewer_ContextCancelledDuringBackoffStopsImmediately(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "test-key-32-bytes-long-for-test!")
	encPass, _ := crypto.Encrypt("secret-pin")
	encTotp, _ := crypto.Encrypt("JBSWY3DPEHPK3PXP")

	accID := uuid.New()
	store := &fakeRenewerStore{
		authInfo: map[uuid.UUID]domain.AccountAuthInfo{
			accID: {
				ID:                  accID,
				Broker:              "angelone",
				BrokerAccountID:     "A123456",
				ApiKey:              "key-1",
				EncryptedPassword:   encPass,
				EncryptedTotpSecret: encTotp,
				AuthStatus:          "pending",
			},
		},
	}

	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())

	renewer := NewRenewer(store, nil)
	renewer.RetryDelay = 200 * time.Millisecond
	renewer.RenewFunc = func(ctx context.Context, creds RenewCredentials) (*SessionJSON, error) {
		calls.Add(1)
		cancel() // cancel during backoff before attempt 2
		return nil, domain.ErrBrokerUnreachable
	}

	err := renewer.RenewAccount(ctx, accID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("expected exactly 1 renewFn call after ctx cancellation, got %d", calls.Load())
	}
}
