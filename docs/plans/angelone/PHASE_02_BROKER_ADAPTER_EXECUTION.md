# Phase 2: Broker Adapter & Execution Seam

This document specifies Phase 2 of the Angel One SmartAPI integration for EnvoyTrade, implementing [`internal/broker.Broker`](../../../internal/broker/interface.go) in `internal/angelone/broker.go`.

---

## 1. Scope & Objective

Adapt `*goangelone.Client` (`github.com/DragoHex/goangelone v0.2.0`) to EnvoyTrade's broker-agnostic `broker.Broker` interface while enforcing static proxy egress, dual `SymbolToken`+`TradingSymbol` lookup via `instrument.Cache`, deterministic `OrderTag` propagation, accurate `OrderID`/`UniqueOrderID` history resolution for reconciliation, and safe retry classification in `worker.Pool`.

---

## 2. Broker Seam Implementation (`internal/angelone/broker.go`)

### 2.1 Consumer Interfaces (Seam Rule `PLAN.md §1`)
```go
type API interface {
    PlaceOrder(ctx context.Context, params models.OrderParams) (*models.OrderResponse, error)
    CancelOrder(ctx context.Context, variety, orderID string) (*models.OrderResponse, error)
    GetOrders(ctx context.Context) ([]models.Order, error)
    GetOrderHistory(ctx context.Context, uniqueOrderID string) ([]models.Order, error)
    GetPositions(ctx context.Context) ([]models.Position, error)
}

type InstrumentLookup interface {
    ResolveForBroker(targetBroker, exchange, tradingsymbol string) (exchangeSegment string, securityID string, lotSize int, targetSymbol string, err error)
}
```

### 2.2 Live Client & Mandatory Static Proxy Egress
`NewLiveBroker(apiKey string, sess *SessionJSON, proxyCfg *goangelone.ProxyConfig, publicIP string, resolver InstrumentLookup)`:
- Uses `goangelone.RESTClientFor(*proxyCfg)` (which in `v0.2.0` sets `ForceAttemptHTTP2: true`, persistent connection pool, `15s` timeout) passed via `goangelone.WithHTTPClient(...)` whenever `proxyCfg != nil && proxyCfg.Host != ""`.
- Passes `WithClientIPs("", publicIP)` so `X-ClientPublicIP` aligns with the whitelisted static IP.
- Sets `b.proxied = (proxyCfg != nil && proxyCfg.Host != "")`.
- **Guard:** Both `PlaceOrder` and `CancelOrder` return `domain.ErrUnproxiedNotAllowed` immediately if `!b.proxied`.

### 2.3 Order Placement Mapping (`PlaceOrder`)
1. **Symbol & Token Resolution (BOTH required by SmartAPI):**
   - Calls `b.resolver.ResolveForBroker("angelone", params.Exchange, params.Tradingsymbol)` -> `(exSeg, symbolToken, _, targetSym, err)`.
   - Fails fast with `domain.ErrNotFound` if resolution fails or either `symbolToken == ""` or `targetSym == ""`.
   - Maps `exSeg` to SmartAPI `Exchange` (`NFO`, `BFO`, `MCX`, `CDS`, `NSE`, `BSE`).
2. **Enums & Quantities:**
   - **Product (`ProductType`):** `CNC` -> `"DELIVERY"`, `MIS` -> `"INTRADAY"`, `NRML` -> `"CARRYFORWARD"`, `BO` -> `"BO"`. (Wait: verify during live testing whether SmartAPI `MARGIN` vs `CARRYFORWARD` is expected for F&O overnight; `models.NormalizedProduct()` maps `CARRYFORWARD`/`MARGIN`/`NRML` -> `NRML`).
   - **Order Type (`OrderType`):** `MARKET` -> `"MARKET"`, `LIMIT` -> `"LIMIT"`, `SL` -> `"STOPLOSS_LIMIT"`, `SL-M` -> `"STOPLOSS_MARKET"`.
   - **Variety:** `NORMAL` default; set `"STOPLOSS"` when `OrderType` is `STOPLOSS_LIMIT` or `STOPLOSS_MARKET` unless overridden (`AMO`/`ROBO`).
   - **Price & TriggerPrice:** Populated cleanly with `decimal.NewFromFloat(...)` ONLY when required (`LIMIT` / `STOPLOSS_LIMIT` for `Price`; `STOPLOSS_LIMIT` / `STOPLOSS_MARKET` for `TriggerPrice`). Zero otherwise.
   - **Quantity:** `int32(params.Quantity)` (`<= 0` rejected before network call with `ErrInvalidInput`).
   - **Tag:** `OrderTag: params.Tag` (`<= 20` alphanumeric chars guaranteed by `domain.IdempotencyTag` / `domain.NewOrderTag`).

