# Broker SDK Functional Parity Checklist

Use this checklist to ensure a generated broker Go SDK achieves 1:1 functional parity with target broker APIs without overfitting to any single broker architecture.

---

## 1. Gateway & Architecture Topology
- [ ] **Static vs. Dynamic Gateways**: Supports both pre-configured static base URLs and dynamically discovered endpoints (`BaseURL`, `FeedURL`, `RTURL`).
- [ ] **Thread-Safe Gateway Re-Binding**: Dynamic URL updates do not cause race conditions or leak pooled connections.
- [ ] **Transport Seam**: `HTTPClient` interface exposed to allow custom transports, proxy rotators, and mock testing.
- [ ] **URI Constants**: Package-level `endpoints.go` defining all routes for IDE discovery and automated auditing.

---

## 2. Authentication & Session Lifecycle
- [ ] **Interactive Consent**: Constructs web login redirect URL if broker uses OAuth/web consent.
- [ ] **Multi-Step Authentication**: Supports single-token exchanges or multi-step handshakes (e.g. TOTP + MPIN).
- [ ] **Cryptographic Signing**: Automatic signature/checksum generation (HMAC-SHA256, SHA256) where required.
- [ ] **Credential Injection**: Injects required authorization headers (`Authorization: Bearer <token>`, `Auth: <session>`, `Sid: <session_sid>`, custom API keys).
- [ ] **Session Refresh**: Method to renew expired sessions using refresh tokens.
- [ ] **Revocation / Logout**: Explicit methods to invalidate active tokens.
- [ ] **Account Profile**: Fetches user identity, broker account code, enabled exchanges, and segment permissions.

---

## 3. Order Execution & Auditing
- [ ] **Standard Orders**: Place market, limit, stop-loss, and stop-loss-market orders.
- [ ] **Extended Order Timing**: Supports After Market Orders (AMO) and immediate-or-cancel (IOC) validities.
- [ ] **Complex & Sliced Orders**: Supports bracket, cover, or iceberg slicing if supported by broker.
- [ ] **Modify Order**: Modifies price, trigger price, quantity, and validity of open orders.
- [ ] **Cancel Order**: Cancels pending or partially filled orders by ID.
- [ ] **Order Book**: Queries all active and completed orders for the trading session.
- [ ] **Order History**: Queries full state transition timelines for a specific order.
- [ ] **Trade Book**: Queries executed fills and trade allocations.
- [ ] **Client Tags / Idempotency**: Propagates custom order tags or client order IDs.

---

## 4. Portfolio, Custody & Balances
- [ ] **Intraday & Net Positions**: Differentiates net open positions from day-only trades with MTM and average prices.
- [ ] **Position Conversion**: Converts trade product types (e.g. Intraday MIS <-> Delivery CNC / Normal NRML).
- [ ] **Demat Holdings**: Lists long-term custody securities with average cost, current market value, and P&L.
- [ ] **Limits & Cash Balances**: Queries available cash, collateral, margin used, and segment allocations.
- [ ] **Pre-Trade Margins**: Calculates margin requirements for individual orders or multi-leg baskets.

---

## 5. Market Data & Instruments
- [ ] **Full Quote Snapshots**: Queries top 5x5 Level 2 market depth, OHLC, volume, and open interest.
- [ ] **Lightweight LTP**: Queries fast Last Traded Price for single or multiple symbols.
- [ ] **Field Filters**: Supports field filtering (e.g. `/all`, `/ltp`, `/ohlc`, `/depth`, `/circuit_limits`).
- [ ] **Historical Candle Bars**: Queries historical OHLCV data across minute, hour, and daily timeframes.
- [ ] **Master Instrument Catalog**: Downloads and streams contract master catalogs (CSV, JSON, or compressed).

---

## 6. Real-Time Streaming (WebSocket)
- [ ] **Architecture Adaptability**:
  - **Single Multiplexed Stream**: Quotes and order events down one socket.
  - **Dual Stream Tier**: Independent sockets for Market Quotes Feed and Order/Position Lifecycle.
- [ ] **Protocol Support**:
  - **Binary Protocols**: Little-endian / big-endian de-framing, packed structs, exchange divider scaling.
  - **JSON Protocols**: High-throughput text JSON frame demux.
- [ ] **Handshake Flexibility**: Supports JSON text handshakes or raw string handshakes.
- [ ] **Resilience**:
  - Active watchdog timer tracking last frame timestamp (`atomic.Value`).
  - Exponential backoff with randomized jitter on reconnection.
  - In-memory subscription cache with automatic resubscribe upon socket recovery.
  - Safe, non-blocking dispatch to event callbacks (`OnTick`, `OnOrderUpdate`, `OnPositionUpdate`, `OnError`).

---

## 7. Error Handling & Serialization
- [ ] **Resilient Deserialization**: Detects broker error envelopes returned with HTTP 200 OK.
- [ ] **Error Classification**: Maps status codes and error payloads to domain sentinels (`ErrAuthExpired`, `ErrInsufficientFunds`, `ErrOrderNotModifiable`, `ErrInvalidInput`, `ErrBrokerUnavailable`).
- [ ] **Go 1.13+ Unwrapping**: Implements `Unwrap() error` on `APIError` for `errors.Is` support.
- [ ] **Flexible Encoders**: Supports standard JSON, standard Form-URL-encoded, and wrapped forms (`jData=<url_encoded_json>`).
- [ ] **Flexible Timestamps**: Decodes non-standard broker datetime formats (slash, ISO8601, date-only) cleanly.
