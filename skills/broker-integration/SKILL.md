---
name: broker-integration
description: >
  End-to-end blueprint and battle-tested playbook for integrating a new broker adapter into EnvoyTrade
  (following Dhan and Kotak Neo learnings). Covers SDK pre-flight auditing, consumer-first seams,
  cross-broker instrument & MCX translation, auth/proxy/transport hardening, WS/postback/recon parity,
  and strict protection of the core copy-trade engine (`internal/engine`).
---

# Broker Integration Playbook

Mandatory workflow for adding or extending a broker in EnvoyTrade. Distilled from `dhan_integration` and `kotak_neo_integration` commits, [`docs/BROKER_INTEGRATION_CHECKLIST.md`](../../docs/BROKER_INTEGRATION_CHECKLIST.md), and [`docs/MASTER_TO_FOLLOWER_COPY_TRADE_FLOW_REVIEW.md`](../../docs/MASTER_TO_FOLLOWER_COPY_TRADE_FLOW_REVIEW.md).

---

## 0. Iron Rule: Protect `internal/engine`

[`internal/engine/engine.go`](../../internal/engine/engine.go) is **100% broker-agnostic**. Never add `if broker == "..."`, symbol translation, unit scaling, or broker SDK types inside `internal/engine`.

- Normalize everything (symbols, exchange segments, MCX unit↔lot scaling, timestamps to IST, empty-collection quirks, auth vs. unreachable errors) at the **ingestion boundary** (WS ticker / postback / recon) or **placement boundary** (`broker.Broker` adapter).
- Any unavoidable edit to `internal/engine` (e.g., optional seams like `LotSizeResolver`, `TickSizeResolver`, `WorkerChecker`, `FollowerRegistrar`, or `SnapToTick` on missing LIMIT price) affects **every broker** and requires explicit user inspection before merging.
- Preserve engine invariants:
  - `HandleMasterFill` must never do blocking broker/network I/O or global locking inside the follower fan-out loop.
  - Missing instrument lot sizes must return `(0, nil)` so `domain.SizeOrder` records `ReasonBadInstrument` per follower rather than aborting fan-out for all followers.
  - `follower_orders` rows with deterministic `IdempotencyTag` (`<= 20` chars) are bulk-inserted *before* `dispatcher.Dispatch`.

---

## 1. Phase 0: Pre-Flight SDK & API Audit (Before Writing Adapter Code)

Audit the Go SDK (`godhan`, `gokotakneo`, or new SDK via `broker-sdk-generator`) against these proven production failure modes before wiring EnvoyTrade:

| Check | Failure Seen in Dhan / Kotak | Required Fix at SDK / Adapter Layer |
|---|---|---|
| **WS Inactivity Watchdog** | `gokotakneo` 6s watchdog dropped idle sockets & ignored Ping frames | Handle Ping/Pong frames, send keep-alives, set watchdog >= 90s |
| **WS Order Payload Fields** | `OrderUpdate` omitted `trnsTp`, `prod`, `exSeg`, `prcTp`, `qty`, `tok`, `exOrdId` | Verify WS payload carries all fields needed to build `domain.MasterFill` |
| **WS Deterministic `Close()`** | Canceling ctx left blocking socket reads hanging on token refresh | Expose thread-safe `Close()` + verify zero leaks with `go.uber.org/goleak` |
| **WS Proxy Support** | `orderstream` constructor lacked proxy option; HTTPS WS proxy failed | Support static proxy URL in WS dialer / factory (`WithProxyURL`) |
| **HTTP/2 Forward Proxy** | Dhan gateway failed behind HTTP forward proxies without ALPN | Enable `ForceAttemptHTTP2: true` on proxy transport (`internal/dhan/client.go`) |
| **Timestamp Formats** | `BrokerTime` failed on `"02-Jan-2006 15:04:05"`; mixed UTC/naive times | Parse with `domain.ParseIST` and use `domain.NowIST()` everywhere |
| **Empty Book Responses** | Dhan `DH-1111` / `"no positions"`, Kotak `200002` returned as errors | Map empty-collection responses to empty slices `[]T{}` (not auth/sync errors) |
| **Float/Decimal JSON Shapes** | Dhan CSV float lot units; Kotak fractional holdings; `token` vs `access_token` | Parse numeric strings/floats safely into `decimal.Decimal`; test live payloads |
| **Session Restore State** | `SetSessionTokens` didn't set `authenticated = true` | Verify restoring DB `access_token` marks client authenticated |
| **Order Tag Constraints** | Brokers reject order tags > 20 chars or non-alphanumeric | Keep tags <= 20 alphanumeric chars (`domain.IdempotencyTag`, `domain.NewOrderTag`) |

---

## 2. Phased Integration Sequence

