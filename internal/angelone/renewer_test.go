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
	mu          sync.Mutex
	accounts    []domain.Account
	accountsErr error
	authInfo    map[uuid.UUID]domain.AccountAuthInfo
	proxies     map[string]domain.ProxyIP
	saved       map[uuid.UUID]savedTokenRecord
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
	if f.accountsErr != nil {
		return nil, f.accountsErr
	}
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

func TestRenewer_RenewAll_FiltersByActiveNotStatus(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "test-key-32-bytes-long-for-test!")
	encPass, _ := crypto.Encrypt("secret-pin")
	encTotp, _ := crypto.Encrypt("JBSWY3DPEHPK3PXP")

	idActiveOK := uuid.New()
	idActiveError := uuid.New() // Simulates token_expires_at <= 06:00 IST -> Store.Accounts sets Status="error"
	idActiveUnauth := uuid.New()
	idActiveFailThenContinue := uuid.New()
	idInactive := uuid.New()
	idOtherBroker := uuid.New()

	makeAuth := func(id uuid.UUID, code string) domain.AccountAuthInfo {
		return domain.AccountAuthInfo{
			ID:                  id,
			Broker:              "angelone",
			BrokerAccountID:     code,
			ApiKey:              "key-1",
			EncryptedPassword:   encPass,
			EncryptedTotpSecret: encTotp,
			AuthStatus:          "authenticated",
		}
	}

	store := &fakeRenewerStore{
		accounts: []domain.Account{
			{ID: idActiveOK, Broker: "angelone", BrokerAccountID: "A1", Active: true, Status: "active"},
			{ID: idActiveError, Broker: "AngelOne", BrokerAccountID: "A2", Active: true, Status: "error"},
			{ID: idActiveFailThenContinue, Broker: "angel", BrokerAccountID: "FAIL1", Active: true, Status: "pending"},
			{ID: idActiveUnauth, Broker: "angelone", BrokerAccountID: "A3", Active: true, Status: "unauthenticated"},
			{ID: idInactive, Broker: "angelone", BrokerAccountID: "INACT", Active: false, Status: "active"},
			{ID: idOtherBroker, Broker: "dhan", BrokerAccountID: "DH1", Active: true, Status: "active"},
		},
		authInfo: map[uuid.UUID]domain.AccountAuthInfo{
			idActiveOK:               makeAuth(idActiveOK, "A1"),
			idActiveError:            makeAuth(idActiveError, "A2"),
			idActiveFailThenContinue: makeAuth(idActiveFailThenContinue, "FAIL1"),
			idActiveUnauth:           makeAuth(idActiveUnauth, "A3"),
			idInactive:               makeAuth(idInactive, "INACT"),
			idOtherBroker:            makeAuth(idOtherBroker, "DH1"),
		},
	}

	var mu sync.Mutex
	renewed := make(map[string]bool)
	renewer := NewRenewer(store, nil)
	renewer.RetryDelay = 1 * time.Millisecond
	renewer.RenewFunc = func(ctx context.Context, creds RenewCredentials) (*SessionJSON, error) {
		mu.Lock()
		renewed[creds.ClientCode] = true
		mu.Unlock()
		if creds.ClientCode == "FAIL1" {
			return nil, domain.ErrAuthExpired
		}
		return &SessionJSON{
			JWTToken:     makeTestJWT(t, creds.ClientCode, time.Now().Add(12*time.Hour).Unix()),
			RefreshToken: "ref-new",
			FeedToken:    "feed-new",
			ClientCode:   creds.ClientCode,
		}, nil
	}

	if err := renewer.RenewAll(context.Background()); err != nil {
		t.Fatalf("RenewAll error = %v", err)
	}

	for _, want := range []string{"A1", "A2", "FAIL1", "A3"} {
		if !renewed[want] {
			t.Errorf("expected active Angel One account %s to be renewed", want)
		}
	}
	for _, skip := range []string{"INACT", "DH1"} {
		if renewed[skip] {
			t.Errorf("expected account %s to be skipped", skip)
		}
	}
}

func TestRenewer_RenewAll_EdgeCases(t *testing.T) {
	t.Run("empty accounts returns nil", func(t *testing.T) {
		renewer := NewRenewer(&fakeRenewerStore{}, nil)
		if err := renewer.RenewAll(context.Background()); err != nil {
			t.Fatalf("expected nil for empty accounts, got %v", err)
		}
	})

	t.Run("store error is propagated", func(t *testing.T) {
		wantErr := errors.New("db down")
		renewer := NewRenewer(&fakeRenewerStore{accountsErr: wantErr}, nil)
		err := renewer.RenewAll(context.Background())
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected %v, got %v", wantErr, err)
		}
	})
}
