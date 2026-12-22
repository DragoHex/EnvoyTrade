package angelone

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"envoytrade/internal/domain"
	"envoytrade/internal/kite"

	"github.com/DragoHex/goangelone"
	"github.com/DragoHex/goangelone/models"
)

func makeTestJWT(t *testing.T, clientCode string, exp int64) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
		"username": clientCode,
		"exp":      exp,
	})
	if err != nil {
		t.Fatalf("marshal jwt payload: %v", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func TestNormalizeClientCode(t *testing.T) {
	got, err := NormalizeClientCode("  a123456 ")
	if err != nil {
		t.Fatalf("NormalizeClientCode error = %v", err)
	}
	if got != "A123456" {
		t.Errorf("got %q, want A123456", got)
	}

	if _, err := NormalizeClientCode("   "); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for blank code, got %v", err)
	}
}

func TestNextAngelExpiry(t *testing.T) {
	loc := domain.IST
	before := time.Date(2026, 12, 2, 4, 0, 0, 0, loc)
	if got := NextAngelExpiry(before); !got.Equal(time.Date(2026, 12, 2, 6, 0, 0, 0, loc)) {
		t.Errorf("before 06:00 got %v", got)
	}

	after := time.Date(2026, 12, 2, 9, 15, 0, 0, loc)
	if got := NextAngelExpiry(after); !got.Equal(time.Date(2026, 12, 3, 6, 0, 0, 0, loc)) {
		t.Errorf("after 06:00 got %v", got)
	}
}

func TestSessionSerialization_Roundtrip(t *testing.T) {
	sess := &SessionJSON{
		JWTToken:     "jwt-abc",
		RefreshToken: "ref-123",
		FeedToken:    "feed-xyz",
		ClientCode:   "A123456",
	}
	raw, err := SerializeSession(sess)
	if err != nil {
		t.Fatalf("SerializeSession error = %v", err)
	}
	decoded, err := DeserializeSession(raw)
	if err != nil {
		t.Fatalf("DeserializeSession error = %v", err)
	}
	if *decoded != *sess {
		t.Errorf("decoded = %+v, want %+v", decoded, sess)
	}

	if _, err := SerializeSession(&SessionJSON{}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput for empty JWTToken, got %v", err)
	}
}

type fakeAuthAPI struct {
	genFn   func(ctx context.Context, code, pass, totp string) (*models.UserSession, error)
	renewFn func(ctx context.Context, refreshToken string) (*models.TokenResponse, error)
}

func (f *fakeAuthAPI) GenerateSession(ctx context.Context, code, pass, totp string) (*models.UserSession, error) {
	return f.genFn(ctx, code, pass, totp)
}

func (f *fakeAuthAPI) RenewAccessToken(ctx context.Context, refreshToken string) (*models.TokenResponse, error) {
	return f.renewFn(ctx, refreshToken)
}

func TestHeadlessLogin_SuccessAndClockDrift(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	now := time.Unix(1700000000, 0)
	curCode, err := kite.GenerateTOTP(secret, now)
	if err != nil {
		t.Fatalf("GenerateTOTP: %v", err)
	}
	driftCode, err := kite.GenerateTOTP(secret, now.Add(-30*time.Second))
	if err != nil {
		t.Fatalf("GenerateTOTP drift: %v", err)
	}

	var attempts []string
	api := &fakeAuthAPI{
		genFn: func(ctx context.Context, code, pass, totp string) (*models.UserSession, error) {
			attempts = append(attempts, totp)
			if totp == curCode {
				return nil, &goangelone.APIError{StatusCode: 401, Message: "Invalid TOTP", ErrorCode: "AB1010"}
			}
			if totp == driftCode {
				return &models.UserSession{
					JWTToken:     makeTestJWT(t, code, now.Add(24*time.Hour).Unix()),
					RefreshToken: "ref-1",
					FeedToken:    "feed-1",
				}, nil
			}
			return nil, errors.New("unexpected totp")
		},
	}

	sess, err := headlessLoginWithFactory(
		context.Background(),
		HeadlessLoginCredentials{
			APIKey:     "key-1",
			ClientCode: "a123456",
			Password:   "1234",
			TOTPSecret: secret,
		},
		func(apiKey, proxyURL, publicIP string, s *SessionJSON) (AuthAPI, error) { return api, nil },
		func() time.Time { return now },
	)
	if err != nil {
		t.Fatalf("headlessLoginWithFactory error = %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected 2 attempts (current + drift), got %d", len(attempts))
	}
	if sess.ClientCode != "A123456" || sess.RefreshToken != "ref-1" {
		t.Errorf("unexpected session: %+v", sess)
	}
}

func TestHeadlessLogin_RejectsEmptyJWTAndMismatch(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	apiEmpty := &fakeAuthAPI{
		genFn: func(ctx context.Context, code, pass, totp string) (*models.UserSession, error) {
			return &models.UserSession{JWTToken: ""}, nil
		},
	}
	_, err := headlessLoginWithFactory(
		context.Background(),
		HeadlessLoginCredentials{APIKey: "k", ClientCode: "A123", Password: "p", TOTPSecret: secret},
		func(string, string, string, *SessionJSON) (AuthAPI, error) { return apiEmpty, nil },
		time.Now,
	)
	if !errors.Is(err, domain.ErrAuthExpired) {
		t.Errorf("expected ErrAuthExpired on empty JWT, got %v", err)
	}

	apiMismatch := &fakeAuthAPI{
		genFn: func(ctx context.Context, code, pass, totp string) (*models.UserSession, error) {
			return &models.UserSession{JWTToken: makeTestJWT(t, "OTHER99", time.Now().Add(time.Hour).Unix())}, nil
		},
	}
	_, err = headlessLoginWithFactory(
		context.Background(),
		HeadlessLoginCredentials{APIKey: "k", ClientCode: "A123", Password: "p", TOTPSecret: secret},
		func(string, string, string, *SessionJSON) (AuthAPI, error) { return apiMismatch, nil },
		time.Now,
	)
	if !errors.Is(err, domain.ErrAuthExpired) {
		t.Errorf("expected ErrAuthExpired on client mismatch, got %v", err)
	}
}

func TestHeadlessLogin_ProxyAndClientIPHeaders(t *testing.T) {
	var seenPublicIP, seenPrivateKey string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPublicIP = r.Header.Get("X-ClientPublicIP")
		seenPrivateKey = r.Header.Get("X-PrivateKey")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":true,"message":"SUCCESS","data":{"jwtToken":"` + makeTestJWT(t, "A123", time.Now().Add(time.Hour).Unix()) + `","refreshToken":"r1","feedToken":"f1"}}`))
	}))
	defer ts.Close()

	client, err := NewSDKClient("api-key-1", "", "203.0.113.10", nil)
	if err != nil {
		t.Fatalf("NewSDKClient error = %v", err)
	}
	goangelone.WithBaseURI(ts.URL)(client)

	if _, err := client.GenerateSession(context.Background(), "A123", "1234", "123456"); err != nil {
		t.Fatalf("GenerateSession error = %v", err)
	}
	if seenPublicIP != "203.0.113.10" {
		t.Errorf("X-ClientPublicIP = %q, want 203.0.113.10", seenPublicIP)
	}
	if seenPrivateKey != "api-key-1" {
		t.Errorf("X-PrivateKey = %q, want api-key-1", seenPrivateKey)
	}
}

