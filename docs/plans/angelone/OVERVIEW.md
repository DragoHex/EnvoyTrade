# Angel One SmartAPI Integration: Master Plan & Architectural Roadmap

This document specifies the end-to-end integration of **Angel One SmartAPI** into EnvoyTrade. The design follows the consumer-first seam rule (`PLAN.md §1`), strict per-follower worker isolation, mandatory static proxy egress (`domain.ErrUnproxiedNotAllowed`), deterministic idempotency, the mandatory [`BROKER_INTEGRATION_CHECKLIST.md`](../../BROKER_INTEGRATION_CHECKLIST.md), the [`broker-integration`](../../../skills/broker-integration/SKILL.md) playbook, and strict TDD.

> [!IMPORTANT]
> **Direct GitHub SDK Dependency (No Vendoring):**
> Import **`github.com/DragoHex/goangelone v0.2.0`** directly via Go modules (`go get github.com/DragoHex/goangelone@v0.2.0`). Never add a `replace` directive pointing to `../EnvoyTradeSDKs/goangelone` or vendor a local fork into this repository.

> [!CAUTION]
> **Core Copy-Trade Engine Protection (`internal/engine`):**
> [`internal/engine/engine.go`](../../../internal/engine/engine.go) is 100% broker-agnostic and requires **zero edits** for Angel One. All symbol/token resolution, tick/unit scaling, IST timestamp normalization, and error translation happen at the ingestion (`internal/angelone/ws`, `internal/angelone/callback`, `internal/angelone/broker.go`) or cache (`internal/instrument`) boundary. Any unforeseen change to `internal/engine` requires explicit user inspection first.

---

## 0. Phase 0: SDK Pre-Flight Audit (`goangelone v0.2.0`)

Inspected against `github.com/DragoHex/goangelone v0.2.0` (`d69e72e`):

### What `goangelone v0.2.0` Already Hardens
| Area | `v0.2.0` Guarantee | EnvoyTrade Impact |
|---|---|---|
| **HTTP/2 & Forward Proxy** | `ForceAttemptHTTP2: true` across `defaultHTTPClient`, `WithProxy`, `WithProxyURL`, and `RESTClientFor(ProxyConfig)`; pooled transport with `15s` timeout. | No TLS ALPN / proxy stalls behind `HTTP/HTTPS` static forward proxies. |
| **WS TLS Proxy Dialer** | `wsproxy.NewDialer` supports `nil`, `http://`, and `https://` TLS `CONNECT` tunnels across `orderstream` and `feed`. | Master `OrderStream` can enforce static proxy egress via `WithOrderStreamProxyURL`. |
| **Order Stream Lifecycle** | Corrected `DefaultOrderWSURI = "wss://tns.angelone.in/smart-order-update"`, ping/pong keep-alive, `90s` watchdog (`WithWatchdogTimeout`), interruptible backoff, `OnReconnected`, and `wg.Wait()` in `Close()`. | Safe `ticker.Manager` restarts on token refresh, catch-up reconciliation hook on reconnect, zero goroutine leaks (`goleak`). |
| **Order & Model Normalizers** | `models.Order` includes `OrderTag`, `flexInt32`, `NormalizedTransactionType`, `NormalizedOrderType`, `NormalizedProduct`, `NormalizedExchange`, `NormalizedStatus` (`AB00`–`AB11`), `IsTerminal`; `GetOrderHistory` decodes both array and single-object payloads. | Thin, decimal-safe conversion in `internal/angelone/broker.go`. |
| **CF + Day Positions & Holdings** | `models.Holding` uses `decimal.Decimal` (supports fractional ETF/SGB quantities); `models.Position` exposes `TotalBuyQty`, `TotalSellQty`, `NetQuantity`, `AverageBuyPrice`, `AverageSellPrice`, `RealizedPnL`, and `CalculatePositionMetrics`. | Accurate overnight + intraday average pricing without float rounding or fractional decode errors. |
| **Timestamps & Error Taxonomy** | `models.BrokerTime` parses SmartAPI layouts + epochs localized to `ISTLocation` (`UTC+05:30`); `errors.go` maps `AG8001–8003`, `AB*`, `ErrInsufficientFunds`, `ErrIPNotWhitelisted`, `ErrRateLimited`, `ErrBrokerUnavailable`, `ErrAuthExpired`. | Prevents reverse-chronological fill ordering bugs and distinguishes auth failures from gateway/RMS errors. |
| **Instruments Streaming** | `GetInstruments` routes to `DefaultMasterURI` (`https://margincalculator.angelbroking.com/OpenAPI_File/files/OpenAPIScripMaster.json`) even if `WithBaseURI` is set, and streams array tokens via `ParseInstruments(io.Reader)`. | Avoids buffering the ~50 MB JSON master dump on heap during daily `05:00 AM IST` sync. |

