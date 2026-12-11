package kite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/crypto"
	"envoytrade/internal/domain"

	"github.com/google/uuid"
	kiteconnect "github.com/zerodha/gokiteconnect/v4"
)

func syncHTTPClientFor(proxyHTTPClient *http.Client, brokerName string) *http.Client {
	if strings.EqualFold(brokerName, "testbroker") {
		return nil
	}
	if proxyHTTPClient != nil {
		return proxyHTTPClient
	}
	return broker.DirectClient()
}

// PortfolioStore declares the store methods needed for portfolio and credentials sync.
type PortfolioStore interface {
	AccountAuthInfo(ctx context.Context, id uuid.UUID) (domain.AccountAuthInfo, error)
	SetAccountAccessToken(ctx context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error
	SyncAccountHoldings(ctx context.Context, accountID uuid.UUID, holdings []domain.HoldingSyncParam) error
	SyncAccountPositions(ctx context.Context, accountID uuid.UUID, positions []domain.PositionSyncParam) error
	SyncAccountMargins(ctx context.Context, accountID uuid.UUID, m domain.MarginSyncParam) error
	ProxyIPByAddress(ctx context.Context, ipAddress string) (domain.ProxyIP, error)
}

type accountStatusSetter interface {
	SetAccountStatus(ctx context.Context, id uuid.UUID, status domain.AccountStatus) error
}

type casAuthStatusSetter interface {
	SetAccountAuthStatusIfTokenMatch(ctx context.Context, id uuid.UUID, expectedToken, authStatus, authError string) (bool, error)
}

// PortfolioSyncer orchestrates login, token verification, and data fetching.
type PortfolioSyncer struct {
	Store            PortfolioStore
	APIFactory       func(apiKey, accessToken string) (API, error)
	LoginFunc        func(ctx context.Context, userID, password, totpSecret, apiKey, apiSecret string) (string, error)
	OnTokenRefreshed func(ctx context.Context, accountID uuid.UUID) error
}

// NextKiteExpiry returns the next 06:00 AM IST cutoff for Kite access tokens.
func NextKiteExpiry(now time.Time) time.Time {
	nowIST := now.In(domain.IST)
	target := time.Date(nowIST.Year(), nowIST.Month(), nowIST.Day(), 6, 0, 0, 0, domain.IST)
	if !nowIST.Before(target) {
		target = target.AddDate(0, 0, 1)
	}
	return target
}

// IsAuthError reports whether an error indicates Kite Connect access token expiration or invalidity.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	var kErr kiteconnect.Error
	if errors.As(err, &kErr) {
		return kErr.ErrorType == kiteconnect.TokenError || kErr.Code == http.StatusForbidden || kErr.Code == http.StatusUnauthorized
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "tokenexception") ||
		strings.Contains(msg, "incorrect `api_key` or `access_token`") ||
		strings.Contains(msg, "incorrect api_key or access_token") ||
		strings.Contains(msg, "invalid token")
}