Follow [`docs/BROKER_INTEGRATION_CHECKLIST.md`](../../docs/BROKER_INTEGRATION_CHECKLIST.md) in dependency order:

### Phase 1: Auth, Encryption & Token Renewal (`internal/<broker>`, `internal/crypto`)
1. **Encrypted Secrets**: Encrypt passwords/MPIN/TOTP secrets via AES-256-GCM (`internal/crypto`); sanitize mobile numbers/inputs; never log plaintext credentials.
2. **Claim & Identity Validation**:
   - JWT brokers (like Dhan): parse JWT claims (`client_id`, `exp`) and reject mismatched `broker_user_id` on account create/patch (`internal/dhan/jwt.go`).
   - Session-login brokers (like Kotak 2-step TOTP+MPIN): serialize multi-field session tokens cleanly (`TradeSessionJSON`) and validate deserialization.
3. **Strict Error Separation**:
   - Map `401` / expired session / `DH-901` / `DH-906` → `domain.ErrAuthExpired`.
   - Map `502`/`503`/`504`, proxy tunnel errors, timeouts, or transient bridge errors (e.g. Kotak `300015`) → `domain.ErrBrokerUnreachable`.
   - **Never** wipe `access_token` or transition account `status = 'error'` on transient `ErrBrokerUnreachable` failures.
4. **Renewal Daemon & `OnTokenRefreshed` Wiring**:
   - Schedule in-process daily renewer (IST) and persist via `SetAccountAccessToken` (which atomically syncs `accounts.status` with `auth_status`).
   - On refresh, always fire: `accountPool.Evict(id)` → `tickerManager.RestartMaster(ctx, id)` (if master) → `followerRegistrar.RegisterFollower(ctx, id)` (if follower).
   - Register renewer in `cmd/server/main.go` and document in [`docs/CRON_AND_PERIODIC_ROUTINES.md`](../../docs/CRON_AND_PERIODIC_ROUTINES.md).

### Phase 2: Instrument Master Sync & Cross-Broker Cache (`internal/instrument`)
1. **Streaming Ingestion**: Stream CSV/JSON without loading full dumps into RAM. Only prune (`DELETE FROM instruments WHERE broker = $1`) inside a DB transaction **after 100% download + parse succeeds**.
2. **DB Storage**:
   - Tag every row `broker = '<broker>'`; skip plain cash equities to keep `instruments` compact.
   - Normalize derivative exchanges to canonical conventions during ingestion (e.g., Dhan `NSE`+segment `D` → `NFO`, `BSE`+`D` → `BFO`, `M` → `MCX_COMM`).
   - Batch insert in 5,000-row chunks via `UNNEST`, then run `VACUUM (ANALYZE) instruments`.
   - Register in `Syncer.StartDailyRoutine` (05:00 IST), `EnsureBrokerInstrumentsSynced`, and CLI `sync-instruments`.
3. **Universal Translation Barrier (`instrument.Cache`)**:
   - Pre-load active F&O (current month + 3 weeks) into bounded 10,000-entry `instrument.Cache` (`clear(map)` on reload), preserving nearest active expiry on duplicate symbols.
   - Implement/verify `ResolveForBroker` and `ResolveToSymbol` (reverse `exchange_segment:security_id -> exchange:tradingsymbol`) + `CanonicalContract` rules:
     - Exchange aliases (`NCO`/`NSE_COMM` ↔ `MCX`, `NFO` ↔ `NSE`, `BFO` ↔ `BSE`).
     - Cash equity suffixes (`-EQ` for Kotak `nse_cm`, stripped for Kite/Dhan).
     - MCX expiry-day enrichment (`Cache.enrichContractDay` for dayless Kite symbols vs exact-day Dhan/Kotak symbols).
     - `tick_size` preference: `ActiveFOInstrumentsForCache` / `InstrumentTickSize` prefer `broker = 'kite'` where other brokers omit/hardcode `tick_size`.

### Phase 3: Broker Adapter (`internal/<broker>/broker.go`)
1. Implement `broker.Broker` (`PlaceOrder`, `CancelOrder`, `GetPositions`, `GetOpenOrders`, `GetOrders`, `GetOrderHistory`) and register `broker.FactoryFunc` with `broker.Registry` in `cmd/server/main.go`.
2. **Mandatory Static Proxy Egress**: Fail with `domain.ErrUnproxiedNotAllowed` if unproxied placement is attempted; reuse persistent transports (`broker.RESTClientFor` / `DefaultTransportPool` or `ForceAttemptHTTP2: true` proxy client).
3. **Boundary Conversions**:
   - Translate canonical symbol/segment via `instrument.Cache.ResolveForBroker` (using security ID when required, or formatted trading symbol for name-based brokers like Kotak).
   - Convert quantities if broker uses non-lot units (e.g., Kotak MCX `ToMCXOrderUnits` on `PlaceOrder`, `NormalizeMCXQuantity` on `GetPositions`/`GetOrders`).
   - Normalize products (`CNC`/`MIS`/`NRML`), order types (`MARKET`/`LIMIT`/`SL`/`SL-M`), and terminal statuses (`COMPLETE`/`REJECTED`/`CANCELLED`).
   - Use `shopspring/decimal` for all price/qty/margin math.

