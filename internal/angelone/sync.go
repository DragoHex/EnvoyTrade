package angelone

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"envoytrade/internal/domain"

	"github.com/DragoHex/goangelone/models"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// SyncAPI narrows the Angel One client methods needed for portfolio and margin synchronization.
type SyncAPI interface {
	GetPositions(ctx context.Context) ([]models.Position, error)
	GetHoldings(ctx context.Context) ([]models.Holding, error)
	GetUserMargins(ctx context.Context) (*models.RMSLimit, error)
}

// PortfolioStore declares the store methods needed for Angel One portfolio synchronization.
type PortfolioStore interface {
	AccountAuthInfo(ctx context.Context, id uuid.UUID) (domain.AccountAuthInfo, error)
	SetAccountAccessToken(ctx context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error
	SyncAccountHoldings(ctx context.Context, accountID uuid.UUID, holdings []domain.HoldingSyncParam) error
	SyncAccountPositions(ctx context.Context, accountID uuid.UUID, positions []domain.PositionSyncParam) error
	SyncAccountMargins(ctx context.Context, accountID uuid.UUID, m domain.MarginSyncParam) error
	ProxyIPByAddress(ctx context.Context, ipAddress string) (domain.ProxyIP, error)
}

type casAuthStatusSetter interface {
	SetAccountAuthStatusIfTokenMatch(ctx context.Context, id uuid.UUID, expectedToken, authStatus, authError, status string) (bool, error)
}

// PortfolioSyncer orchestrates Angel One positions, holdings, and RMS margin sync.
type PortfolioSyncer struct {
	Store            PortfolioStore
	APIFactory       func(apiKey string, sess *SessionJSON, proxyURL, publicIP string) (SyncAPI, error)
	Renewer          *Renewer
	OnTokenRefreshed func(ctx context.Context, accountID uuid.UUID) error
}

func defaultSyncAPIFactory(apiKey string, sess *SessionJSON, proxyURL, publicIP string) (SyncAPI, error) {
	return newSDKClientWithHTTP(apiKey, proxyURL, publicIP, sess)
}

// SyncAccountPortfolio synchronizes positions, holdings, and RMS limits for an Angel One account.
func (s *PortfolioSyncer) SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error {
	return s.syncWithRetry(ctx, accountID, false)
}

func (s *PortfolioSyncer) syncWithRetry(ctx context.Context, accountID uuid.UUID, retried bool) error {
	authInfo, err := s.Store.AccountAuthInfo(ctx, accountID)
	if err != nil {
		return fmt.Errorf("load account auth info: %w", err)
	}

	var sess *SessionJSON
	if strings.TrimSpace(authInfo.AccessToken) != "" {
		sess, _ = DeserializeSession(authInfo.AccessToken)
	}

	needsLogin := sess == nil || strings.TrimSpace(sess.JWTToken) == "" ||
		(authInfo.TokenExpiresAt != nil && time.Now().After(*authInfo.TokenExpiresAt))

	if needsLogin && s.Renewer != nil {
		if rErr := s.Renewer.RenewAccount(ctx, accountID); rErr != nil {
			return fmt.Errorf("renew angelone session: %w", rErr)
		}
		freshAuth, err := s.Store.AccountAuthInfo(ctx, accountID)
		if err != nil {
			return fmt.Errorf("reload account auth info: %w", err)
		}
		authInfo = freshAuth
		sess, _ = DeserializeSession(authInfo.AccessToken)
	}

	if sess == nil || strings.TrimSpace(sess.JWTToken) == "" {
		_ = s.Store.SetAccountAccessToken(ctx, accountID, "", nil, "unauthenticated", "Missing or expired Angel One session")
		return fmt.Errorf("%w: missing or expired angelone session for %s", domain.ErrAuthExpired, accountID)
	}

	var proxyURL string
	if authInfo.IPAddress != "" {
		if proxy, err := s.Store.ProxyIPByAddress(ctx, authInfo.IPAddress); err == nil {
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

	factory := s.APIFactory
	if factory == nil {
		factory = defaultSyncAPIFactory
	}

	api, err := factory(authInfo.ApiKey, sess, proxyURL, authInfo.IPAddress)
	if err != nil {
		return fmt.Errorf("create angelone sync client: %w", err)
	}

	// 1. Sync Positions
	positions, err := api.GetPositions(ctx)
	if err != nil {
		return s.handleQueryError(ctx, accountID, authInfo, err, retried, "get positions")
	}

	metrics := models.CalculatePositionMetrics(positions)
	posParams := make([]domain.PositionSyncParam, 0, len(positions))
	productMtm := make(map[string]decimal.Decimal)
	for _, p := range positions {
		prod := NormalizeProduct(p.ProductType)
		if prod == "" {
			prod = "NRML"
		}
		if prod == "CNC" {
			continue
		}
		buyPrice := p.AverageBuyPrice()
		sellPrice := p.AverageSellPrice()
		realized := p.RealizedPnL()
		mtm := p.Pnl
		if mtm.IsZero() {
			mtm = realized
		}
		productMtm[prod] = productMtm[prod].Add(mtm)

		posParams = append(posParams, domain.PositionSyncParam{
			Product:      prod,
			Instrument:   p.TradingSymbol,
			Quantity:     int(p.NetQuantity()),
			BuyPrice:     buyPrice,
			SellPrice:    sellPrice,
			BuyQuantity:  int(p.TotalBuyQty()),
			SellQuantity: int(p.TotalSellQty()),
			Ltp:          p.LTP,
			Mtm:          mtm,
			Pnl:          realized,
			Action:       "exit",
		})
	}
	if err := s.Store.SyncAccountPositions(ctx, accountID, posParams); err != nil {
		return fmt.Errorf("sync angelone positions: %w", err)
	}

	// 2. Sync Holdings
	holdings, err := api.GetHoldings(ctx)
	if err != nil {
		return s.handleQueryError(ctx, accountID, authInfo, err, retried, "get holdings")
	}

	holdingParams := make([]domain.HoldingSyncParam, 0, len(holdings))
	for _, h := range holdings {
		sellable := h.AuthorisedQuantity
		if sellable.IsZero() && h.Quantity.GreaterThan(decimal.Zero) {
			sellable = h.Quantity
		}
		holdingParams = append(holdingParams, domain.HoldingSyncParam{
			Instrument:       h.TradingSymbol,
			SellableQuantity: int(sellable.IntPart()),
			BuyAveragePrice:  h.AveragePrice,
			Ltp:              h.LTP,
			Pnl:              h.ProfitAndLoss,
			Action:           "exit",
		})
	}
	if err := s.Store.SyncAccountHoldings(ctx, accountID, holdingParams); err != nil {
		return fmt.Errorf("sync angelone holdings: %w", err)
	}

	// 3. Sync Margins / RMS Limits
	rms, err := api.GetUserMargins(ctx)
	if err != nil {
		return s.handleQueryError(ctx, accountID, authInfo, err, retried, "get rms limits")
	}

	var availCash, availMargin, collateral, netVal, realisedPnl, totalMtm, utilised decimal.Decimal
	if rms != nil {
		availCash = rms.AvailableCash
		availMargin = rms.AvailableMargin
		if availMargin.IsZero() && !availCash.IsZero() {
			availMargin = availCash
		}
		collateral = rms.Collateral
		netVal = rms.Net
		if netVal.IsZero() {
			netVal = availCash.Add(collateral)
		}
		realisedPnl = rms.M2MRealized
		totalMtm = rms.M2MRealized.Add(rms.M2MUnrealized)
		if totalMtm.IsZero() && !metrics.TotalMTM.IsZero() {
			totalMtm = metrics.TotalMTM
		}
		if realisedPnl.IsZero() && !metrics.RealizedPnL.IsZero() {
			realisedPnl = metrics.RealizedPnL
		}
		utilised = rms.UtilisedDebits
	}

	marginParam := domain.MarginSyncParam{
		NetQty:          int(metrics.NetQuantity),
		TotalMtm:        totalMtm,
		RealizedPnl:     realisedPnl,
		AccountValue:    netVal,
		AvailableCash:   &availCash,
		AvailableMargin: &availMargin,
		Status:          "online",
		ProductMtm:      productMtm,
		MarginBreakdown: &domain.MarginBreakdown{
			Net:         netVal,
			Cash:        availCash,
			OpeningCash: availCash,
			Collateral:  collateral,
			Utilised:    utilised,
		},
	}
	if err := s.Store.SyncAccountMargins(ctx, accountID, marginParam); err != nil {
		return fmt.Errorf("sync angelone margins: %w", err)
	}

	expiry := authInfo.TokenExpiresAt
	if expiry == nil {
		exp := NextAngelExpiry(time.Now())
		if claims, parseErr := ParseAngelJWT(sess.JWTToken); parseErr == nil && !claims.ExpiresAt.IsZero() {
			exp = claims.ExpiresAt
		}
		expiry = &exp
	}
	if authInfo.AuthStatus != "authenticated" || authInfo.TokenExpiresAt == nil {
		if err := s.Store.SetAccountAccessToken(ctx, accountID, authInfo.AccessToken, expiry, "authenticated", ""); err != nil {
			return fmt.Errorf("confirm angelone auth status: %w", err)
		}
	} else if cas, ok := s.Store.(casAuthStatusSetter); ok {
		if _, err := cas.SetAccountAuthStatusIfTokenMatch(ctx, accountID, authInfo.AccessToken, "authenticated", "", string(domain.AccountStatusActive)); err != nil {
			return fmt.Errorf("confirm angelone auth status: %w", err)
		}
	} else if err := s.Store.SetAccountAccessToken(ctx, accountID, authInfo.AccessToken, expiry, "authenticated", ""); err != nil {
		return fmt.Errorf("confirm angelone auth status: %w", err)
	}

	return nil
}

func (s *PortfolioSyncer) handleQueryError(
	ctx context.Context,
	accountID uuid.UUID,
	authInfo domain.AccountAuthInfo,
	rawErr error,
	retried bool,
	op string,
) error {
	translated := TranslateError(rawErr)

	if !retried && IsAuthError(translated) && s.Renewer != nil {
		if rErr := s.Renewer.RenewAccount(ctx, accountID); rErr == nil {
			return s.syncWithRetry(ctx, accountID, true)
		} else {
			return fmt.Errorf("%s: re-auth failed: %w", op, rErr)
		}
	}

	// Never wipe tokens or mark unauthenticated on transient ErrBrokerUnreachable failures.
	if IsTransientError(translated) {
		return fmt.Errorf("%s: %w", op, translated)
	}

	if IsAuthError(translated) {
		sanitized := domain.SanitizeAuthError(translated.Error())
		if cas, ok := s.Store.(casAuthStatusSetter); ok {
			_, _ = cas.SetAccountAuthStatusIfTokenMatch(ctx, accountID, authInfo.AccessToken, "unauthenticated", sanitized, string(domain.AccountStatusError))
		} else {
			_ = s.Store.SetAccountAccessToken(ctx, accountID, authInfo.AccessToken, authInfo.TokenExpiresAt, "unauthenticated", sanitized)
		}
	}
	return fmt.Errorf("%s: %w", op, translated)
}
