# Phase 1: Perpetual Authentication, JWT & Session Lifecycle

This document specifies Phase 1 of the Angel One SmartAPI integration for EnvoyTrade using `github.com/DragoHex/goangelone v0.2.0` (imported directly from GitHub).

---

## 1. Scope & Objective

Establish headless, perpetual authentication and resilient session renewal for Angel One accounts. Once onboarded with Client Code, SmartAPI API Key, Password/PIN, TOTP Secret (and optional API Secret for postback config), EnvoyTrade maintains authenticated JWT/refresh sessions autonomously across daily expiries and restarts without clobbering tokens during transient network or proxy outages.

---

## 2. Authentication Protocol & Credentials Model

### 2.1 Credential Mapping on `domain.Account`
No database schema migration is required (`accounts` already holds all fields):
- `broker`: `"angelone"` (Admin HTTP API normalizes `"angel"`, `"angel-one"`, `"angel_one"` -> `"angelone"`).
- `broker_user_id`: Angel One Client Code (trimmed & uppercased, e.g., `A123456`).
- `api_key`: SmartAPI API Key (sent via `X-PrivateKey` header).
- `api_secret`: Optional SmartAPI Secret Key.
- `encrypted_password`: AES-256-GCM encrypted trading Password / 4-digit MPIN (`internal/crypto`).
- `encrypted_totp_secret`: AES-256-GCM encrypted Base32 TOTP secret key.
- `ip_address`: Assigned static proxy IP (required for followers, optional for masters; sent as public IP metadata via `goangelone.WithClientIPs("", acc.IPAddress)` alongside proxy transport).
- `access_token`: JSON-serialized `SessionJSON` (never logged or returned in plaintext responses).

### 2.2 Session Storage (`SessionJSON`)
```go
type SessionJSON struct {
    JWTToken     string `json:"jwtToken"`
    RefreshToken string `json:"refreshToken"`
    FeedToken    string `json:"feedToken"`
    ClientCode   string `json:"clientCode"`
}
```
Serialization helpers (`SerializeSession`, `DeserializeSession`) reject empty `JWTToken` payloads and return explicit typed errors rather than silent empty sessions.

### 2.3 Client Construction & Headless Login Flow
`newSDKClient(apiKey, proxyURL, publicIP string, sess *SessionJSON) (*goangelone.Client, error)`:
1. Appends `goangelone.WithProxyURL(proxyURL)` when `proxyURL != ""` (`goangelone v0.2.0` enables `ForceAttemptHTTP2: true` and connection pooling automatically).
2. If `publicIP != ""`, appends `goangelone.WithClientIPs("", publicIP)` to align SmartAPI `X-ClientPublicIP` tracking with the assigned static proxy.
3. Restores `WithAccessToken`, `WithRefreshToken`, `WithFeedToken`, `WithClientCode` when `sess != nil`.

`HeadlessLogin(ctx context.Context, creds HeadlessLoginCredentials) (*SessionJSON, error)`:
1. Validates non-empty `APIKey`, normalized `ClientCode` (trimmed uppercase), `Password`, and `TOTPSecret`.
2. Computes 6-digit TOTP using `kite.GenerateTOTP(creds.TOTPSecret, time.Now())`.
3. Calls `client.GenerateSession(ctx, normCode, creds.Password, totpCode)`.
4. If TOTP fails with invalid/expired OTP errors, retries once with `time.Now().Add(-30*time.Second)` for clock-drift tolerance.
5. Validates returned `JWTToken != ""` (rejects empty token responses with `ErrAuthExpired`) and optionally verifies JWT client identity matches `normCode`.

### 2.4 Token Renewal Flow
`RenewSession(ctx context.Context, creds RenewCredentials) (*SessionJSON, error)`:
1. If `sess != nil && strings.TrimSpace(sess.RefreshToken) != ""`, calls `client.RenewAccessToken(ctx, sess.RefreshToken)` through the configured proxy.
2. Validates returned `resp.JWTToken != ""` (never accepts empty renewal tokens; matches `dhan` token hardening `8618d64`).
3. If `RenewAccessToken` fails with `domain.ErrAuthExpired` (e.g., `AG8001`–`AG8003`, `AB8050`–`AB8051`, HTTP 401), falls back to full `HeadlessLogin` using encrypted `Password` + `TOTPSecret`.
4. If `RenewAccessToken` fails with `domain.ErrBrokerUnreachable` (network timeout, proxy tunnel failure, 502/503/504), **returns `domain.ErrBrokerUnreachable` immediately** without running credentialed login retries or wiping the existing stored session.

### 2.5 JWT Inspection (`internal/angelone/jwt.go`)
Parse SmartAPI `JWTToken` claims (Base64URL payload segment):
- Extract `clientcode` / `username` / `sub` and `exp` (Unix seconds).
- Helper `ParseAngelJWT(token string) (*JWTClaims, error)` allows:
  - Client-ID mismatch checks during manual token submission or renewal verification.
  - Exact expiration extraction (`TokenExpiresAt`) with fallback to `NextAngelExpiry(now)`.

