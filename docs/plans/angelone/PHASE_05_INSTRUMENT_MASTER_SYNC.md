# Phase 5: Instrument Master Sync & Unified Cross-Broker Cache

This document specifies Phase 5 of the Angel One SmartAPI integration across [`internal/instrument/`](../../../internal/instrument/).

---

## 1. Scope & Objective

Stream Angel One's security master JSON (`OpenAPIScripMaster.json`) into PostgreSQL transactionally without heap bloat, preserve the exact fields Angel One requires (`SymbolToken` + `TradingSymbol` for both derivatives and cash equities), normalize tick sizes and exchanges, and wire complete `N×N` cross-broker symbol translation in [`internal/instrument/cache.go`](../../../internal/instrument/cache.go) and [`internal/instrument/canonical.go`](../../../internal/instrument/canonical.go).

---

## 2. Streaming Ingestion (`internal/instrument/syncer.go`)

### 2.1 Zero-Bloat JSON Stream Parsing
- **URL:** `goangelone.DefaultScripMasterURL` (`https://margincalculator.angelbroking.com/OpenAPI_File/files/OpenAPIScripMaster.json`), overridable via `Syncer.SetAngelOneURL(url string)` for tests.
- **Parser:** Calls `goangelone.ParseInstruments(resp.Body)` (`v0.2.0` streams JSON array items directly from `io.Reader` via `json.NewDecoder`, never calling `io.ReadAll`).

### 2.2 Filtering & Retention Strategy (Critical vs. Dhan)
> [!IMPORTANT]
> Unlike Dhan (which places orders using `SecurityID` alone) or Kotak (which uses `TradingSymbol` alone), Angel One `PlaceOrder` **requires BOTH `SymbolToken` AND `TradingSymbol`** (e.g., `"3045"` and `"SBIN-EQ"`). Skipping NSE/BSE cash equities during Angel One sync would make equity copy-trading impossible without extra runtime API calls.

Filtering rules in `SyncAngelOne`:
- **Retain all active derivatives & commodities:** `exch_seg IN ("NFO", "BFO", "MCX", "CDS")` where `token != ""` and `symbol != ""`.
- **Retain NSE/BSE cash equities (`-EQ`, `-BE`):** `exch_seg IN ("NSE", "BSE")` where `strings.HasSuffix(symbol, "-EQ") || strings.HasSuffix(symbol, "-BE")` (~2,500 clean equity scrips, keeping DB compact by excluding ~100k+ bonds, indices, mutual funds, and illiquid series).

### 2.3 Normalization Rules
- **`InstrumentToken` Offset:** `3000000000000 + secIDInt` (`3 × 10^12` offset, collision-free against Kite `0`, Dhan `1 × 10^12`, Kotak `2 × 10^12`; fallback `3000000000000 + rowIndex` for non-numeric tokens).
- **`Broker`:** `"angelone"`.
- **`Exchange` / `ExchangeSegment`:** `strings.ToUpper(strings.TrimSpace(inst.ExchSeg))` -> `"NFO"`, `"BFO"`, `"MCX"`, `"CDS"`, `"NSE"`, `"BSE"`.
- **`SecurityID`:** `strings.TrimSpace(inst.Token)`.
- **`Tradingsymbol`:** `strings.ToUpper(strings.TrimSpace(inst.Symbol))` (e.g. `SBIN-EQ`, `NIFTY03NOV2621000PE`, `NIFTY26NOV26FUT`, `CRUDEOIL17NOV265000PE`).
- **`LotSize`:** `int(inst.ParsedLotSize())` (`v0.2.0` safely parses `"65.0"` -> `65`, defaulting `<= 0` to `1`).
- **`TickSize` (Paise -> Rupees):**
  - Angel One's `OpenAPIScripMaster.json` expresses `tick_size` in **paise** (e.g., `"5.000000"` = `₹0.05`, `"1.000000"` = `₹0.01`, `"25.000000"` = `₹0.25`).
  - Parse via `decimal.NewFromString(inst.TickSize)` and divide by `100` (`tick.Div(decimal.NewFromInt(100))`), clamping invalid/negative values to `0` so DB `tick_size` stays in Rupees consistently with Kite and Kotak.
  - Note: [`Store.InstrumentTickSize`](../../../internal/store/postgres/store.go) and `Cache.AutoLoadActiveFO` continue preferring `broker = 'kite'` when multiple brokers define tick size.
- **`Expiry`:** Parse SmartAPI `"02Jan2006"` / `"02JAN2006"` (`time.Parse("02Jan2006", ...)` with title-cased month, e.g., `"26NOV2026"` -> `"26Nov2026"`), `"02-Jan-2006"`, and `"2006-01-02"` fallback.

### 2.4 Transactional Safety & Maintenance
1. Only invoke `store.PruneInstrumentsByBroker(ctx, "angelone")` **after 100% of HTTP stream parsing succeeds and `len(instruments) > 0`**.
2. Chunked `store.BatchInsertInstruments` in batches of `5,000` rows (`UNNEST`).
3. Execute `store.VacuumInstruments(ctx)` (`VACUUM (ANALYZE) instruments`).
4. Register `"angelone"` across:
   - `Syncer.SyncBroker(ctx, broker, onComplete)` (`b == "all" || b == "angelone" || b == "angel"`)
   - `Syncer.EnsureBrokerInstrumentsSynced` (adds `"angelone"` to bootstrap broker list in `cmd/server/main.go`)
   - `Syncer.StartDailyRoutine` (`05:00 AM IST` daily run + `instrumentCache.AutoLoadActiveFO`)

---

## 3. Cross-Broker Canonical Translation (`canonical.go` & `cache.go`)