### Phase 4: Master WS Ticker & Postback Webhooks
1. **Master Ticker (`internal/<broker>/ws`)**:
   - Implement `ticker.Factory` and register with `ticker.Manager`.
   - Prioritize reverse lookup via `ResolveToSymbol(segment, securityID)` before falling back to raw symbol parsing.
   - Normalize non-lot units (e.g., Kotak MCX) and timestamps (`ParseIST`), drop non-terminal statuses (`OPEN`/`TRIGGER PENDING`/`TRANSIT`), and emit `domain.MasterFill`.
   - **Mandatory Catch-Up Hook**: Invoke `catchUp(ctx)` (`reconciler.ReconcileMaster`) on `OnReconnected` so fills during WS downtime backfill automatically.
   - Verify clean shutdown with `go.uber.org/goleak`.
2. **Postback Webhooks (`internal/<broker>/callback` & `internal/callback/router.go`)**:
   - If broker supports HTTP webhooks, add zero-allocation byte signature to `fingerprintPayload` in `internal/callback/router.go` and register handler with `AdaptiveRouter`.
   - Verify per-account signature/checksum using `AccountLookup.AccountByBrokerUserID`.
   - Always return HTTP `200` except on malformed JSON (`400`) so brokers do not infinite-retry unknown/non-terminal/full-queue events.
   - **If broker has NO follower postbacks** (like Kotak Neo), explicitly rely on `recon.Poller.ReconcileFollower` and `GetFollowerOrderHistory` and document that cadence.

### Phase 5: Portfolio Sync & Reconciliation Parity
1. **Portfolio Syncer (`internal/<broker>/sync.go`)**:
   - Normalize `PositionSyncParam`, `HoldingSyncParam`, and `MarginSyncParam` (verify cash vs. collateral formulas on real payloads).
   - Wrap with `DebouncedSyncer` (`SyncTimeout: 20s`, `StaleAfter: 45s`, `SyncNow` for interactive actions).
   - On renewable/auth errors (e.g. `401`, or Kotak `300015`), trigger `Renewer.RenewAccount` + `OnTokenRefreshed` and retry once; do not wipe tokens on `ErrBrokerUnreachable`.
2. **Reconciliation (`internal/recon`)**:
   - Ensure `GetOrders` and `GetOrderHistory` return `OrderTimestamp` accurately — `Poller` stable-sorts chronologically (oldest first) so `BUY` entries always backfill before `SELL` exits (preventing naked shorting rejections).

### Phase 6: Admin API, Frontend UI & Periodic Docs
1. **HTTP API (`internal/httpapi`)**:
   - Whitelist lowercase broker name in `accounts.go` (`postAccount`, `patchAccount`), enforce `CheckAccountQuota`, verify `proxyIP.MatchesBroker(broker)`, and validate broker-specific credential shapes.
   - Run `RegisterFollower` with a detached timeout context (not HTTP `r.Context()`), log failures, and `Unregister` disabled/deleted followers.
2. **Frontend (`frontend/`)**: Add broker SVG logo, `AccountDetailDrawer` fields/validation (following `frontend/AGENTS.md` palette & `ThemedSelect` rules), and `domain.SanitizeAuthError` messages.
3. **Docs**: Update [`docs/CRON_AND_PERIODIC_ROUTINES.md`](../../docs/CRON_AND_PERIODIC_ROUTINES.md) in the same commit for any added daemon/routine.

---

## 3. Verification Gates (Must Pass Before Merge)

1. **Cross-Broker Matrix**: Test all `N×N` master↔follower permutations in `internal/instrument/cache_test.go` (equity, NFO/BFO, MCX expiry-day & unit conversion).
2. **Engine Isolation**: Verify zero broker-specific imports/branches in `internal/engine/`; run `go test ./internal/engine/... ./internal/worker/... ./internal/recon/...`.
3. **Adapter, WS & Leak Tests**: Run `go test ./internal/<broker>/... ./internal/callback/... ./internal/httpapi/...` (including `goleak` on WS ticker and worker pool).
4. **Full Suite & Integration**:
   ```sh
   go test ./... && go vet ./...
   pnpm -C frontend test --run && pnpm -C frontend build
   # Integration (Podman):
   export DOCKER_HOST="unix://$(podman machine inspect --format '{{.ConnectionInfo.PodmanSocket.Path}}')"
   export TESTCONTAINERS_RYUK_DISABLED=true
   go test -tags integration ./...
   ```
