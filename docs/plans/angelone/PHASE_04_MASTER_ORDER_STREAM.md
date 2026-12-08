# Phase 4: Master Order Stream (WebSocket)

This document specifies Phase 4 of the Angel One SmartAPI integration for EnvoyTrade (`internal/angelone/ws/ticker.go`).

---

## 1. Scope & Objective

Stream real-time master execution events from Angel One's Smart Order Update WebSocket (`orderstream.OrderStream` in `github.com/DragoHex/goangelone/orderstream v0.2.0`), route through assigned static proxies when configured, resolve tokens to canonical symbols, filter non-terminal updates, recover missed fills via `catchUp` on reconnect, and guarantee leak-free shutdown.

---

## 2. Order Stream Architecture (`internal/angelone/ws/ticker.go`)

### 2.1 WebSocket Configuration & Proxy Egress
- **Endpoint (`goangelone v0.2.0`):** `orderstream.DefaultOrderWSURI = "wss://tns.angelone.in/smart-order-update"` (corrected in `v0.2.0` from the deprecated draft URI).
- **Constructor Options:**
  ```go
  opts := []orderstream.OrderStreamOption{
      orderstream.WithAPIKey(t.apiKey),
      orderstream.WithClientCode(t.clientCode),
      orderstream.WithFeedToken(t.feedToken),
      orderstream.WithAutoReconnect(true),
  }
  if t.proxyURL != "" {
      opts = append(opts, orderstream.WithOrderStreamProxyURL(t.proxyURL))
  }
  client := orderstream.NewOrderStream(t.jwtToken, opts...)
  ```
- **Keep-Alive & Stale Socket Recovery:** Handled natively in `goangelone v0.2.0` (`pingLoop` every 30s, Pong/Ping tracking on `lastActivity`, and `90s` inactivity watchdog closing hung half-open connections so auto-reconnect triggers cleanly).
- **Proxy Resolver on Factory:** `TickerFactory.SetProxyResolver(store)` mirrors `kotakws.NewMasterTickerFactory` so master accounts with assigned static proxy IPs tunnel WS handshakes through `wsproxy.NewDialer` (`http://` & `https://` TLS `CONNECT`).

### 2.2 Reconnection Catch-Up Hook & Leak-Free Shutdown
- **`OnReconnected` Catch-Up:** Registers `client.OnReconnected(func() { go hook(context.Background()) })` (wired by `ticker.Manager` to `poller.ReconcileMaster`) so any master fills occurring during WebSocket disconnection are backfilled immediately without waiting for the next 10s poll tick.
- **Lifecycle Conformance (`ticker.Ticker`):**
  - `Start(ctx context.Context)`: dials via `client.Connect(runCtx)` (note: if `ctx` cancels, `Stop()` closes `client.Close()` cleanly). If initial `Connect` fails due to transient broker outage, log warning and schedule retry until `Stop()` / `ctx.Done()`.
  - `Stop() error`: cancels context, closes `orderstream.OrderStream` (`wg.Wait()` ensures read, ping, watchdog, and reconnect goroutines exit cleanly). Verified under `go.uber.org/goleak`.

### 2.3 Order Update Processing Pipeline
```
orderstream.OrderUpdate
  ├── Filter: Drop non-terminal states (!update.IsTerminal()) -> drops OPEN/AB01, PENDING/AB09, TRIGGER PENDING/AB10, CONNECTED/AB00
  ├── Resolve: SymbolResolver.ResolveToSymbol(update.Exchange, update.SymbolToken) -> canonical (Exchange, Tradingsymbol)
  │     └── Fallback: normalize exchange + update.TradingSymbol if cache misses (e.g. brand-new listing)
  ├── Normalize:
  │     ├── Status: update.NormalizedStatus() (AB05 -> COMPLETE, AB03 -> REJECTED, AB02 -> CANCELLED)
  │     ├── TransactionType: BUY | SELL (normalized)
  │     ├── Product: DELIVERY -> CNC, INTRADAY -> MIS, CARRYFORWARD/MARGIN -> NRML
  │     ├── OrderType: LIMIT | MARKET | SL | SL-M
  │     └── Timestamp: domain.ParseIST(update.UpdateTime) fallback domain.NowIST()
  ├── Build: domain.MasterFill{MasterID, BrokerOrderID: update.OrderID, FilledQuantity: int(update.FilledShares), AveragePrice: update.AveragePrice, ...}
  └── Publish: queue.Publisher[domain.MasterFill] -> Copy-Trade Engine
```

### 2.4 Live Payload Verification Note
`goangelone/orderstream v0.2.0` decodes flat `orderstream.OrderUpdate` JSON frames (`readLoop` unmarshals directly into `OrderUpdate`). During Phase 8 live smoke testing on a single real account, inspect raw frames on `wss://tns.angelone.in/smart-order-update`: if live SmartAPI wraps frames in `{"user-id": ..., "order-status": ..., "orderData": {...}}`, upstream envelope unmarshaling to `goangelone` (`v0.2.1`) and bump `go.mod` cleanly — never add JSON workarounds inside `internal/engine`.

---

## 3. Deliverables

- `internal/angelone/ws/ticker.go`: `MasterTicker`, `TickerFactory` (implementing `ticker.Factory` + `SetProxyResolver`), normalization helpers.
- `internal/angelone/ws/ticker_test.go`: TDD unit tests (`httptest` WS server + `goleak.VerifyNone`).

---

## 4. TDD Test Matrix

| Test Case | Scenario | Expected Behavior |
|---|---|---|
| `TestMasterTicker_TerminalFill` | `COMPLETE` / `AB05` JSON frame with `symboltoken` | Resolves symbol via `SymbolResolver`, sets IST timestamp, publishes `domain.MasterFill`. |
| `TestMasterTicker_DropNonTerminal` | `AB00` (connect), `AB01` (`OPEN`), `AB09` (`PENDING`), `AB10` (`TRIGGER PENDING`) | Ignored immediately; 0 fills published. |
| `TestMasterTicker_FallbackWithoutCacheHit` | Cache misses `symboltoken` | Normalizes `update.Exchange` & `update.TradingSymbol` without dropping fill. |
| `TestMasterTicker_ReconnectTriggersCatchUp` | WS drops then reconnects | `OnReconnected` invokes `catchUp(ctx)` asynchronously. |
| `TestMasterTicker_HeadersAndProxyDialer` | JWT + APIKey + ClientCode + FeedToken + ProxyURL | WS handshake carries `Authorization`, `x-api-key`, `x-client-code`, `x-feed-token` and tunnels via proxy. |
| `TestMasterTicker_CleanShutdown_NoGoroutineLeaks` | `Start` then `Stop()` + reconnect interrupted | Exits cleanly with zero leaks under `go.uber.org/goleak`. |