### Residual SmartAPI Edge Cases Addressed in EnvoyTrade Adapter
1. **`OrderID` vs. `UniqueOrderID` in `GetOrderHistory`:** `PlaceOrder` returns both `OrderID` and `UniqueOrderID`, whereas `broker.OrderResponse` and `follower_orders.broker_order_id` store a single string (`OrderID`), while SmartAPI `/rest/secure/angelbroking/order/v1/details/{uniqueorderid}` requires `UniqueOrderID`. `angelone.Broker.GetOrderHistory` must resolve numeric `OrderID` -> `UniqueOrderID` via `GetOrders(ctx)` (falling back to the matching order entry) so `recon.Poller` stuck-order sweeps never 404.
2. **Postback Identity Gap (`PostbackPayload` has no `clientcode` / `checksum`):** `goangelone.PostbackPayload` contains `uniqueorderid`, `orderid`, `ordertag`, `filledshares`, etc., with **no user ID or checksum**. Webhook routing in `internal/angelone/callback` must resolve accounts via `?client_code=` / `X-ClientCode` on the webhook URL or correlate follower orders by `orderid`, always returning `HTTP 200` on unresolved/non-terminal payloads.
3. **Both `SymbolToken` AND `TradingSymbol` Required on `PlaceOrder` + Paise Units:** Unlike Dhan (`SecurityID` only) or Kotak (`TradingSymbol` only), Angel One `PlaceOrder` requires both `SymbolToken` and `TradingSymbol` (e.g., `SBIN-EQ`). Therefore `SyncAngelOne` must retain `NSE`/`BSE` `-EQ`/`-BE` cash equities (~2,500 rows) alongside `NFO`/`BFO`/`MCX`/`CDS` derivatives, and normalize `tick_size` from Angel One paise (`"5.000000"`) to Rupees (`0.05`).
4. **Rate Limit (`9/s | 500/min | 1000/hr` on `placeOrder`):** Slightly tighter than Kite (`10/s`, which matches `worker.Pool`'s default `100ms` interval). Map HTTP `429` / `ErrRateLimited` without wiping session tokens and validate burst pacing in Phase 2/8.
5. **Live OrderStream Frame Envelope Check:** `goangelone/orderstream v0.2.0` unmarshals flat `OrderUpdate` JSON frames; Phase 8 live smoke testing must verify whether production `wss://tns.angelone.in/smart-order-update` sends flat frames or an outer `{"orderData": {...}}` envelope (and upstream any fix to `goangelone v0.2.1` if needed).

---

## 1. System Architecture & Component Mapping

```mermaid
flowchart TD
    subgraph Frontend["EnvoyTrade UI (frontend/src)"]
        UI_Drawer["AccountDetailDrawer (Client Code, API Key, Password/PIN, TOTP Secret, API Secret)"]
        UI_Logo["BrokerLogo (Angel One SVG + Registry)"]
        UI_Admin["AdminIPsPage / AdminUsersPage / AdminStatusPage / AccountQuotaPopover"]
    end

    subgraph HTTPAPI["Admin HTTP API (internal/httpapi)"]
        API_Accounts["/api/v1/accounts (Quota, Proxy Whitelist, AES-GCM Encrypt)"]
        API_Callback["/broker-callback (AdaptiveRouter: uniqueorderid + filledshares)"]
    end

    subgraph AngelCore["Angel One Package (internal/angelone)"]
        A_Auth["auth.go + jwt.go + errors.go: Headless Login, JWT Claims & Error Taxonomy"]
        A_Renewer["renewer.go: Daily Morning Renewer (06:00 AM IST, singleflight)"]
        A_Broker["broker.go: broker.Broker Seam Adapter (Static Proxy + UniqueOrderID lookup)"]
        A_Sync["sync.go: Portfolio & RMS Syncer (Positions, Decimal Holdings, RMS Limits)"]
        A_WS["ws/ticker.go: Master WebSocket (goangelone/orderstream + OnReconnected catch-up)"]
        A_CB["callback/handler.go: Postback Ingestion (?client_code / orderid fallback)"]
    end

    subgraph InstrumentEngine["Instrument Master (internal/instrument)"]
        I_Sync["syncer.go: SyncAngelOne streaming JSON (05:00 AM IST)"]
        I_Cache["cache.go + canonical.go: 10,000 Capacity Unified Cache + ToAngelOneSymbol"]
    end

    subgraph CoreEngine["Unmodified Copy Engine & Pool (internal/engine, worker, recon)"]
        E_Engine["engine.HandleMasterFill (Untouched)"]
        W_Pool["worker.Pool (Per-follower goroutine + proxy)"]
        R_Poller["recon.Poller (10s master/follower backstop)"]
    end

    UI_Drawer --> API_Accounts
    UI_Admin --> API_Accounts
    API_Accounts --> A_Auth
    API_Accounts --> A_Sync
    API_Callback --> A_CB
    A_CB --> E_Engine
    A_WS --> E_Engine
    R_Poller --> A_Broker
    E_Engine --> W_Pool
    W_Pool --> A_Broker
    I_Sync --> I_Cache
    I_Cache --> A_Broker
    I_Cache --> A_WS
    I_Cache --> A_CB
    A_Renewer --> A_Auth
```

---

## 2. Phased Integration Plan

| Phase | Title | Document | Scope & Key Deliverables |
|---|---|---|---|
| **Phase 1** | **Perpetual Auth, JWT & Errors** | [`PHASE_01_PERPETUAL_AUTH_LIFECYCLE.md`](PHASE_01_PERPETUAL_AUTH_LIFECYCLE.md) | Direct `github.com/DragoHex/goangelone v0.2.0` import, `HeadlessLogin` (Client Code + PIN/Password + TOTP w/ drift retry), `RenewSession`, `jwt.go` claim validation, strict `ErrAuthExpired` vs `ErrBrokerUnreachable` separation (no token wiping on network errors), `06:00 AM IST` `singleflight` renewer, `SanitizeAuthError` update. |
| **Phase 2** | **Broker Adapter & Execution Seam** | [`PHASE_02_BROKER_ADAPTER_EXECUTION.md`](PHASE_02_BROKER_ADAPTER_EXECUTION.md) | `broker.Broker` implementation in `internal/angelone/broker.go`, `RESTClientFor` / `WithProxyURL` / `WithClientIPs` proxy egress (`ErrUnproxiedNotAllowed`), dual `SymbolToken`+`TradingSymbol` lookup, `OrderID`->`UniqueOrderID` `GetOrderHistory` resolution, terminal RMS error mapping (zero retries on rejections). |
| **Phase 3** | **Portfolio & Margin Synchronization** | [`PHASE_03_PORTFOLIO_MARGIN_SYNC.md`](PHASE_03_PORTFOLIO_MARGIN_SYNC.md) | `PortfolioSyncer` using `v0.2.0` CF+Day position metrics, decimal holdings, and RMS limits; transparent singleflight re-auth retry on `ErrAuthExpired`; status/token preservation on `ErrBrokerUnreachable`; `DebouncedSyncer` wiring. |
| **Phase 4** | **Master Order Stream (WebSocket)** | [`PHASE_04_MASTER_ORDER_STREAM.md`](PHASE_04_MASTER_ORDER_STREAM.md) | `internal/angelone/ws` wrapping `goangelone/orderstream` (`wss://tns.angelone.in/smart-order-update`), `SetProxyResolver(store)` TLS `CONNECT` proxy dialing, `AB05`/`AB03`/`AB02` terminal filtering, `ResolveToSymbol`, `OnReconnected` catch-up hook, `goleak` verification. |
| **Phase 5** | **Instrument Master Sync & Cache** | [`PHASE_05_INSTRUMENT_MASTER_SYNC.md`](PHASE_05_INSTRUMENT_MASTER_SYNC.md) | `SyncAngelOne` streaming `OpenAPIScripMaster.json`, retaining `NFO`/`BFO`/`MCX`/`CDS` + `NSE`/`BSE` `-EQ`/`-BE` equities, paise-to-Rupee `tick_size` conversion, `3*10^12` token offset, transactional prune on 100% parse, `UNNEST` 5k batch insert + `VACUUM ANALYZE`, `CanonicalContract.ToAngelOneSymbol` + `Cache` integration. |
| **Phase 6** | **Postback Webhook Ingestion** | [`PHASE_06_POSTBACK_WEBHOOK_INGESTION.md`](PHASE_06_POSTBACK_WEBHOOK_INGESTION.md) | `internal/angelone/callback` mounted in `AdaptiveRouter` (`uniqueorderid` + `filledshares` fingerprint), `?client_code=` / `X-ClientCode` and `orderid` follower correlation fallback, `IsTerminalStatus` filtering, HTTP `200` guarantee. |
| **Phase 7** | **Domain Proxy, Admin API & Frontend UI** | [`PHASE_07_ADMIN_API_AND_FRONTEND_UI.md`](PHASE_07_ADMIN_API_AND_FRONTEND_UI.md) | `domain/proxy.go` (`AngelOne` normalization), `httpapi/accounts.go` (`postAccount`, `patchAccount`, quota, proxy match, background sync), `BrokerLogo.tsx`, `AccountDetailDrawer.tsx`, `AccountQuotaPopover.tsx`, `AdminIPsPage.tsx`, `AdminUsersPage.tsx`, `AdminStatusPage.tsx`. |
| **Phase 8** | **Server Wiring, Periodic Docs & E2E** | [`PHASE_08_SCHEDULED_ROUTINES_AND_E2E.md`](PHASE_08_SCHEDULED_ROUTINES_AND_E2E.md) | `cmd/server/main.go` factories, renewer, multi-syncer, ticker, postback & `sync-instruments` CLI; mandatory `docs/CRON_AND_PERIODIC_ROUTINES.md` update; `N×N` cross-broker matrix tests (`kite`/`dhan`/`kotakneo`/`angelone`); `goleak`, frontend build, Podman integration tests & live paper smoke checklist. |

---

## 3. Mandatory Broker Integration Checklist Alignment

| Operational Area | Checklist Requirement | Angel One Implementation |
|---|---|---|
| **1. Instrument Master** | Streaming parse, transactional prune on 100% success, 5k `UNNEST`, `VACUUM ANALYZE`, 10k active F&O cache | `goangelone.ParseInstruments` stream, retain derivatives + `-EQ`/`-BE`, paise `tick_size` -> Rupees, `PruneInstrumentsByBroker("angelone")`, `CanonicalContract.ToAngelOneSymbol()`, `ResolveForBroker("angelone", ...)`. |
| **2. Auth & Tokens** | AES-GCM secrets, claim validation, daily renewer, `OnTokenRefreshed` eviction/restart | AES-256-GCM password + TOTP secret, `jwt.go` client code check, `06:00 AM IST` `singleflight` renewer, preserve tokens on `ErrBrokerUnreachable`, trigger `Evict` + ticker/worker restart. |
| **3. Broker Adapter** | Seam conformance (`broker.Broker`), `Registry`, static proxy, sentinel errors, decimal math | `internal/angelone.Broker` + `RESTClientFor` / `WithProxyURL` (`ForceAttemptHTTP2`), `!proxied` -> `ErrUnproxiedNotAllowed`, terminal RMS rejections, `shopspring/decimal`. |
| **4. Master Ticker** | `ticker.Factory`, terminal filtering, reverse lookup, reconnect catch-up | `ws.MasterTicker` wrapping `goangelone/orderstream` (`wss://tns.angelone.in/smart-order-update`), proxy-enabled dialer, `ResolveToSymbol`, `OnReconnected` -> `catchUp`. |
| **5. Postback Webhooks** | `AdaptiveRouter` zero-alloc fingerprint, 200 OK guarantee | Fingerprinted in `internal/callback/router.go` (`"uniqueorderid"` & `"filledshares"`), `?client_code=` / follower `orderid` correlation, 200 OK on non-terminal/unknown/full-queue. |
| **6. Recon & Drift** | `GetOrders` + `GetOrderHistory`, chronological timestamps, stuck order sweep, fail-fast drift | `GetOrders` + `OrderID`->`UniqueOrderID` history resolution, `models.BrokerTime` IST timestamps, fail fast with `domain.ErrBrokerUnreachable`. |
| **7. Portfolio Sync** | Normalized positions/holdings/margins, status transitions, debouncing | `Models` CF+Day position metrics, decimal holdings, `RMSLimit`, `DebouncedSyncer` (`500ms`), preserve `auth_status` on unreachable. |
| **8. Admin API & UI** | Whitelist enum, quotas, proxy match, `<ThemedSelect>`, `<BrokerLogo>` | `angelone` in `accounts.go`, `domain/proxy.go`, quota + broker IP limits UI, `AccountDetailDrawer`, `AdminIPsPage`, `AdminUsersPage`, `AdminStatusPage`. |
| **9. Documentation** | Maintain `docs/CRON_AND_PERIODIC_ROUTINES.md` | Update token renewer (`06:00 AM IST`), instrument sync (`05:00 AM IST`), bootstrap & ticker entries in same PR. |
