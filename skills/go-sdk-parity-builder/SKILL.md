---
name: go-sdk-parity-builder
description: >
  Specialized skill for analyzing existing reference Go SDKs, extracting architectural blueprints,
  and constructing production-grade Go SDKs for target APIs (brokers, exchanges, cloud services)
  with 1:1 functional parity, idiomatic error handling, context propagation, and streaming support.
---

# Go SDK Parity Builder Skill

Systematic methodology for analyzing reference Go SDKs and synthesizing production-ready client SDKs from target API documentation.

## When to Use
- Reverse-engineering an existing client/SDK to understand its core architecture.
- Porting broker/exchange/cloud APIs into Go with 1:1 functional parity.
- Designing high-performance API clients with both REST and WebSocket/streaming tiers.
- Auditing endpoint coverage and type safety between API documentation and Go client methods.

---

## The 4-Phase SDK Generation Workflow

```mermaid
flowchart LR
    Phase1["1. Blueprint Extraction (Analyze Ref SDK)"] --> Phase2["2. Target API Audit & Spec Mapping"]
    Phase2 --> Phase3["3. Code Generation (Scaffold & Implement)"]
    Phase3 --> Phase4["4. Parity & Resilience Verification"]
```

### Phase 1: Blueprint Extraction
When analyzing any reference Go SDK, extract the following 7 pillars:
1. **Client Ergonomics**: Constructor pattern (`New` with options vs setters), base URL routing, timeout defaults.
2. **HTTP Pipeline**: Seam interface (`HTTPClient`), connection pooling (`MaxIdleConnsPerHost`), keep-alives.
3. **Authentication Lifecycle**: OAuth/token exchange, signature/checksum schemes (SHA256, HMAC), automatic token injection, session refresh, revocation.
4. **Error Taxonomy**: Envelope structure, classification (`TokenException`, `OrderException`), HTTP code mapping, `errors.Is`/`errors.As` support.
5. **Streaming & WebSocket Engine**: Packet framing (binary vs JSON), connection watchdog, exponential backoff with jitter, subscription state recovery.
6. **Data Models & Custom Serialization**: Custom timestamp parsing (`json.Unmarshaler`), streaming parsers (CSV/NDJSON), nullable fields, decimal precision.
7. **Resource Architecture**: Flat vs nested services (`client.Orders.Place()` vs `client.PlaceOrder()`).

### Phase 2: Target API Audit & Spec Mapping
1. Compile full endpoint inventory from target API documentation / Swagger / Postman.
2. Cross-reference against reference SDK's functional categories:
   - Authentication & Profile
   - Order & Execution Management
   - Portfolio & Positions
   - Market Data (Snapshots & Depth)
   - Risk & Margins
   - Real-time Streaming
3. Mark any gaps, unsupported endpoints, or broker-specific quirks.

### Phase 3: Code Scaffolding Order
Always implement Go SDK components in dependency order:
```
1. models/ & types/   --> Request/response structs, enums, custom unmarshalers
2. errors/            --> Sentinel errors, API error envelopes, Unwrap()
3. transport/         --> HTTPClient interface, client wrapper, request encoder
4. client.go          --> Root Client struct, options, header injection
5. services/          --> Domain resource methods (Orders, Portfolio, etc.)
6. stream/            --> WebSocket ticker, packet demux, auto-reconnect
```

### Phase 4: Verification & Parity Audit
Run the parity auditor script (`scripts/audit_parity.py`) to verify:
- Every documented target API route has an equivalent Go method.
- Every network method accepts `context.Context` as first parameter.
- Methods return `(T, error)` standard tuples.

---

## Rules & Non-Negotiables
- **No Float for Money**: Always use `shopspring/decimal` for financial prices, ratios, and strike prices.
- **Context Everywhere**: Every blocking or network call must accept `context.Context`.
- **Worker Isolation**: In streaming/event dispatchers, slow listeners must never stall the socket reader loop.
- **Fail-Fast on Deserialization Errors**: Never ignore unmarshaling failures or return partially populated models without errors.
