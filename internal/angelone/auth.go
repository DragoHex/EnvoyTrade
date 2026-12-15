package angelone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"
	"envoytrade/internal/kite"

	"github.com/DragoHex/goangelone"
	"github.com/DragoHex/goangelone/models"
)

// NormalizeClientCode trims and uppercases an Angel One Client Code.
func NormalizeClientCode(raw string) (string, error) {
	clean := strings.ToUpper(strings.TrimSpace(raw))
	if clean == "" {
		return "", fmt.Errorf("%w: client code is required", ErrInvalidInput)
	}
	return clean, nil
}

// NextAngelExpiry returns the upcoming 06:00:00 AM IST expiration boundary.
func NextAngelExpiry(now time.Time) time.Time {
	nowIST := now.In(domain.IST)
	today0600 := time.Date(nowIST.Year(), nowIST.Month(), nowIST.Day(), 6, 0, 0, 0, domain.IST)
	if nowIST.Before(today0600) {
		return today0600
	}
	return today0600.AddDate(0, 0, 1)
}

// NextRenewerRunTime returns the upcoming 06:00:00 AM IST daily renewal schedule time.
func NextRenewerRunTime(now time.Time) time.Time {
	return NextAngelExpiry(now)
}

// SessionJSON holds active SmartAPI session tokens serialized in accounts.access_token.
type SessionJSON struct {
	JWTToken     string `json:"jwtToken"`
	RefreshToken string `json:"refreshToken"`
	FeedToken    string `json:"feedToken"`
	ClientCode   string `json:"clientCode"`
}

// SerializeSession serializes SessionJSON for DB storage.
func SerializeSession(sess *SessionJSON) (string, error) {
	if sess == nil || strings.TrimSpace(sess.JWTToken) == "" {
		return "", fmt.Errorf("%w: empty jwt token in session", ErrInvalidInput)
	}
	b, err := json.Marshal(sess)
	if err != nil {
		return "", fmt.Errorf("marshal angelone session: %w", err)
	}
	return string(b), nil
}

// DeserializeSession parses JSON from accounts.access_token.
func DeserializeSession(raw string) (*SessionJSON, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty session payload", ErrInvalidInput)
	}
	var sess SessionJSON
	if err := json.Unmarshal([]byte(trimmed), &sess); err != nil {
		return nil, fmt.Errorf("unmarshal angelone session: %w", err)
	}
	return &sess, nil
}

// AuthAPI abstracts goangelone session authentication methods for testing.
type AuthAPI interface {
	GenerateSession(ctx context.Context, clientcode, password, totp string) (*models.UserSession, error)
	RenewAccessToken(ctx context.Context, refreshToken string) (*models.TokenResponse, error)
}

// AuthClientFactory builds an AuthAPI client configured with APIKey, optional proxy URL, and public IP.
type AuthClientFactory func(apiKey, proxyURL, publicIP string, sess *SessionJSON) (AuthAPI, error)

// V2BaseURI is Angel One SmartAPI's dual-stack (IPv4 + IPv6) REST endpoint.
const V2BaseURI = "https://apiconnect-v2.angelone.in"

func pooledAngelOneHTTPClient(proxyURL string) (*http.Client, error) {
	return broker.ClientForProxyURL(proxyURL)
}

func newSDKClientWithHTTPClient(apiKey string, httpClient *http.Client, publicIP string, sess *SessionJSON) *goangelone.Client {
	opts := []goangelone.Option{
		goangelone.WithBaseURI(V2BaseURI),
		goangelone.WithHTTPClient(httpClient),
	}
	if ip := strings.TrimSpace(publicIP); ip != "" {
		opts = append(opts, goangelone.WithClientIPs("", ip))
	}
	if sess != nil {
		if t := strings.TrimSpace(sess.JWTToken); t != "" {
			opts = append(opts, goangelone.WithAccessToken(t))
		}
		if r := strings.TrimSpace(sess.RefreshToken); r != "" {
			opts = append(opts, goangelone.WithRefreshToken(r))
		}
		if f := strings.TrimSpace(sess.FeedToken); f != "" {
			opts = append(opts, goangelone.WithFeedToken(f))
		}
		if c := strings.TrimSpace(sess.ClientCode); c != "" {
			opts = append(opts, goangelone.WithClientCode(c))
		}
	}
	return goangelone.NewClient(strings.TrimSpace(apiKey), opts...)
}

func newSDKClientWithHTTP(apiKey, proxyURL, publicIP string, sess *SessionJSON) (*goangelone.Client, error) {
	httpClient, err := pooledAngelOneHTTPClient(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("build angelone http client: %w", err)
	}
	return newSDKClientWithHTTPClient(apiKey, httpClient, publicIP, sess), nil
}

// NewSDKClient constructs a *goangelone.Client configured with pooled HTTP transport routing, static IP headers, and optional session.
func NewSDKClient(apiKey, proxyURL, publicIP string, sess *SessionJSON) (*goangelone.Client, error) {
	return newSDKClientWithHTTP(apiKey, proxyURL, publicIP, sess)
}

func defaultAuthClientFactory(apiKey, proxyURL, publicIP string, sess *SessionJSON) (AuthAPI, error) {
	return NewSDKClient(apiKey, proxyURL, publicIP, sess)
}

// HeadlessLoginCredentials contains parameters required for Angel One headless login.
type HeadlessLoginCredentials struct {
	APIKey     string
	ClientCode string
	Password   string
	TOTPSecret string
	ProxyURL   string
	PublicIP   string
}

