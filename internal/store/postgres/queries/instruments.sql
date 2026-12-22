-- name: UpsertInstrument :exec
INSERT INTO instruments (instrument_token, broker, exchange, tradingsymbol, lot_size, tick_size, segment, security_id, exchange_segment, expiry, refreshed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())
ON CONFLICT (instrument_token) DO UPDATE SET
  broker = EXCLUDED.broker, exchange = EXCLUDED.exchange, tradingsymbol = EXCLUDED.tradingsymbol,
  lot_size = EXCLUDED.lot_size, tick_size = EXCLUDED.tick_size,
  segment = EXCLUDED.segment, security_id = EXCLUDED.security_id,
  exchange_segment = EXCLUDED.exchange_segment, expiry = EXCLUDED.expiry, refreshed_at = now();

-- name: InstrumentLotSize :one
SELECT lot_size FROM instruments
WHERE (
    exchange = $1
    OR ($1 = 'NFO' AND exchange = 'NSE' AND (segment IN ('D', 'NFO', 'NSE_FNO') OR exchange_segment = 'NSE_FNO'))
    OR ($1 = 'NSE' AND exchange = 'NFO')
    OR ($1 = 'BFO' AND exchange = 'BSE' AND (segment IN ('D', 'BFO', 'BSE_FNO') OR exchange_segment = 'BSE_FNO'))
    OR ($1 = 'BSE' AND exchange = 'BFO')
) AND (tradingsymbol = $2 OR UPPER(tradingsymbol) = UPPER($2))
ORDER BY 
    CASE WHEN expiry >= CURRENT_DATE THEN 0 ELSE 1 END,
    expiry ASC NULLS LAST
LIMIT 1;

-- name: InstrumentSecurityID :one
SELECT 
    COALESCE(security_id, '')::text AS security_id,
    COALESCE(exchange_segment, '')::text AS exchange_segment,
    lot_size
FROM instruments
WHERE (
    exchange = $1
    OR ($1 = 'NFO' AND exchange = 'NSE' AND (segment IN ('D', 'NFO', 'NSE_FNO') OR exchange_segment = 'NSE_FNO'))
    OR ($1 = 'NSE' AND exchange = 'NFO')
    OR ($1 = 'BFO' AND exchange = 'BSE' AND (segment IN ('D', 'BFO', 'BSE_FNO') OR exchange_segment = 'BSE_FNO'))
    OR ($1 = 'BSE' AND exchange = 'BFO')
)
  AND (tradingsymbol = $2 OR UPPER(tradingsymbol) = UPPER($2))
  AND security_id IS NOT NULL AND security_id != ''
ORDER BY 
    CASE WHEN expiry >= CURRENT_DATE THEN 0 ELSE 1 END,
    expiry ASC NULLS LAST
LIMIT 1;

-- name: InstrumentSecurityIDByBroker :one
SELECT 
    COALESCE(security_id, '')::text AS security_id,
    COALESCE(exchange_segment, '')::text AS exchange_segment,
    lot_size
FROM instruments
WHERE broker = $1
  AND (
    exchange = $2
    OR ($2 = 'NFO' AND exchange = 'NSE' AND (segment IN ('D', 'NFO', 'NSE_FNO') OR exchange_segment = 'NSE_FNO'))
    OR ($2 = 'NSE' AND exchange = 'NFO')
    OR ($2 = 'BFO' AND exchange = 'BSE' AND (segment IN ('D', 'BFO', 'BSE_FNO') OR exchange_segment = 'BSE_FNO'))
    OR ($2 = 'BSE' AND exchange = 'BFO')
  )
  AND (tradingsymbol = $3 OR UPPER(tradingsymbol) = UPPER($3))
  AND security_id IS NOT NULL AND security_id != ''
ORDER BY 
    CASE WHEN expiry >= CURRENT_DATE THEN 0 ELSE 1 END,
    expiry ASC NULLS LAST
LIMIT 1;

-- name: InstrumentSymbolBySecurityIDByBroker :one
SELECT
    exchange,
    tradingsymbol,
    lot_size,
    COALESCE(tick_size, 0.05)::numeric(10,4) AS tick_size
FROM instruments
WHERE broker = $1
  AND UPPER(COALESCE(exchange_segment, '')) = UPPER($2)
  AND security_id = $3
ORDER BY
    CASE WHEN expiry >= CURRENT_DATE THEN 0 ELSE 1 END,
    expiry ASC NULLS LAST
LIMIT 1;

-- name: InstrumentSymbolBySecurityID :one
SELECT
    exchange,
    tradingsymbol,
    lot_size,
    COALESCE(tick_size, 0.05)::numeric(10,4) AS tick_size,
    broker
FROM instruments
WHERE UPPER(COALESCE(exchange_segment, '')) = UPPER($1)
  AND security_id = $2
ORDER BY
    CASE WHEN expiry >= CURRENT_DATE THEN 0 ELSE 1 END,
    expiry ASC NULLS LAST
LIMIT 1;

-- name: PruneInstrumentsByBroker :execrows
DELETE FROM instruments WHERE broker = $1;

-- name: ActiveFOInstrumentsForCache :many
WITH ranked AS (
    SELECT 
        broker,
        exchange,
        tradingsymbol,
        lot_size,
        tick_size,
        COALESCE(security_id, '')::text AS security_id,
        COALESCE(exchange_segment, '')::text AS exchange_segment,
        expiry,
        ROW_NUMBER() OVER (
            PARTITION BY broker
            ORDER BY
                CASE
                    WHEN tradingsymbol ~ '^(NIFTY|BANKNIFTY|FINNIFTY|MIDCPNIFTY|NIFTYNXT50|SENSEX|BANKEX|SENSEX50|CRUDEOIL|NATURALGAS|GOLD|SILVER)' THEN 0
                    ELSE 1
                END ASC,
                expiry ASC,
                tradingsymbol ASC
        ) AS rn
    FROM instruments
    WHERE expiry IS NOT NULL
      AND (
          exchange = ANY(ARRAY['NFO', 'BFO', 'MCX']::text[])
          OR exchange_segment = ANY(ARRAY['NSE_FNO', 'BSE_FNO', 'MCX_COMM']::text[])
      )
      AND expiry >= CURRENT_DATE
      AND (
          (expiry >= date_trunc('month', CURRENT_DATE) AND expiry < (date_trunc('month', CURRENT_DATE) + INTERVAL '1 month'))
          OR expiry <= (CURRENT_DATE + INTERVAL '21 days')
      )
)
SELECT
    broker,
    exchange,
    tradingsymbol,
    lot_size,
    tick_size,
    security_id,
    exchange_segment,
    expiry
FROM ranked
WHERE rn <= 4000
ORDER BY expiry ASC, tradingsymbol ASC;