### 2.4 Critical `GetOrderHistory` Resolution (`OrderID` vs. `UniqueOrderID`)
SmartAPI's `/rest/secure/angelbroking/order/v1/details/{uniqueorderid}` expects `UniqueOrderID` (UUID), whereas EnvoyTrade `PlaceOrder` returns `{OrderID: resp.OrderID}` (numeric SmartAPI OMS order ID) and `recon.Poller` calls `GetFollowerOrderHistory(ctx, followerID, fo.BrokerOrderID)`.
- `GetOrderHistory(ctx, orderID)` implements a resilient 2-step lookup:
  1. First check if `orderID` looks like a UUID (`_, err := uuid.Parse(orderID) == nil`): if so, call `b.api.GetOrderHistory(ctx, orderID)` directly.
  2. Otherwise (numeric `OrderID`), call `b.api.GetOrders(ctx)`, locate the entry matching `o.OrderID == orderID`, and if `o.UniqueOrderID != ""`, call `b.api.GetOrderHistory(ctx, o.UniqueOrderID)` (or fall back to `[toBrokerOrder(o)]` if `/details` returns empty/not found).
  3. Normalize timestamps with `models.BrokerTime` / `domain.ParseIST` (`OrderTimestamp`) and terminal statuses via `o.NormalizedStatus()` so `recon.Poller` chronological sorting works identically to Kite/Dhan/Kotak.

### 2.5 Normalization & Empty-Book Safety
- `toBrokerOrder(models.Order) broker.Order` uses `v0.2.0` helpers: `o.NormalizedStatus()`, `o.NormalizedTransactionType()`, `o.NormalizedOrderType()`, `o.NormalizedProduct()`, `o.NormalizedExchange()`, `o.AveragePrice`, `o.Price`, `o.TriggerPrice`, `o.OrderTag`, and `domain.ParseIST` across `UpdateTime`/`ExchOrderUpdate`/`FillTime` (preserving original raw JSON in `RawPayload`).
- `GetPositions` uses `models.Position` `NetQuantity()`, `AverageBuyPrice()`/`AverageSellPrice()` fallback, `Pnl`, `LTP`.
- `goangelone v0.2.0` automatically normalizes `null` `data` arrays into empty slices (`[]models.Order{}` / `[]models.Position{}`) instead of nil/error.

### 2.6 Retry & Terminal Rejection Alignment with `worker.Pool`
[`internal/worker/pool.go`](../../../internal/worker/pool.go) retries ONLY when `isTimeout(err)` is true, and fails terminally on first attempt otherwise:
- **Never Retry (Terminal on First Attempt):** `goangelone.ErrInsufficientFunds`, `goangelone.ErrInvalidInput`, `goangelone.ErrPermissionDenied`, `goangelone.ErrIPNotWhitelisted`, `goangelone.ErrAuthExpired`, `domain.ErrUnproxiedNotAllowed`. Ensure wrapped error messages for RMS/margin/input rejections NEVER contain the substring `"timeout"`.
- **Retryable Network Timeouts:** Context deadlines and `net.Error` timeouts preserve their underlying timeout error (`fmt.Errorf("angelone place order: %w: %w", domain.ErrBrokerUnreachable, err)`).
- **Rate Limit Awareness:** Angel One documents `9 req/s | 500/min | 1000/hr` on `placeOrder` (`openapi.json`). `worker.Pool` default interval is `100ms` (10 req/s) — verify under load testing whether per-worker `RateLimitInterval` should be configurable (e.g., `120ms` for Angel One) without touching `engine`.

---

## 3. Deliverables

- `internal/angelone/broker.go`: `Broker`, `NewBroker`, `NewLiveBroker`, `toBrokerOrder`, `GetOrderHistory` dual-ID resolver.
- `internal/angelone/broker_test.go`: HTTP mock tests covering proxy enforcement, symbol+token lookup, `OrderID`->`UniqueOrderID` history resolution, `AB*` status/error mapping, empty book/positions, and terminal rejection safety.

---

## 4. TDD Test Matrix

| Test Case | Scenario | Expected Behavior |
|---|---|---|
| `TestBroker_PlaceOrder_UnproxiedBlocked` | `proxied == false` | Immediately returns `domain.ErrUnproxiedNotAllowed` (0 HTTP calls). |
| `TestBroker_PlaceOrder_MarketAndLimit` | NSE `-EQ` and NFO option | Sends both `tradingsymbol` and `symboltoken`, exact `decimal.Decimal` prices, `OrderTag`, maps `CNC`->`DELIVERY`, `SL`->`STOPLOSS_LIMIT` (`variety="STOPLOSS"`). |
| `TestBroker_PlaceOrder_MissingTokenOrSymbol` | Cache returns empty `SecurityID` or symbol | Fails fast with `domain.ErrNotFound` before HTTP call. |
| `TestBroker_PlaceOrder_RMSRejectionNoRetry` | `AB1007` / `"Insufficient margin"` | Returns `ErrInsufficientFunds` without `"timeout"` in string; `worker.Pool` attempts only 1 call. |
| `TestBroker_PlaceOrder_IPNotWhitelisted` | Unauthorized static IP rejection | Returns `ErrIPNotWhitelisted` cleanly without wiping session tokens. |
| `TestBroker_GetOrderHistory_NumericOrderID` | Numeric OMS `orderid` passed by `recon` | Looks up `UniqueOrderID` via `GetOrders`, fetches `/details/{uuid}`, returns normalized `[]broker.Order`. |
| `TestBroker_GetOrders_EmptyBook` | `data: null` or `[]` | Returns empty slice `[]broker.Order{}` and `nil` error. |
| `TestBroker_GetPositions_CFAndDay` | Position with carry-forward + day trades | Computes accurate `NetQuantity()`, weighted avg price, `M2M`, and `PnL`. |
| `TestBroker_CancelOrder_ProxyRequired` | Valid cancel vs unproxied cancel | Enforces proxy check and forwards normalized variety (`"NORMAL"`). |
