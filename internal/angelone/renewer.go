package angelone

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"envoytrade/internal/crypto"
	"envoytrade/internal/domain"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

// RenewerStore defines the persistence methods needed by the Angel One session renewer.
type RenewerStore interface {
	Accounts(ctx context.Context, ids []uuid.UUID) ([]domain.Account, error)
	AccountAuthInfo(ctx context.Context, id uuid.UUID) (domain.AccountAuthInfo, error)
	ProxyIPByAddress(ctx context.Context, ip string) (domain.ProxyIP, error)
	SetAccountAccessToken(ctx context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error
}

// Renewer handles scheduled 06:00 AM IST and on-demand session renewals for Angel One accounts.
type Renewer struct {
	Store            RenewerStore
	RenewFunc        func(ctx context.Context, creds RenewCredentials) (*SessionJSON, error)
	OnTokenRefreshed func(ctx context.Context, accountID uuid.UUID) error
	Logger           *slog.Logger
	RetryDelay       time.Duration

	flight singleflight.Group
}

// NewRenewer constructs a Renewer for Angel One accounts.
func NewRenewer(store RenewerStore, logger *slog.Logger) *Renewer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Renewer{
		Store:      store,
		RenewFunc:  RenewSession,
		Logger:     logger.With("component", "angelone.renewer"),
		RetryDelay: 5 * time.Second,
	}
}

// Start launches the daily 06:00 AM IST renewal loop.
func (r *Renewer) Start(ctx context.Context) {
	go func() {
		for {
			nextRun := NextRenewerRunTime(time.Now())
			wait := time.Until(nextRun)
			r.Logger.Info("scheduled next Angel One renewal run", "at", nextRun.Format(time.RFC3339), "wait", wait.Round(time.Second))

			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				if err := r.RenewAll(ctx); err != nil {
					r.Logger.Error("Angel One renewal run failed", "error", err)
				}
			}
		}
	}()
}

// RenewAll iterates over all active Angel One accounts and renews their sessions.
func (r *Renewer) RenewAll(ctx context.Context) error {
	accounts, err := r.Store.Accounts(ctx, nil)
	if err != nil {
		return fmt.Errorf("list accounts: %w", err)
	}

	for _, acc := range accounts {
		b := strings.ToLower(strings.TrimSpace(acc.Broker))
		if b != "angelone" && b != "angel" {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(acc.Status))
		if status != "active" && status != "ok" && status != "pending" {
			continue
		}

		if err := r.RenewAccount(ctx, acc.ID); err != nil {
			r.Logger.Error("failed to renew Angel One account", "account_id", acc.ID, "account", acc.BrokerAccountID, "error", err)
		}
	}

	return nil
}

// RenewAccount renews session tokens for a single Angel One account with singleflight deduplication.
func (r *Renewer) RenewAccount(ctx context.Context, accountID uuid.UUID) error {
	_, err, _ := r.flight.Do(accountID.String(), func() (any, error) {
		return nil, r.renewAccountInternal(ctx, accountID)
	})
	return err
}

func (r *Renewer) renewAccountInternal(ctx context.Context, accountID uuid.UUID) error {
	authInfo, err := r.Store.AccountAuthInfo(ctx, accountID)
	if err != nil {
		return fmt.Errorf("get account auth info: %w", err)
	}

	if len(authInfo.EncryptedPassword) == 0 || len(authInfo.EncryptedTotpSecret) == 0 {
		_ = r.Store.SetAccountAccessToken(ctx, accountID, "", nil, "unauthenticated", "missing password/PIN or TOTP secret")
		return fmt.Errorf("%w: missing password/PIN or TOTP secret", ErrInvalidInput)
	}

	password, err := crypto.Decrypt(authInfo.EncryptedPassword)
	if err != nil {
		return fmt.Errorf("decrypt password: %w", err)
	}

	totpSecret, err := crypto.Decrypt(authInfo.EncryptedTotpSecret)
	if err != nil {
		return fmt.Errorf("decrypt TOTP secret: %w", err)
	}

	var proxyURL string
	if authInfo.IPAddress != "" {
		if proxy, err := r.Store.ProxyIPByAddress(ctx, authInfo.IPAddress); err == nil {
			u := &url.URL{
				Scheme: "https",
				Host:   proxy.Host + ":" + strconv.Itoa(proxy.Port),
			}
			if proxy.Username != "" {
				u.User = url.UserPassword(proxy.Username, proxy.Password)
			}
			proxyURL = u.String()
		}
	}

	var existingSess *SessionJSON
	if strings.TrimSpace(authInfo.AccessToken) != "" {
		existingSess, _ = DeserializeSession(authInfo.AccessToken)
	}

	creds := RenewCredentials{
		HeadlessLoginCredentials: HeadlessLoginCredentials{
			APIKey:     authInfo.ApiKey,
			ClientCode: authInfo.BrokerAccountID,
			Password:   password,
			TOTPSecret: totpSecret,
			ProxyURL:   proxyURL,
			PublicIP:   authInfo.IPAddress,
		},
		Session: existingSess,
	}

	renewFn := r.RenewFunc
	if renewFn == nil {
		renewFn = RenewSession
	}

	var session *SessionJSON
	var renewErr error
	retryDelay := r.RetryDelay
	if retryDelay <= 0 {
		retryDelay = 5 * time.Second
	}

retryLoop:
	for attempt := 1; attempt <= 3; attempt++ {
		session, renewErr = renewFn(ctx, creds)
		if renewErr == nil {
			break
		}
		if IsAuthError(renewErr) || IsTerminalRejection(renewErr) {
			break
		}
		if attempt < 3 {
			select {
			case <-ctx.Done():
				renewErr = ctx.Err()
				break retryLoop
			case <-time.After(retryDelay):
			}
		}
	}

	if renewErr != nil {
		// Never wipe access_token or force unauthenticated on transient broker/proxy outages.
		if IsTransientError(renewErr) {
			if authInfo.AccessToken != "" || authInfo.AuthStatus == "authenticated" {
				preservedStatus := authInfo.AuthStatus
				if preservedStatus == "" {
					preservedStatus = "authenticated"
				}
				_ = r.Store.SetAccountAccessToken(ctx, accountID, authInfo.AccessToken, authInfo.TokenExpiresAt, preservedStatus, domain.SanitizeAuthError(renewErr.Error()))
			}
			return fmt.Errorf("renew session unreachable: %w", renewErr)
		}

		_ = r.Store.SetAccountAccessToken(ctx, accountID, "", nil, "unauthenticated", domain.SanitizeAuthError(renewErr.Error()))
		return fmt.Errorf("renew session failed: %w", renewErr)
	}

	sessionRaw, err := SerializeSession(session)
	if err != nil {
		return fmt.Errorf("serialize session: %w", err)
	}

	expiry := NextAngelExpiry(time.Now())
	if claims, err := ParseAngelJWT(session.JWTToken); err == nil && !claims.ExpiresAt.IsZero() {
		expiry = claims.ExpiresAt
	}

	if err := r.Store.SetAccountAccessToken(ctx, accountID, sessionRaw, &expiry, "authenticated", ""); err != nil {
		return fmt.Errorf("save account session: %w", err)
	}

	if r.OnTokenRefreshed != nil {
		if err := r.OnTokenRefreshed(ctx, accountID); err != nil {
			r.Logger.Warn("OnTokenRefreshed callback failed", "account_id", accountID, "error", err)
		}
	}

	return nil
}
