# Phase 8: Server Wiring, Scheduled Routines & E2E Verification

This document specifies the final wiring in [`cmd/server/main.go`](../../../cmd/server/main.go), mandatory updates to [`docs/CRON_AND_PERIODIC_ROUTINES.md`](../../CRON_AND_PERIODIC_ROUTINES.md), and end-to-end verification gates.

---

## 1. Go Module & Build Hygiene

```sh
go get github.com/DragoHex/goangelone@v0.2.0
go mod tidy
```
- **Guard:** Confirm `go.mod` imports `github.com/DragoHex/goangelone v0.2.0` directly from GitHub with NO local `replace` rule and zero edits to vendored SDKs.

---

## 2. Server & CLI Wiring (`cmd/server/main.go`)

### 2.1 `sync-instruments` CLI & Boot Bootstrap
- Update `runSyncInstruments`: accept `--broker angelone` (alongside `all`, `dhan`, `kite`, `kotak`) and call `syncer.SyncAngelOne(ctx)`.
- Update startup bootstrap `EnsureBrokerInstrumentsSynced(ctx, []string{"dhan", "kite", "kotakneo", "angelone"}, ...)`.

### 2.2 `broker.Registry` Registration
```go
angeloneBrokerFactory := broker.FactoryFunc(func(ctx context.Context, acc broker.BrokerAccount) (broker.Broker, error) {
    var proxyCfg *goangelone.ProxyConfig
    if acc.ProxyHost != "" {
        proxyCfg = &goangelone.ProxyConfig{
            Scheme:       "https",
            Host:         acc.ProxyHost,
            Port:         acc.ProxyPort,
            ClientID:     acc.ProxyUsername,
            ClientSecret: acc.ProxyPassword,
        }
    }
    var sess *angelone.SessionJSON
    if acc.AccessToken != "" {
        sess, _ = angelone.DeserializeSession(acc.AccessToken)
    }
    return angelone.NewLiveBroker(acc.ApiKey, sess, proxyCfg, acc.IPAddress, instrumentCache)
})
brokerRegistry.Register("angelone", angeloneBrokerFactory)
brokerRegistry.Register("angel", angeloneBrokerFactory)
```

### 2.3 Renewer, Portfolio Syncer, Postback Router & Master Ticker
- **Token Renewer (`06:00 AM IST`):**
  ```go
  angeloneRenewer := angelone.NewRenewer(store, logger.With("component", "angelone_renewer"))
  angeloneRenewer.OnTokenRefreshed = func(refreshCtx context.Context, accountID uuid.UUID) error {
      evicter.Evict(accountID)
      return handleTokenRefreshed(refreshCtx, accountID, store, tickerManager, followerRegistrar, logger)
  }
  angeloneRenewer.Start(ctx)
  ```
- **Multi-Broker Portfolio Syncer:**
  Add `angeloneSyncer: &angelone.PortfolioSyncer{Store: store, Renewer: angeloneRenewer, OnTokenRefreshed: ...}` into `multiBrokerSyncer` (`case "angelone", "angel":`) wrapped by `DebouncedSyncer`.
- **Postback Router:**
  ```go
  angelonePostback := &angelonecallback.Handler{
      Accounts:        store,
      MasterFills:     masterFillQueue,
      FollowerUpdates: orderUpdateQueue,
      Resolver:        instrumentCache,
      Logger:          logger.With("component", "angelone_postback"),
  }
  postbackRouter.Register("angelone", angelonePostback)
  postbackRouter.Register("angel", angelonePostback)
  ```
- **Master WS Ticker Factory:**
  ```go
  angeloneTickerFactory := angelonews.NewMasterTickerFactory(masterFillQueue, instrumentCache, logger.With("component", "angelone_ticker"))
  angeloneTickerFactory.SetProxyResolver(store)
  tickerManager.RegisterFactory("angelone", angeloneTickerFactory)
  tickerManager.RegisterFactory("angel", angeloneTickerFactory)
  ```

---

## 3. Mandatory Scheduled Routines Documentation Update

Update [`docs/CRON_AND_PERIODIC_ROUTINES.md`](../../CRON_AND_PERIODIC_ROUTINES.md) **in the same commit**:
1. Add **Angel One Token Renewer** (`06:00:00 AM IST` daily, `internal/angelone/renewer.go`, `renewer.Start`).
2. Update **Instrument Master Daily Ingestion & Pruning** row (`05:00 AM IST`) to include Angel One (`SyncAngelOne`).
3. Update **Instrument Master Startup Bootstrap** row to include `angelone`.
4. Update **Master Ticker Streams** row to include `Angel One` (`orderstream`).

---

## 4. End-to-End Verification Plan

### 4.1 Automated Unit, Cross-Broker & Frontend Gates
```sh
# 1. Verify internal/engine remained completely untouched
git diff --stat internal/engine/

# 2. Fast Go suite (including goleak on WS ticker & worker pool, plus 4x4 instrument matrix)
go vet ./...
go test -v ./internal/angelone/... ./internal/instrument/... ./internal/callback/... ./internal/domain/... ./internal/httpapi/...
go test ./...

# 3. Frontend unit tests + production bundle
pnpm -C frontend test --run
pnpm -C frontend build
```

### 4.2 Podman Integration Tests
```sh
podman machine start
export DOCKER_HOST="unix://$(podman machine inspect --format '{{.ConnectionInfo.PodmanSocket.Path}}')"
export TESTCONTAINERS_RYUK_DISABLED=true
go test -tags integration ./...
```

### 4.3 Live Single-Account & Cross-Broker Smoke Verification
Before enabling multi-account production traffic, verify on a single live Angel One account (minimal lot / paper check):
1. **Static IP & Login:** Create account with whitelisted static proxy IP -> verify `accounts.auth_status == 'authenticated'`, AES-GCM encrypted password/TOTP, and RMS/positions/holdings populate cleanly.
2. **Instrument Sync & Cash/F&O Resolution:** Run `sync-instruments --broker angelone` -> confirm NFO/BFO/MCX + NSE/BSE `-EQ` rows load into DB and `Cache` (`tick_size` matches Kite `0.05`).
3. **WS Frame Shape Check:** Inspect live log output from `wss://tns.angelone.in/smart-order-update` on a real test order execution to confirm flat vs `orderData` envelope framing in production `v0.2.0`.
4. **Master/Follower Copy Permutations:** Verify Kite->AngelOne, Dhan->AngelOne, Kotak->AngelOne, AngelOne->Kite, AngelOne->Dhan, AngelOne->Kotak (`MARKET`, `LIMIT`, equity, NFO weekly, MCX lot sizing & expiry-day).
5. **Reconnect & `recon.Poller` Backstop:** Force WS drop on Angel One master -> confirm `OnReconnected` backfills via `GetOrders`; trigger stuck follower check -> confirm numeric `OrderID` resolves `UniqueOrderID` via `GetOrderHistory`.
