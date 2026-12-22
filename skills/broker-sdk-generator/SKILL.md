---
name: broker-sdk-generator
description: >
  Generates production-grade Golang SDKs for any financial broker or exchange API documentation,
  achieving 1:1 functional parity with modern broker architectures (auth lifecycle, orders, portfolio,
  quotes, margins, resilient WebSocket streaming) using strict 5-phase Test-Driven Development (TDD)
  and clean-room IP principles.
---

# Clean-Room Broker Go SDK Generator

Generates high-performance, idiomatic Go SDKs for target financial broker or exchange APIs. Enforces 1:1 functional parity with standard broker capabilities while strictly avoiding intellectual property or trademark infringement.

---

## 1. Clean-Room Intellectual Property Rules

> [!CAUTION]
> **Strict Clean-Room Policy**:
> - Never reuse proprietary trademarks, package names, or brand-specific identifiers (e.g., `Kite`, `Zerodha`, `gokiteconnect`, `kiteticker`, `FastGlue`).
> - Use standard, vendor-neutral financial domain nomenclature:
>   - Root package: `<broker>sdk` or `broker` (e.g. `shoonya`, `dhan`, `upstox`, `gokotakneo`)
>   - Client: `Client` or `BrokerClient`
>   - Streaming: `FeedClient`, `OrderStreamClient`, `Ticker`, or `MarketStream`
>   - Session: `AuthSession`, `UserSession`, `TradeSession`, `TokenExchange`
>   - Models: `Order`, `Trade`, `Position`, `Holding`, `Quote`, `MarketDepth`

---

## 2. 1:1 Functional Parity Requirements

Every generated broker SDK must support the 7 core domains:

```mermaid
flowchart TD
    subgraph Core SDK
        Client["*Client (HTTP Pipeline & Gateway State)"]
        Stream1["*FeedClient (Market Quotes WebSocket)"]
        Stream2["*OrderStreamClient (Order Lifecycle WebSocket)"]
    end

    subgraph Domain Capabilities
        Client --> Auth["1. Authentication & Session Lifecycle (Static/Dynamic)"]
        Client --> Orders["2. Order Execution & Auditing (Regular, AMO, SL)"]
        Client --> Portfolio["3. Positions, Demat Holdings & Account Limits"]
        Client --> Market["4. Market Quotes, LTP, Depth & Instrument Master"]
        Client --> Margins["5. Pre-Trade & Basket Margins"]
        Client --> Errors["6. Typed Error Envelopes & Sentinels"]
        Stream1 --> Ticks["7A. Live Quotes (Binary/JSON, Divider Scaling)"]
        Stream2 --> OrdersWS["7B. Real-Time Order Fills & Position Pushes"]
    end
```

See [PARITY_CHECKLIST.md](./resources/PARITY_CHECKLIST.md) for detailed capability audit.

---

## 3. Go Architectural & Idiomatic Standards

1. **Context Propagation**: Every network method MUST accept `ctx context.Context` as first parameter.
2. **Decimal Precision**: All monetary values, fees, and execution prices MUST use `github.com/shopspring/decimal.Decimal` (never `float64`).
3. **Transport Seam**: Expose `HTTPClient` interface in consumer package to enable testing fakes, rate limiters, and proxy rotation.
4. **Gateway Adaptability**:
   - **Static Gateways**: Fixed base URLs configured at instantiation.
   - **Dynamic Gateways**: Discover and rebind `BaseURL`, `FeedURL`, and `RTURL` dynamically from authentication responses.
5. **Flexible Serialization Pipeline**:
   - Standard JSON (`Content-Type: application/json`).
   - Standard Form-encoded (`Content-Type: application/x-www-form-urlencoded`).
   - Wrapped Form payloads (e.g., `jData=<url_encoded_json>` or `data=<url_encoded_json>`).
6. **Streaming Architecture (Single vs. Dual Socket)**:
   - Support both single multiplexed streams and dual independent streams (Quotes Feed + Order Events).
   - Supervisor loop with `atomic.Value` watchdog timer.
   - Exponential backoff with randomized jitter for reconnection.
   - Subscription cache with automatic resubscribe upon socket recovery.
   - Binary protocols: Little-endian or big-endian de-framing, struct decoding, exchange divider scaling.
7. **Modern Error Taxonomy**:
   - Typed `APIError` implementing `Unwrap() error`.
   - Sentinel errors (`ErrAuthExpired`, `ErrInsufficientFunds`, `ErrOrderNotModifiable`, `ErrInvalidInput`, `ErrBrokerUnavailable`) for clean `errors.Is(err, ...)` matching.
   - Resilient unmarshaling: Catch broker errors returned inside HTTP 200 responses.
8. **Explicit Endpoint Constants**:
   - Define all URIs as package-level constants in `endpoints.go` for IDE discoverability and automated parity verification.

---

## 4. 5-Phase Test-Driven Development (TDD) Lifecycle

