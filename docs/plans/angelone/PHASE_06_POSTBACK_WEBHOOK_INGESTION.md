# Phase 6: Postback Webhook Ingestion

This document specifies Phase 6 of the Angel One SmartAPI integration (`internal/angelone/callback/handler.go`) and its registration in [`internal/callback/router.go`](../../../internal/callback/router.go).

---

## 1. Scope & Objective

Ingest asynchronous HTTP order execution postbacks sent by Angel One webhooks into `AdaptiveRouter`, handle SmartAPI's missing user-identity field cleanly via multi-strategy correlation, filter terminal states (`COMPLETE`, `REJECTED`, `CANCELLED` / `AB05`, `AB03`, `AB02`), resolve tokens to canonical symbols, and dispatch to `MasterFill` / `OrderUpdate` queues while honoring the `HTTP 200 OK` guarantee.

---

## 2. Webhook Ingestion Pipeline (`internal/angelone/callback/handler.go`)

### 2.1 Adaptive Router Registration
[`internal/callback/router.go`](../../../internal/callback/router.go) already includes the zero-allocation raw byte fingerprint for Angel One (`line 174`):
```go
if bytes.Contains(body, []byte(`"uniqueorderid"`)) && bytes.Contains(body, []byte(`"filledshares"`)) {
    return "angelone"
}
```
And supports explicit routing via:
- `POST /broker-callback/angelone`
- `POST /broker-callback?broker=angelone`
- `X-Broker: angelone`

Register `"angelone"` (and `"angel"` alias) in `cmd/server/main.go`.

### 2.2 Account Identity Correlation Strategy (Critical SmartAPI Reality)
> [!IMPORTANT]
> Inspecting `goangelone/models/postback.go` and SmartAPI's `openapi.json` (`PostbackPayload`) confirms that **Angel One webhook JSON payloads contain NO `clientcode`, `user_id`, or `checksum` field** — only `orderid`, `uniqueorderid`, `ordertag`, `tradingsymbol`, `symboltoken`, `exchange`, `status`/`orderstatus`, `filledshares`, `averageprice`, `updatetime`, etc.

To avoid rejecting every webhook on an empty user ID lookup, `Handler.ServeHTTP` resolves the account in order:
1. **Query Parameter / Header Client Code (Primary for Masters & Dedicated URLs):**
   - Inspect `r.URL.Query().Get("client_code")` / `r.URL.Query().Get("account_id")` / `r.Header.Get("X-ClientCode")`.
   - Resolve via `AccountByBrokerAndUserID(ctx, "angelone", clientCode)` -> determines `accountID` and `role` (`"master"` or `"follower"`).
2. **Follower Order ID Fallback (For Shared App Webhooks Without Query Params):**
   - If no client code header/query is present and `p.OrderID != ""`, publish `domain.OrderUpdate` to `FollowerUpdates` directly (`FollowerOrderID` resolved upstream or `FollowerStatusConsumer` updates `follower_orders` by `broker_order_id`, matching EnvoyTrade's existing `UpdateFollowerOrderStatus(ctx, brokerOrderID, ...)` design!).
3. **Unresolved Events:**
   - Note: Masters using a shared webhook URL without `?client_code=` continue receiving sub-second fills via `ws.MasterTicker` (`orderstream`) + `10s` `recon.Poller`. Any unresolvable postback returns **`HTTP 200 OK`** cleanly (dropped and logged at Debug/Warn level).

### 2.3 Event Parsing & Canonical Dispatch
1. Read request body and decode with `goangelone.ParsePostbackRequest(r)` (`v0.2.0` returns wrapped `goangelone.ErrInvalidInput` on malformed JSON -> respond `HTTP 400 Bad Request`).
2. Check terminal state via `goangelone.IsTerminalStatus(effStatus)` (`OrderStatus` fallback `Status`, handling both lowercase words and `AB05`/`AB03`/`AB02`). Drop non-terminals with `HTTP 200 OK`.
3. Resolve canonical `(Exchange, Tradingsymbol)` via `SymbolResolver.ResolveToSymbol(p.Exchange, p.SymbolToken)` with fallback to normalized `p.Exchange` + `p.TradingSymbol`.
4. Normalize status (`models.NormalizeOrderStatus`), transaction type, product (`DELIVERY`->`CNC`, `INTRADAY`->`MIS`, `CARRYFORWARD`->`NRML`), order type (`STOPLOSS_LIMIT`->`SL`, `STOPLOSS_MARKET`->`SL-M`), and IST timestamp (`domain.ParseIST(p.UpdateTime)` fallback `domain.NowIST()`).
5. Publish to `MasterFills` (if resolved as master) or `FollowerUpdates` (if follower / `OrderID` update). On full queue, log error and still return **`HTTP 200 OK`** (`PLAN.md §3.4` — never trigger infinite broker retries).

---

## 3. Deliverables

- `internal/angelone/callback/handler.go`: `Handler`, `AccountLookup`, `SymbolResolver`, payload normalizer.
- `internal/angelone/callback/handler_test.go`: TDD unit tests + verify `internal/callback/router_test.go` routing end-to-end.

---

## 4. TDD Test Matrix

| Test Case | Scenario | Expected Behavior |
|---|---|---|
| `TestCallback_MasterViaClientCodeParam` | `POST /broker-callback/angelone?client_code=A123` + `complete` JSON | Resolves master account & symbol, publishes `domain.MasterFill`, returns HTTP 200. |
| `TestCallback_FollowerWithoutClientCodeParam` | `POST /broker-callback` (byte-fingerprinted) w/ no `client_code` | Dispatches `domain.OrderUpdate` with `BrokerOrderID = p.OrderID`, returns HTTP 200. |
| `TestCallback_NonTerminalDropped` | `status: "open"` / `"AB01"` | Returns HTTP 200; 0 messages published. |
| `TestCallback_UnknownClientCodeAcked200` | `?client_code=UNKNOWN` | Logs warning, returns HTTP 200, drops cleanly. |
| `TestCallback_MalformedJSON_Returns400` | Corrupt JSON body | Returns HTTP 400 Bad Request. |
| `TestCallback_FullQueueAcked200` | Non-blocking publisher returns ErrQueueFull/false | Logs error, returns HTTP 200 (no retry storm). |
