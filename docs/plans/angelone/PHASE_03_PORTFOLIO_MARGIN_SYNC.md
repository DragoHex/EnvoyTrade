# Phase 3: Portfolio & Margin Synchronization

This document specifies Phase 3 of the Angel One SmartAPI integration for EnvoyTrade (`internal/angelone/sync.go`).

---

## 1. Scope & Objective

Synchronize Angel One client positions, demat holdings, and RMS margin limits into PostgreSQL cleanly using `goangelone v0.2.0`'s decimal-safe models, wrapped with `DebouncedSyncer` (`500ms` debounce, `20s` timeout, `45s` staleness), transparent re-authentication on `ErrAuthExpired`, and strict state preservation when `ErrBrokerUnreachable` occurs.

---

## 2. Synchronization Architecture (`PortfolioSyncer`)

### 2.1 Normalized Domain Mappings
`internal/angelone/sync.go` implements `SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error`:
1. **Session Bootstrap:** Loads `AccountAuthInfo` and `ProxyIPByAddress`. Deserializes `SessionJSON`; checks missing/empty `JWTToken` or expired `TokenExpiresAt`. If stale and `Renewer != nil`, invokes `Renewer.RenewAccount(ctx, accountID)` + `OnTokenRefreshed` once before querying APIs.
2. **Positions (`client.GetPositions`):**
   - Computes portfolio totals using `models.CalculatePositionMetrics(positions)` (`RealizedPnL`, `TotalMTM`).
   - Maps each `models.Position` using `v0.2.0` helpers:
     - `Quantity`: `int(p.NetQuantity())` (CF + Day net)
     - `BuyQuantity`: `int(p.TotalBuyQty())`
     - `SellQuantity`: `int(p.TotalSellQty())`
     - `BuyPrice`: `p.AverageBuyPrice()`
     - `SellPrice`: `p.AverageSellPrice()`
     - `Ltp`: `p.LTP`
     - `Mtm`: `p.Pnl` (`Realised + Unrealised` fallback from metrics)
     - `Pnl`: `p.RealizedPnL()`
     - `Product`: normalized (`DELIVERY`->`CNC`, `INTRADAY`->`MIS`, `CARRYFORWARD`/`MARGIN`->`NRML`)
3. **Holdings (`client.GetHoldings`):**
   - `models.Holding` in `v0.2.0` uses `decimal.Decimal` for `Quantity`, `AuthorisedQuantity`, `T1Quantity`, `AveragePrice`, `LTP`, and `ProfitAndLoss` — safely decoding fractional ETF/SGB holdings (`"12.500"`).
   - Maps `Quantity`, `AuthorisedQuantity` (or `Quantity` fallback when EDIS field is zero/omitted) to `domain.HoldingSyncParam`, preserving full precision.
4. **Margins & RMS Limits (`client.GetUserMargins`):**
   - Calls `client.GetUserMargins(ctx)` (`URIGetRMS`) -> `models.RMSLimit`:
     - `AvailableCash`: `rms.AvailableCash`
     - `AvailableMargin`: `rms.AvailableMargin`
     - `Collateral`: `rms.Collateral`
     - `RealizedPnl`: `rms.M2MRealized`
     - `TotalMtm`: `rms.M2MRealized.Add(rms.M2MUnrealized)` (or `metrics.TotalMTM` if RMS omits M2M on weekends — verify live payload)
     - `AccountValue`: `rms.Net` (fallback `rms.AvailableCash.Add(rms.Collateral)` if `Net` is zero with non-zero cash)
     - `Status`: `"online"`

### 2.2 Transparent Re-Authentication & Failure Preservation Rules
Applying Dhan and Kotak production hardening (`7b798b5`, `1de1719`, `ed8c8fb`):
- **On `domain.ErrAuthExpired` (HTTP 401 / `AG8001–8003` / `AB8050–8051`):**
  1. Invoke `Renewer.RenewAccount(ctx, accountID)` (deduplicated via `singleflight`).
  2. Call `OnTokenRefreshed(ctx, accountID)` if registered (`accountPool.Evict` + ticker/worker refresh).
  3. Reload fresh session and retry `SyncAccountPortfolio` once.
  4. Only if credentialed login/renewal fails with confirmed `ErrAuthExpired` does `sync.go` mark `auth_status = "unauthenticated"` and clear `access_token`.
- **On `domain.ErrBrokerUnreachable` (timeout, proxy 502/503, upstream 5xx):**
  - Return wrapped `domain.ErrBrokerUnreachable` immediately.
  - **NEVER** wipe `accounts.access_token`, **NEVER** overwrite `accounts.status = 'error'`, and **NEVER** erase existing synced positions/holdings/margins!

### 2.3 Account Status Transitions on Sync Success
- `SetAccountAccessToken(ctx, accountID, existingTokenRaw, existingExpiry, "authenticated", "")` ensures `accounts.status = 'active'`, `auth_status = 'authenticated'`, and `auth_error = ''` without mutating token values unnecessarily if already current (or updates `token_expires_at` from JWT `exp` / `NextAngelExpiry`).

---

## 3. Deliverables

- `internal/angelone/sync.go`: `PortfolioSyncer`, `SyncAccountPortfolio`, position/holding/RMS normalizers, safe failure handlers.
- `internal/angelone/sync_test.go`: TDD unit tests with mock `SyncAPI` & `PortfolioStore`.

---

## 4. TDD Test Matrix

| Test Case | Scenario | Expected Behavior |
|---|---|---|
| `TestSync_Success` | Valid positions, fractional holdings (`12.5`), RMS limits | Persists normalized `PositionSyncParam`, `HoldingSyncParam`, `MarginSyncParam`; marks `auth_status = "authenticated"`. |
| `TestSync_EmptyPositionsAndHoldings` | Account with 0 positions/holdings | Clears stale DB rows cleanly without error. |
| `TestSync_TransparentReAuthOn401` | `GetPositions` returns `AG8002` / 401 | Triggers `Renewer.RenewAccount` + `OnTokenRefreshed`, retries once, succeeds. |
| `TestSync_AuthFailureMarksUnauthenticated` | Renewal fails with bad PIN (`AB1010`) | Sets `auth_status = "unauthenticated"`, clears token, sanitizes error. |
| `TestSync_UnreachablePreservesTokenAndStatus` | Proxy tunnel failure / `502` on RMS call | Returns `ErrBrokerUnreachable`; `SetAccountAccessToken` NOT called with empty token; prior status preserved. |
| `TestSync_CFAndDayPositionMath` | Carry-forward + intraday qty & amounts | Weighted buy/sell avg price and realized P&L match exact `decimal.Decimal` math. |