> [!IMPORTANT]
> **Pure TDD Enforcement**:
> - Always define positive, negative, and edge cases in test files *before* implementing code.
> - Run tests to verify Red stage (compilation or assertion failures).
> - Implement minimal correct code to reach Green stage.
> - Refactor while keeping test suite green.
> - **Never fit tests to a buggy implementation**; tests represent the immutable API protocol.

```mermaid
flowchart LR
    P1["Phase 1: Foundation, Transport, Models & Errors"] --> P2["Phase 2: Auth Lifecycle & Gateway Discovery"]
    P2 --> P3["Phase 3: Order Execution & Audit Reports"]
    P3 --> P4["Phase 4: Portfolio, Limits & Market Data"]
    P4 --> P5["Phase 5: Streaming Tier (Quotes & Order Events)"]
```

### Phase 1: Foundation, Transport, Models & Error Taxonomy
- **TDD Tests First**: `models/time_test.go`, `errors_test.go`, `transport_test.go`.
- **Cases Tested**:
  - Positive: Broker error envelopes mapped to sentinels (`1004` -> `ErrInsufficientFunds`, `1006` -> `ErrOrderNotModifiable`).
  - Positive: Form-encoded or `jData` serialization with special character preservation.
  - Positive: Custom timestamp unmarshaling across broker date formats (slash, ISO8601, date-only).
  - Negative: HTML 502/504 fallback errors; error envelopes in HTTP 200 responses.
  - Edge Cases: Truncated JSON, zero-value prices, null timestamps.
- **Artifacts**: `models/time.go`, `models/models.go`, `errors.go`, `transport.go`, `client.go`, `endpoints.go`.

### Phase 2: Authentication & Session Lifecycle
- **TDD Tests First**: `auth_test.go`.
- **Cases Tested**:
  - Positive: Complete login handshake (OAuth redirect or 2-Step TOTP + MPIN).
  - Positive: Dynamic gateway rebinding (`BaseURL`, `FeedURL`, `RTURL`).
  - Positive: Automatic header injection on subsequent calls (`Auth`, `Sid`, API keys).
  - Negative: Invalid TOTP (401), invalid MPIN/password (401), expired session tokens.
  - Edge Cases: Input whitespace sanitization, URL scheme normalization.
- **Artifacts**: `auth.go`, `client.go` (session management).

### Phase 3: Order Execution & Audit Reports
- **TDD Tests First**: `orders_test.go`, `reports_test.go`.
- **Cases Tested**:
  - Positive: Place, modify, and cancel orders across products (CNC, MIS, NRML, MTF) and types (MKT, L, SL, SL-M).
  - Positive: Query order book, order history timeline, and trade book.
  - Negative: Insufficient margin rejection, order already executed/cancelled, invalid segment.
  - Edge Cases: Zero quantity validation, decimal precision preservation, empty books.
- **Artifacts**: `orders.go`, `reports.go`.

### Phase 4: Portfolio, Balances & Market Snapshots
- **TDD Tests First**: `portfolio_test.go`, `market_test.go`.
- **Cases Tested**:
  - Positive: Consolidated open positions, Demat custody holdings with calculated gain/loss.
  - Positive: Account limits and cash/collateral balances.
  - Positive: Multi-symbol quote snapshots with field filters (`all`, `ltp`, `ohlc`, `depth`).
  - Negative: Invalid symbol queries, unauthenticated calls.
  - Edge Cases: Negative cash/MTM balances, empty portfolio slices.
- **Artifacts**: `portfolio.go`, `market.go`.

### Phase 5: Dual / Single Real-Time Streaming Engines
- **TDD Tests First**: `feed/feed_test.go`, `orderstream/stream_test.go`.
- **Cases Tested**:
  - Positive: WebSocket connection and handshake (JSON frame or raw text string).
  - Positive: Binary packet de-framing (little-endian or big-endian, divider scaling).
  - Positive: Multi-packet batch de-framing without index out-of-bounds.
  - Positive: Real-time asynchronous order execution postbacks and position updates.
  - Negative: Corrupted binary headers, unexpected server disconnects.
  - Edge Cases: Watchdog inactivity timeouts, randomized exponential backoff with jitter, subscription cache recovery.
- **Artifacts**: `feed/` package, `orderstream/` package.

---

## 5. Verification & Parity Audit

After completing all 5 phases:
1. **Module Compilation & Linting**:
   ```sh
   cd <sdk_dir> && go mod tidy && go vet ./... && go build ./...
   ```
2. **Run Full Test Suite with Race Detection**:
   ```sh
   cd <sdk_dir> && go test -v -race ./...
   ```
3. **Audit Endpoint Parity Against Docs**:
   ```sh
   python3 skills/go-sdk-parity-builder/scripts/audit_parity.py --go-dir <sdk_dir>
   ```
4. **Compile Example Application**:
   ```sh
   go build -o /dev/null ./example/main.go
   ```
