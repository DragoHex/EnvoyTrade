# Positions & Square-Off API

Provides cluster-level and account-level portfolio square-off operations.

---

## 1. Group Square-Off

Flattens open positions across the entire trading cluster (the group's Master account and all linked Follower accounts).

### `POST /api/v1/groups/{group_id}/positions/square-off`

**Parameters**:
- `group_id` (path, UUID, required): The ID of the trading group.

**Request Body** (JSON, optional):
```json
{
  "symbols": ["CRUDEOIL17SEP26C10600", "CRUDEOIL17SEP26C10700"]
}
```
*Note: If `symbols` is omitted or empty, all open positions in the cluster are squared off.*

**Behavior**:
1. **Safety Pre-Check**: Cancels all open/pending limit orders across the master and all followers in the group to prevent post-liquidation fills.
2. **Flattening**: Reads live broker positions and places opposite `MARKET` counter-orders for each open contract.
   - Long positions (`qty > 0`) $\rightarrow$ `SELL`
   - Short positions (`qty < 0`) $\rightarrow$ `BUY`
   - Tag: `sqoff-m-...` (Master) or `sqoff-f-...` (Follower).
3. **Engine Decoupling**: Master square-off orders tagged with `sqoff-` are recognized by `engine.HandleMasterFill` and skipped from copy fan-out, avoiding double-execution.
4. **Portfolio Cache**: Re-syncs local database position cache for master and followers.

**Response** (`200 OK`):
```json
{
  "action": "square_off",
  "status": "completed",
  "group_id": "b0000000-0000-0000-0000-000000000001",
  "master_id": "f6e70723-b904-4427-83ee-a85771dee2e4",
  "followers_affected": 4,
  "cancelled_orders": 2,
  "positions_squared_off": 8,
  "orders": [
    {
      "account_id": "f6e70723-b904-4427-83ee-a85771dee2e4",
      "role": "master",
      "broker_order_id": "TB_ORD_101",
      "exchange": "MCX",
      "tradingsymbol": "CRUDEOIL17SEP26C10700",
      "product": "CNC",
      "side": "BUY",
      "quantity": 100,
      "status": "placed"
    }
  ],
  "errors": []
}
```

**Status Values**:
- `completed`: All positions and orders placed successfully.
- `partial`: At least one account experienced a broker error, but other accounts were processed (errors reported in `errors: [...]`).
- `empty`: No open positions found (clean no-op).

---

## 2. Single Account Square-Off

Flattens open positions strictly for one designated account. Master and peer followers are completely unaffected.

### `POST /api/v1/accounts/{account_id}/positions/square-off`

**Parameters**:
- `account_id` (path, UUID, required): The ID of the follower or master account.

**Request Body** (JSON, optional):
```json
{
  "symbols": ["NIFTY26OCTFUT"]
}
```

**Response** (`200 OK`):
```json
{
  "action": "square_off",
  "status": "completed",
  "account_id": "a5183e89-6cb2-4d32-91a2-6dc525570185",
  "role": "follower",
  "followers_affected": 1,
  "cancelled_orders": 0,
  "positions_squared_off": 1,
  "orders": [
    {
      "account_id": "a5183e89-6cb2-4d32-91a2-6dc525570185",
      "role": "follower",
      "broker_order_id": "TB_ORD_102",
      "exchange": "NFO",
      "tradingsymbol": "NIFTY26OCTFUT",
      "product": "NRML",
      "side": "SELL",
      "quantity": 75,
      "status": "placed"
    }
  ],
  "errors": []
}
```

---

## 3. Exit Single Open Position

Exits a single open `(instrument, product)` position from an account's expanded Open Positions table.

### `POST /api/v1/accounts/{account_id}/positions/exit`

**Parameters**:
- `account_id` (path, UUID, required): The ID of the master or follower account.

**Request Body** (JSON, required):
```json
{
  "instrument": "RELIANCE",
  "product": "MIS"
}
```
*Note: Both `instrument` and `product` are required non-empty strings. Product matching is broker-agnostic (`MIS` $\leftrightarrow$ `INTRADAY`, `NRML` $\leftrightarrow$ `MARGIN`, `CNC`, `MTF`), ensuring exiting `RELIANCE (MIS)` leaves `RELIANCE (CNC)` untouched.*

**Behavior**:
1. **Role Scope**:
   - **Follower account**: Exits strictly the matching `(instrument, product)` position on that designated follower account. Manual single-position exit is **permitted even when copy-trading is disabled (`enabled=false`)**. Master and peer followers are unaffected.
   - **Master account**: Exits the matching `(instrument, product)` position on the master account AND cascades concurrently to each **enabled** follower in the master's group using **Model B (Position-Capped `clone_factor` scaling)**: computes `SizeOrder(|masterExitedQty|, cloneFactor, lotSize, maxQtyPerOrder)` and caps at the follower's live same-direction position `min(scaledQty, |followerLiveQty|)` (leaving extra manual follower lots intact, never flipping short, and skipping disabled followers). Does not clear `has_imbalance` because other positions may remain drifted.
2. **Pre-Exit Safety**: Cancels pending open orders matching `(instrument, product)` on target account(s) before placing exit orders.
3. **Flattening**: Reads live broker positions and places opposite `MARKET` counter-orders (`SELL` for `qty > 0`, `BUY` for `qty < 0`) tagged `sqoff-m-...` / `sqoff-f-...` so `engine.HandleMasterFill` skips copy fan-out and avoids double execution.
4. **Portfolio Cache**: Syncs local database portfolio cache (`account_positions`, `account_margins`) for all affected accounts.

**Response** (`200 OK`):
```json
{
  "action": "position_exit",
  "status": "completed",
  "account_id": "a5183e89-6cb2-4d32-91a2-6dc525570185",
  "role": "follower",
  "followers_affected": 1,
  "cancelled_orders": 1,
  "positions_squared_off": 1,
  "orders": [
    {
      "account_id": "a5183e89-6cb2-4d32-91a2-6dc525570185",
      "role": "follower",
      "broker_order_id": "TB_ORD_103",
      "exchange": "NSE",
      "tradingsymbol": "RELIANCE",
      "product": "MIS",
      "side": "SELL",
      "quantity": 5,
      "status": "placed"
    }
  ],
  "errors": []
}
```

**Status Values**:
- `completed`: Matching position(s) and orders placed successfully.
- `partial`: At least one account/order experienced a broker error, while peer accounts were still processed (`errors: [...]`).
- `empty`: No matching non-zero open position found on target account(s) (portfolio cache synced).

---

## 4. Error Responses

- `400 Bad Request`: Invalid UUID format, malformed JSON body, missing `instrument` or `product`, or account lacks a required static proxy IP (`ErrUnproxiedNotAllowed` / `ErrIPRequired`).
- `401 Unauthorized`: Missing/invalid session cookie, or broker credentials/token expired (`ErrAuthExpired`).
- `404 Not Found`: Group or account ID does not exist (or is outside the authenticated user's tenant scope).
- `502 Bad Gateway`: Upstream broker API unreachable (`ErrBrokerUnreachable`).