### 2.6 Strict Error Taxonomy (`internal/angelone/errors.go`)
Mirror the hardened Dhan/Kotak separation:
- `goangelone.ErrAuthExpired` / HTTP `401` / `AG8001–8003`, `AB8050`, `AB8051`, `AB1010`, `AB1011` -> wrapped `domain.ErrAuthExpired`.
- `goangelone.ErrBrokerUnavailable` / `net.Error` / HTTP `502`, `503`, `504` / proxy or tunnel failure -> wrapped `domain.ErrBrokerUnreachable` (**never** clears `access_token` or flips `accounts.status` to `error` on transient outages).
- `goangelone.ErrIPNotWhitelisted` -> surface actionable static IP whitelisting message (non-retryable).
- `goangelone.ErrInsufficientFunds`, `goangelone.ErrInvalidInput`, `goangelone.ErrPermissionDenied` -> non-retryable terminal errors.
- `goangelone.ErrNotFound`, `goangelone.ErrOrderNotModifiable` -> wrapped `domain.ErrNotFound` / `errors.New(...)`.

Add `"angelone api error"` to `hasBackendAPITraces` in [`internal/domain/status.go`](../../../internal/domain/status.go) (`SanitizeAuthError`) so raw SmartAPI error messages are scrubbed before reaching the UI, and verify `domain.RequiresDailySession("angelone") == false` remains intact.

### 2.7 Renewer Daemon (`internal/angelone/renewer.go`)
- Runs daily at **`06:00:00 AM IST`** (`NextRenewerRunTime`, before NSE `09:00` pre-open and well ahead of `09:15` market open).
- Uses `singleflight.Group` keyed by `accountID.String()` (`RenewAccount`) to deduplicate concurrent triggers from periodic sync, `On401` retry, or the daily schedule.
- Skips disabled accounts (`status` not in `active`/`ok`/`pending`).
- Retries up to `3` times on `domain.ErrBrokerUnreachable`; fails immediately on `domain.ErrAuthExpired` or `ErrInvalidInput`.
- **Token Preservation Guard:** When `loginErr` wraps `domain.ErrBrokerUnreachable`, preserve existing `authInfo.AccessToken` and `authInfo.AuthStatus` (`auth_error` updated without setting `unauthenticated`). Only clear tokens on confirmed `ErrAuthExpired` / invalid credentials.
- Persists valid tokens via `store.SetAccountAccessToken(ctx, id, sessionRaw, &expiry, "authenticated", "")` (which atomically sets `accounts.status = 'active'`).
- Invokes `r.OnTokenRefreshed(ctx, accountID)` -> `accountPool.Evict(id)` -> `tickerManager.RestartMaster` / `followerRegistrar.RegisterFollower`.

---

## 3. Deliverables

- `internal/angelone/auth.go`: `SessionJSON`, serialization, `NormalizeClientCode`, `HeadlessLogin`, `RenewSession`, `NextAngelExpiry`, `NextRenewerRunTime`.
- `internal/angelone/jwt.go`: `ParseAngelJWT` claims & expiry decoder.
- `internal/angelone/errors.go`: `TranslateError` and classification helpers (`IsAuthError`, `IsTransientError`, `IsTerminalRejection`).
- `internal/angelone/renewer.go`: `Renewer` (`Start`, `RenewAll`, `RenewAccount` with `singleflight`).
- [`internal/domain/status.go`](../../../internal/domain/status.go): update `SanitizeAuthError` trace detection.
- `internal/angelone/auth_test.go`, `jwt_test.go`, `renewer_test.go`.

---

## 4. TDD Test Matrix

| Test Case | Scenario | Expected Behavior |
|---|---|---|
| `TestNormalizeClientCode` | Lowercase/whitespace vs empty | Trims/uppercases `" a123456 "` -> `"A123456"`; empty returns `ErrInvalidInput`. |
| `TestHeadlessLogin_Success` | Valid credentials & TOTP | Returns `SessionJSON` with `JWTToken`, `RefreshToken`, `FeedToken`. |
| `TestHeadlessLogin_ClockDrift` | First TOTP rejected, $t-30s$ accepted | Retries with drift TOTP and succeeds. |
| `TestHeadlessLogin_InvalidCredentials` | Wrong PIN / `AB1010` | Fails with wrapped `domain.ErrAuthExpired`. |
| `TestHeadlessLogin_ProxyAndClientIPHeaders` | Configured proxy URL + static public IP | Requests route via proxy with `X-PrivateKey` and `X-ClientPublicIP`. |
| `TestRenewSession_EmptyJWTTokenRejected` | Broker returns 200 with empty `jwtToken` | Rejected as `ErrAuthExpired`; triggers login fallback or error. |
| `TestRenewSession_ExpiredFallback` | Refresh token fails with `AG8002` | Falls back to `HeadlessLogin` automatically. |
| `TestRenewer_UnreachablePreservesToken` | Proxy/502 error during `06:00 IST` renewal | Returns `ErrBrokerUnreachable`; DB `access_token` & `auth_status` untouched. |
| `TestRenewer_SingleflightDedup` | 5 concurrent `RenewAccount` calls | Only 1 upstream login executes; `OnTokenRefreshed` fires once. |
| `TestParseAngelJWT` | Valid JWT vs tampered/mismatch | Extracts `ClientCode` and `ExpiresAt` accurately. |