// HeadlessLogin authenticates with Angel One via clientcode, password/PIN, and TOTP (with t-30s clock-drift retry).
func HeadlessLogin(ctx context.Context, creds HeadlessLoginCredentials) (*SessionJSON, error) {
	return headlessLoginWithFactory(ctx, creds, defaultAuthClientFactory, time.Now)
}

func headlessLoginWithFactory(
	ctx context.Context,
	creds HeadlessLoginCredentials,
	factory AuthClientFactory,
	nowFn func() time.Time,
) (*SessionJSON, error) {
	normCode, err := NormalizeClientCode(creds.ClientCode)
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(creds.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("%w: api key is required", ErrInvalidInput)
	}
	password := strings.TrimSpace(creds.Password)
	if password == "" {
		return nil, fmt.Errorf("%w: password/pin is required", ErrInvalidInput)
	}
	totpSecret := strings.TrimSpace(creds.TOTPSecret)
	if totpSecret == "" {
		return nil, fmt.Errorf("%w: totp secret is required", ErrInvalidInput)
	}

	now := nowFn()
	totpCode, err := kite.GenerateTOTP(totpSecret, now)
	if err != nil {
		return nil, fmt.Errorf("%w: generate totp: %v", ErrInvalidInput, err)
	}

	if factory == nil {
		factory = defaultAuthClientFactory
	}
	client, err := factory(apiKey, creds.ProxyURL, creds.PublicIP, nil)
	if err != nil {
		return nil, err
	}

	userSess, err := client.GenerateSession(ctx, normCode, password, totpCode)
	if err != nil {
		translated := TranslateError(err)
		if shouldRetryTOTPDrift(err) {
			if driftCode, driftErr := kite.GenerateTOTP(totpSecret, now.Add(-30*time.Second)); driftErr == nil && driftCode != totpCode {
				userSess, err = client.GenerateSession(ctx, normCode, password, driftCode)
				if err != nil {
					return nil, TranslateError(err)
				}
			} else {
				return nil, translated
			}
		} else {
			return nil, translated
		}
	}

	if userSess == nil || strings.TrimSpace(userSess.JWTToken) == "" {
		return nil, fmt.Errorf("%w: angelone login returned empty jwtToken", domain.ErrAuthExpired)
	}

	if claims, parseErr := ParseAngelJWT(userSess.JWTToken); parseErr == nil {
		if tokenCode := claims.EffectiveClientCode(); tokenCode != "" && tokenCode != normCode {
			return nil, fmt.Errorf("%w: jwt client mismatch (got %s, want %s)", domain.ErrAuthExpired, tokenCode, normCode)
		}
	}

	return &SessionJSON{
		JWTToken:     strings.TrimSpace(userSess.JWTToken),
		RefreshToken: strings.TrimSpace(userSess.RefreshToken),
		FeedToken:    strings.TrimSpace(userSess.FeedToken),
		ClientCode:   normCode,
	}, nil
}

func shouldRetryTOTPDrift(err error) bool {
	if err == nil || IsTransientError(TranslateError(err)) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "totp") || strings.Contains(msg, "otp") ||
		strings.Contains(msg, "invalid") || errors.Is(err, goangelone.ErrAuthExpired)
}

// RenewCredentials carries the session and fallback login credentials for session renewal.
type RenewCredentials struct {
	HeadlessLoginCredentials
	Session *SessionJSON
}

// RenewSession refreshes the JWT using RefreshToken, falling back to HeadlessLogin only on auth expiry.
// Transient ErrBrokerUnreachable failures fail fast without triggering credentialed fallback.
func RenewSession(ctx context.Context, creds RenewCredentials) (*SessionJSON, error) {
	return renewSessionWithFactory(ctx, creds, defaultAuthClientFactory, time.Now)
}

func renewSessionWithFactory(
	ctx context.Context,
	creds RenewCredentials,
	factory AuthClientFactory,
	nowFn func() time.Time,
) (*SessionJSON, error) {
	normCode, err := NormalizeClientCode(creds.ClientCode)
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(creds.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("%w: api key is required", ErrInvalidInput)
	}
	if factory == nil {
		factory = defaultAuthClientFactory
	}

	if creds.Session != nil && strings.TrimSpace(creds.Session.RefreshToken) != "" {
		client, err := factory(apiKey, creds.ProxyURL, creds.PublicIP, creds.Session)
		if err != nil {
			return nil, err
		}
		tok, err := client.RenewAccessToken(ctx, creds.Session.RefreshToken)
		if err == nil && tok != nil && strings.TrimSpace(tok.JWTToken) != "" {
			refreshTok := strings.TrimSpace(tok.RefreshToken)
			if refreshTok == "" {
				refreshTok = strings.TrimSpace(creds.Session.RefreshToken)
			}
			feedTok := strings.TrimSpace(tok.FeedToken)
			if feedTok == "" {
				feedTok = strings.TrimSpace(creds.Session.FeedToken)
			}
			return &SessionJSON{
				JWTToken:     strings.TrimSpace(tok.JWTToken),
				RefreshToken: refreshTok,
				FeedToken:    feedTok,
				ClientCode:   normCode,
			}, nil
		}
		if err != nil {
			translated := TranslateError(err)
			if IsTransientError(translated) {
				return nil, translated
			}
		}
	}

	return headlessLoginWithFactory(ctx, creds.HeadlessLoginCredentials, factory, nowFn)
}