### 3.1 `CanonicalContract.ToAngelOneSymbol()`
Add `ToAngelOneSymbol()` on `CanonicalContract`:
- **Equity (`NSE`/`BSE`):** `c.Underlying + "-EQ"` (matches `"SBIN-EQ"`).
- **Option with exact expiry day:** `fmt.Sprintf("%s%02d%s%s%s%s", c.Underlying, c.ExpiryDate.Day(), monthStr, yyStr, c.Strike.String(), c.OptionType)` (e.g., `NIFTY03NOV2621000PE`, `CRUDEOIL17NOV265000PE`).
- **Option without day (monthly fallback):** `fmt.Sprintf("%s%s%s%s%s", c.Underlying, yyStr, monthStr, c.Strike.String(), c.OptionType)` (note: `AutoLoadActiveFO` also registers month-level `canonicalMap` keys for Angel One rows that include `DD`, so month-only Kite master signals like `NIFTY26NOV24000CE` hit Angel One's exact-day entry `NIFTY26NOV2624000CE:angelone` in RAM!).
- **Future with exact day / monthly:** `fmt.Sprintf("%s%02d%s%sFUT", ...)` or `fmt.Sprintf("%s%s%sFUT", ...)`.

Verify `ParseCanonicalContract(exchange, symbol)` parses all Angel One shapes cleanly (`NIFTY03NOV2621000PE` -> `reKotakMCXOption`, `CRUDEOIL17NOV265000PE`, `SBIN-EQ` -> Equity, futures `DDMMMYYFUT`).

### 3.2 `Cache` Extensions (`internal/instrument/cache.go`)
1. `isUsableForBroker("angelone", info)` (and `"angel"` alias): requires **both** `info.SecurityID != "" && info.Tradingsymbol != ""`.
2. `defaultSegmentForBroker("angelone", exchange)`: maps `NFO`/`NSE_FNO`->`NFO`, `BFO`/`BSE_FNO`->`BFO`, `MCX`/`MCX_COMM`/`NCO`->`MCX`, `BSE`/`BSE_CM`->`BSE`, else `NSE`.
3. Include `"angelone"` alongside `"dhan"`, `"kite"`, `"kotak"`, `"kotakneo"` in:
   - `ResolveLotSize` canonical fallback probe list
   - `ResolveTickSize` canonical fallback probe list (`kite` still first)
   - `enrichContractDay` probe list (extract exact expiry day from Angel One symbols when Kite omits it)
   - `ResolveForBroker` DB fallback branch (`tb == "angelone"`): query `store.InstrumentSecurityID(ctx, ex, contract.ToAngelOneSymbol())` -> populate `entries` & `canonicalMap` with `(exSeg, secID, lot, altSym)`.
   - Verify `revSec` (`"EXCH_SEG:TOKEN"`) has zero collision: Kite sets empty `SecurityID`, Dhan uses `NSE_FNO`/`MCX_COMM`, Kotak uses `NSE_FO`/`MCX_FO`, Angel One uses `NFO`/`BFO`/`MCX`/`NSE`/`BSE`. (Optionally guard `c.revSec` or scope broker-specific lookups cleanly in `AutoLoadActiveFO` if future brokers share uppercase segment strings.)

---

## 4. Deliverables

- [`internal/instrument/syncer.go`](../../../internal/instrument/syncer.go): `SyncAngelOne`, `SetAngelOneURL`, `SyncBroker`, `EnsureBrokerInstrumentsSynced`, `StartDailyRoutine`.
- [`internal/instrument/canonical.go`](../../../internal/instrument/canonical.go): `ToAngelOneSymbol()`, full Angel One parse verification.
- [`internal/instrument/cache.go`](../../../internal/instrument/cache.go): `angelone` usability, segment defaults, DB fallback, and `canonicalMap` probes.
- [`internal/instrument/syncer_test.go`](../../../internal/instrument/syncer_test.go), [`canonical_test.go`](../../../internal/instrument/canonical_test.go), [`cache_test.go`](../../../internal/instrument/cache_test.go): full `4×4` cross-broker permutation tests.

---

## 5. TDD Test Matrix

| Test Case | Scenario | Expected Behavior |
|---|---|---|
| `TestSyncAngelOne_StreamAndFilter` | Mix of NFO, BFO, MCX, `-EQ`, bonds/MF/index | Retains derivatives + `-EQ`/`-BE`; drops non-EQ cash noise; `tick_size` converted from paise `"5.000000"` -> `0.05`. |
| `TestSyncAngelOne_FailureIsolation` | HTTP 500 or truncated JSON mid-stream | Fails with error; `PruneInstrumentsByBroker` is NOT called. |
| `TestSyncAngelOne_ChunkingAndVacuum` | > 10,000 valid contracts | Inserts in 5,000-row batches; calls `VacuumInstruments`. |
| `TestCanonical_AngelOneSymbols` | Weekly NFO, monthly NFO, MCX futures/options, `SBIN-EQ` | Lossless round-trip across Kite <-> Dhan <-> Kotak <-> Angel One (`NIFTY03NOV2621000PE` <-> `NIFTY26N0321000PE` <-> `NIFTY-03Nov2026-21000-PE`). |
| `TestCache_CrossBrokerMatrix_4x4` | All master -> follower combinations with Angel One | Resolves `ExchangeSegment`, `SecurityID`, `Tradingsymbol`, `LotSize` accurately for equity, NFO, BFO, and MCX. |
| `TestCache_ReverseResolveToSymbol` | `NFO:53376`, `NSE:3045` | `ResolveToSymbol` returns `("NFO", "NIFTY03NOV2621000PE")` / `("NSE", "SBIN-EQ")`. |