func TestRenewSession_FallbackAndTransientGuard(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	validJWT := makeTestJWT(t, "A123", time.Now().Add(time.Hour).Unix())

	t.Run("auth expired falls back to HeadlessLogin", func(t *testing.T) {
		loginCalled := false
		api := &fakeAuthAPI{
			renewFn: func(ctx context.Context, refreshToken string) (*models.TokenResponse, error) {
				return nil, &goangelone.APIError{StatusCode: 401, ErrorCode: "AG8002", Message: "Token expired"}
			},
			genFn: func(ctx context.Context, code, pass, totp string) (*models.UserSession, error) {
				loginCalled = true
				return &models.UserSession{JWTToken: validJWT, RefreshToken: "new-ref", FeedToken: "new-feed"}, nil
			},
		}
		sess, err := renewSessionWithFactory(
			context.Background(),
			RenewCredentials{
				HeadlessLoginCredentials: HeadlessLoginCredentials{
					APIKey: "k", ClientCode: "A123", Password: "p", TOTPSecret: secret,
				},
				Session: &SessionJSON{JWTToken: "old", RefreshToken: "ref"},
			},
			func(string, string, string, *SessionJSON) (AuthAPI, error) { return api, nil },
			time.Now,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !loginCalled || sess.RefreshToken != "new-ref" {
			t.Errorf("expected login fallback, loginCalled=%v sess=%+v", loginCalled, sess)
		}
	})

	t.Run("transient gateway error does NOT fall back to HeadlessLogin", func(t *testing.T) {
		loginCalled := false
		api := &fakeAuthAPI{
			renewFn: func(ctx context.Context, refreshToken string) (*models.TokenResponse, error) {
				return nil, &goangelone.APIError{StatusCode: 503, ErrorCode: "AB1004", Message: "Try after sometime"}
			},
			genFn: func(ctx context.Context, code, pass, totp string) (*models.UserSession, error) {
				loginCalled = true
				return nil, nil
			},
		}
		_, err := renewSessionWithFactory(
			context.Background(),
			RenewCredentials{
				HeadlessLoginCredentials: HeadlessLoginCredentials{
					APIKey: "k", ClientCode: "A123", Password: "p", TOTPSecret: secret,
				},
				Session: &SessionJSON{JWTToken: "old", RefreshToken: "ref"},
			},
			func(string, string, string, *SessionJSON) (AuthAPI, error) { return api, nil },
			time.Now,
		)
		if !errors.Is(err, domain.ErrBrokerUnreachable) {
			t.Errorf("expected ErrBrokerUnreachable, got %v", err)
		}
		if loginCalled {
			t.Error("expected no login fallback on transient 503")
		}
	})
}

func TestTranslateError_RMSNeverContainsTimeout(t *testing.T) {
	err := TranslateError(&goangelone.APIError{
		StatusCode: 200,
		ErrorCode:  "AB1007",
		Message:    "Insufficient funds for order",
	})
	if !IsTerminalRejection(err) {
		t.Errorf("expected terminal rejection, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "timeout") {
		t.Errorf("terminal rejection must not contain timeout: %v", err)
	}
}

func TestNewSDKClient_InvalidProxyReturnsError(t *testing.T) {
	if _, err := NewSDKClient("api-key-1", "://bad-proxy", "203.0.113.10", nil); err == nil {
		t.Fatalf("expected error for invalid proxy URL, got nil")
	}
}

func newConnectCaptureProxy(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var hosts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts = append(hosts, r.Host)
		mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	return srv, &hosts
}

func TestNewSDKClient_TargetsV2BaseURI(t *testing.T) {
	cases := []struct {
		name     string
		publicIP string
		sess     *SessionJSON
	}{
		{
			name:     "ipv6 proxy IP",
			publicIP: "2401:c080:2400:16b8:609f:1239:b900:5ff4",
			sess:     &SessionJSON{JWTToken: "jwt-1", RefreshToken: "ref-1", FeedToken: "feed-1", ClientCode: "A123"},
		},
		{
			name:     "ipv4 proxy IP",
			publicIP: "148.113.41.42",
			sess:     nil,
		},
		{
			name:     "whitespace padded ipv6 and empty session",
			publicIP: "  2401:c080:2400:16b8:609f:1239:b900:5ff4  ",
			sess:     &SessionJSON{},
		},
		{
			name:     "empty public IP",
			publicIP: "",
			sess:     nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxySrv, seenHosts := newConnectCaptureProxy(t)
			u, err := url.Parse(proxySrv.URL)
			if err != nil {
				t.Fatalf("parse proxy url: %v", err)
			}
			client, err := NewSDKClient("api-key-1", u.String(), tc.publicIP, tc.sess)
			if err != nil {
				t.Fatalf("NewSDKClient error = %v", err)
			}

			_, _ = client.GenerateSession(context.Background(), "A123", "1234", "123456")

			if len(*seenHosts) == 0 {
				t.Fatalf("expected CONNECT request through proxy, got none")
			}
			if (*seenHosts)[0] != "apiconnect-v2.angelone.in:443" {
				t.Fatalf("CONNECT host = %q, want %q", (*seenHosts)[0], "apiconnect-v2.angelone.in:443")
			}
		})
	}
}