// SyncAccountPortfolio syncs holdings, positions, and margins for an account,
// performing headless login if the access token is missing or expired.
func (s *PortfolioSyncer) SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error {
	authInfo, err := s.Store.AccountAuthInfo(ctx, accountID)
	if err != nil {
		return fmt.Errorf("load account auth info: %w", err)
	}

	var proxyHTTPClient *http.Client
	if authInfo.IPAddress != "" {
		pIP, err := s.Store.ProxyIPByAddress(ctx, authInfo.IPAddress)
		if err == nil {
			proxyCfg := ProxyConfig{
				Scheme:       "https",
				Host:         pIP.Host,
				Port:         pIP.Port,
				ClientID:     pIP.Username,
				ClientSecret: pIP.Password,
			}
			if client, err := RESTClientFor(proxyCfg); err == nil {
				proxyHTTPClient = client
			}
		}
	}

	accessToken := authInfo.AccessToken
	tokenExpired := accessToken == "" || (authInfo.TokenExpiresAt != nil && !time.Now().Before(*authInfo.TokenExpiresAt))

	performLogin := func() error {
		if authInfo.EncryptedPassword == "" || authInfo.EncryptedTotpSecret == "" {
			return errors.New("no active access token or stored credentials")
		}

		password, err := crypto.Decrypt(authInfo.EncryptedPassword)
		if err != nil {
			return fmt.Errorf("decrypt password: %w", err)
		}
		totpSecret, err := crypto.Decrypt(authInfo.EncryptedTotpSecret)
		if err != nil {
			return fmt.Errorf("decrypt totp secret: %w", err)
		}

		loginFn := s.LoginFunc
		if loginFn == nil {
			loginFn = func(ctx context.Context, u, p, t, k, sec string) (string, error) {
				return HeadlessLogin(ctx, proxyHTTPClient, u, p, t, k, sec)
			}
		}

		var newToken string
		var loginErr error
		const maxRetries = 5
		for attempt := 1; attempt <= maxRetries; attempt++ {
			newToken, loginErr = loginFn(ctx, authInfo.BrokerAccountID, password, totpSecret, authInfo.ApiKey, authInfo.ApiSecret)
			if loginErr == nil {
				break
			}
			if attempt < maxRetries {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Duration(attempt) * 50 * time.Millisecond):
				}
			}
		}
		if loginErr != nil {
			cleanErr := domain.SanitizeAuthError(loginErr.Error())
			applied := true
			if cas, ok := s.Store.(casAuthStatusSetter); ok {
				if okApplied, casErr := cas.SetAccountAuthStatusIfTokenMatch(ctx, accountID, accessToken, "error", cleanErr); casErr == nil {
					applied = okApplied
				}
			} else {
				_ = s.Store.SetAccountAccessToken(ctx, accountID, "", nil, "error", cleanErr)
			}
			if applied {
				if setter, ok := s.Store.(accountStatusSetter); ok {
					_ = setter.SetAccountStatus(ctx, accountID, domain.AccountStatusError)
				}
			}
			return fmt.Errorf("headless login: %w", loginErr)
		}

		exp := NextKiteExpiry(time.Now())
		if err := s.Store.SetAccountAccessToken(ctx, accountID, newToken, &exp, "authenticated", ""); err != nil {
			return fmt.Errorf("persist new access token: %w", err)
		}
		accessToken = newToken

		if s.OnTokenRefreshed != nil {
			_ = s.OnTokenRefreshed(ctx, accountID)
		}
		return nil
	}

	if tokenExpired {
		if err := performLogin(); err != nil {
			return err
		}
	}

	apiFactory := s.APIFactory
	if apiFactory == nil {
		apiFactory = func(apiKey, token string) (API, error) {
			kc := kiteconnect.New(apiKey)
			kc.SetAccessToken(token)
			if strings.EqualFold(authInfo.Broker, "testbroker") {
				tbURL := os.Getenv("TESTBROKER_URL")
				if tbURL == "" {
					tbURL = "http://localhost:8089"
				}
				kc.SetBaseURI(tbURL)
			} else if hc := syncHTTPClientFor(proxyHTTPClient, authInfo.Broker); hc != nil {
				kc.SetHTTPClient(hc)
			}
			return kc, nil
		}
	}

	client, err := apiFactory(authInfo.ApiKey, accessToken)
	if err != nil {
		return fmt.Errorf("create api client: %w", err)
	}

	holdings, err := client.GetHoldings()
	if err != nil && IsAuthError(err) && !tokenExpired && authInfo.EncryptedPassword != "" && authInfo.EncryptedTotpSecret != "" {
		if reloginErr := performLogin(); reloginErr == nil {
			if newClient, cErr := apiFactory(authInfo.ApiKey, accessToken); cErr == nil {
				client = newClient
				holdings, err = client.GetHoldings()
			}
		}
	}
	if err != nil {
		return fmt.Errorf("fetch holdings: %w", err)
	}

	positions, err := client.GetPositions()
	if err != nil {
		return fmt.Errorf("fetch positions: %w", err)
	}

	margins, err := client.GetUserMargins()
	if err != nil {
		return fmt.Errorf("fetch user margins: %w", err)
	}

	// Convert and persist holdings
	holdingParams := make([]domain.HoldingSyncParam, 0, len(holdings))
	for _, h := range holdings {
		conv := ConvertHolding(accountID, h)
		holdingParams = append(holdingParams, domain.HoldingSyncParam{
			Instrument:       conv.Instrument,
			SellableQuantity: conv.SellableQuantity,
			BuyAveragePrice:  conv.BuyAveragePrice,
			Ltp:              conv.Ltp,
			Pnl:              conv.Pnl,
			Action:           conv.Action,
		})
	}
	if err := s.Store.SyncAccountHoldings(ctx, accountID, holdingParams); err != nil {
		return fmt.Errorf("sync holdings: %w", err)
	}

	// Filter out non-F&O positions (equity delivery/CNC holdings)
	foPositions := FilterFOPositions(positions.Net)

	// Convert and persist positions (F&O segments only)
	posParams := make([]domain.PositionSyncParam, 0, len(foPositions))
	for _, p := range foPositions {
		conv := ConvertPosition(accountID, p)
		posParams = append(posParams, domain.PositionSyncParam{
			Product:      conv.Product,
			Instrument:   conv.Instrument,
			Quantity:     conv.Quantity,
			BuyPrice:     conv.BuyPrice,
			SellPrice:    conv.SellPrice,
			BuyQuantity:  conv.BuyQuantity,
			SellQuantity: conv.SellQuantity,
			Ltp:          conv.Ltp,
			Mtm:          conv.Mtm,
			Pnl:          conv.Pnl,
			Action:       conv.Action,
		})
	}
	if err := s.Store.SyncAccountPositions(ctx, accountID, posParams); err != nil {
		return fmt.Errorf("sync positions: %w", err)
	}

	// Calculate and persist margin metrics (F&O segments only)
	summary := CalculatePositionMetrics(foPositions, margins)
	accValue := summary.AvailableMargin
	if accValue.IsZero() && !summary.AvailableCash.IsZero() {
		accValue = summary.AvailableCash
	}
	marginParam := domain.MarginSyncParam{
		NetQty:          summary.NetQty,
		TotalMtm:        summary.TotalMtm,
		RealizedPnl:     summary.RealizedPnl,
		AccountValue:    accValue,
		AvailableCash:   &summary.AvailableCash,
		AvailableMargin: &summary.AvailableMargin,
		Status:          "online",
		ProductMtm:      summary.ProductMtm,
		MarginBreakdown: summary.MarginBreakdown,
	}
	if err := s.Store.SyncAccountMargins(ctx, accountID, marginParam); err != nil {
		return fmt.Errorf("sync margins: %w", err)
	}

	if setter, ok := s.Store.(accountStatusSetter); ok {
		_ = setter.SetAccountStatus(ctx, accountID, domain.AccountStatusActive)
	}

	return nil
}
