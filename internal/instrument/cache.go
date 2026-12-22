package instrument

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"envoytrade/internal/domain"

	"github.com/shopspring/decimal"
)

// Store defines what the cache needs from the persistence layer.
type Store interface {
	ActiveFOInstrumentsForCache(ctx context.Context) ([]domain.Instrument, error)
	InstrumentLotSize(ctx context.Context, exchange, tradingsymbol string) (int, error)
	InstrumentSecurityID(ctx context.Context, exchange, tradingsymbol string) (string, string, int, error)
}

type tickSizeStore interface {
	InstrumentTickSize(ctx context.Context, exchange, tradingsymbol string) (decimal.Decimal, error)
}

type securityIDByBrokerStore interface {
	InstrumentSecurityIDByBroker(ctx context.Context, broker, exchange, tradingsymbol string) (string, string, int, error)
}

type symbolBySecurityIDByBrokerStore interface {
	InstrumentSymbolBySecurityIDByBroker(ctx context.Context, broker, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, error)
}

type symbolBySecurityIDStore interface {
	InstrumentSymbolBySecurityID(ctx context.Context, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, string, error)
}

// Info holds the cached metadata for a single instrument.
type Info struct {
	LotSize         int
	TickSize        decimal.Decimal
	SecurityID      string
	ExchangeSegment string
	Tradingsymbol   string
	Broker          string
}

// Cache provides a thread-safe, pre-allocated in-memory cache for instrument metadata.
type Cache struct {
	mu             sync.RWMutex
	capacity       int
	entries        map[string]Info   // key: "EXCHANGE:TRADINGSYMBOL"
	canonicalMap   map[string]Info   // key: "CANONICAL_KEY:TARGET_BROKER"
	revSec         map[string]string // key: "EXCHANGE_SEGMENT:SECURITY_ID" -> "EXCHANGE:TRADINGSYMBOL"
	revSecByBroker map[string]string // key: "BROKER:EXCHANGE_SEGMENT:SECURITY_ID" -> "EXCHANGE:TRADINGSYMBOL"
	store          Store
	logger         *slog.Logger
	lastAutoLoad   time.Time
}

// NewCache constructs a Cache with pre-allocated map capacity.
func NewCache(capacity int, store Store, logger *slog.Logger) *Cache {
	if capacity <= 0 {
		capacity = 20000
	}
	return &Cache{
		capacity:       capacity,
		entries:        make(map[string]Info, capacity),
		canonicalMap:   make(map[string]Info, capacity),
		revSec:         make(map[string]string, capacity),
		revSecByBroker: make(map[string]string, capacity),
		store:          store,
		logger:         logger,
	}
}

func (c *Cache) log() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	return slog.Default()
}

// AutoLoadActiveFO queries the database for active F&O instruments and populates the cache.
// It resets the cache without releasing the pre-allocated backing memory.
func (c *Cache) AutoLoadActiveFO(ctx context.Context) error {
	if c.store == nil {
		return errors.New("cache store is nil")
	}

	instruments, err := c.store.ActiveFOInstrumentsForCache(ctx)
	if err != nil {
		return fmt.Errorf("auto-load active fo: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	clear(c.entries)
	clear(c.revSec)
	clear(c.revSecByBroker)
	clear(c.canonicalMap)

	loaded := 0
	for _, inst := range instruments {
		if len(c.entries) >= c.capacity {
			c.log().Warn("instrument cache reached capacity limit during auto-load", "capacity", c.capacity)
			break
		}
		key := strings.ToUpper(strings.TrimSpace(inst.Exchange)) + ":" + strings.ToUpper(strings.TrimSpace(inst.Tradingsymbol))
		info := Info{
			LotSize:         inst.LotSize,
			TickSize:        inst.TickSize,
			SecurityID:      inst.SecurityID,
			ExchangeSegment: inst.ExchangeSegment,
			Tradingsymbol:   inst.Tradingsymbol,
			Broker:          inst.Broker,
		}

		// Always register reverse mapping for this security ID, even if another expiry already claimed the forward key
		if inst.ExchangeSegment != "" && inst.SecurityID != "" {
			revKey := strings.ToUpper(strings.TrimSpace(inst.ExchangeSegment)) + ":" + strings.TrimSpace(inst.SecurityID)
			c.revSec[revKey] = key
			if b := canonicalDBBroker(inst.Broker); b != "" {
				c.revSecByBroker[b+":"+revKey] = key
			}
		}

		// Register canonical cross-broker index
		if contract, err := ParseCanonicalContract(inst.Exchange, inst.Tradingsymbol); err == nil {
			brokerTag := canonicalDBBroker(inst.Broker)
			for _, k := range contract.LookupKeys() {
				bKey := k + ":" + brokerTag
				if existing, exists := c.canonicalMap[bKey]; !exists {
					c.canonicalMap[bKey] = info
				} else if existing.TickSize.Sign() <= 0 && info.TickSize.Sign() > 0 {
					existing.TickSize = info.TickSize
					c.canonicalMap[bKey] = existing
				}
			}
		}

		// Preserve nearest expiry: since ActiveFOInstrumentsForCache orders by expiry ASC,
		// do not overwrite if key already exists, except to upgrade TickSize from an
		// authoritative (>0 / kite) row when the earlier broker row had TickSize == 0.
		if existing, exists := c.entries[key]; exists {
			if info.TickSize.Sign() > 0 && (existing.TickSize.Sign() <= 0 || strings.EqualFold(info.Broker, "kite")) {
				existing.TickSize = info.TickSize
				c.entries[key] = existing
			}
			continue
		}

		c.entries[key] = info
		loaded++
	}

	c.lastAutoLoad = time.Now().In(domain.IST)
	c.log().Info("instrument cache auto-loaded", "loaded", loaded, "capacity", c.capacity)
	return nil
}

// ResolveLotSize resolves the canonical lot size for an (exchange, symbol).
// Hits return immediately via RLock; misses fall back to the store and cache the result.
func (c *Cache) ResolveLotSize(ctx context.Context, exchange, tradingsymbol string) (int, error) {
	ex := strings.ToUpper(strings.TrimSpace(exchange))
	sym := strings.ToUpper(strings.TrimSpace(tradingsymbol))
	if ex == "" || sym == "" {
		return 0, fmt.Errorf("%w: empty exchange or symbol", domain.ErrNotFound)
	}
	key := ex + ":" + sym

	// 1. Fast RLock check (with derivative alias check)
	c.mu.RLock()
	info, ok := c.entries[key]
	if !ok {
		if ex == "NFO" {
			info, ok = c.entries["NSE:"+sym]
		} else if ex == "NSE" {
			info, ok = c.entries["NFO:"+sym]
		} else if ex == "BFO" {
			info, ok = c.entries["BSE:"+sym]
		} else if ex == "BSE" {
			info, ok = c.entries["BFO:"+sym]
		} else if ex == "NCO" || ex == "NSE_COMM" {
			info, ok = c.entries["MCX:"+sym]
		} else if ex == "MCX" {
			info, ok = c.entries["NCO:"+sym]
		}
	}
	if !ok {
		if contract, err := ParseCanonicalContract(ex, sym); err == nil {
			c.enrichContractDay(&contract)
			for _, k := range contract.LookupKeys() {
				for _, b := range []string{"dhan", "kite", "kotak", "kotakneo", "angelone"} {
					if anyInfo, exists := c.canonicalMap[k+":"+b]; exists && anyInfo.LotSize > 0 {
						info = anyInfo
						ok = true
						break
					}
				}
				if ok {
					break
				}
			}
		}
	}
	c.mu.RUnlock()
	if ok {
		if info.LotSize <= 0 {
			return 0, domain.ErrNotFound
		}
		return info.LotSize, nil
	}

	// 2. Fall back to store
	if c.store == nil {
		return 0, domain.ErrNotFound
	}
	lotSize, err := c.store.InstrumentLotSize(ctx, ex, sym)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			c.mu.Lock()
			if len(c.entries) < c.capacity {
				c.entries[key] = Info{LotSize: 0}
			}
			c.mu.Unlock()
			return 0, domain.ErrNotFound
		}
		return 0, err
	}

	// 3. Cache the resolved lot size
	c.mu.Lock()
	if len(c.entries) < c.capacity {
		existing := c.entries[key]
		existing.LotSize = lotSize
		c.entries[key] = existing
	}
	c.mu.Unlock()

	return lotSize, nil
}

// ResolveTickSize resolves the authoritative tick size (> 0) for an (exchange, symbol).
// Hits return immediately via RLock; misses fall back to the store and cache the result.
func (c *Cache) ResolveTickSize(ctx context.Context, exchange, tradingsymbol string) (decimal.Decimal, error) {
	ex := strings.ToUpper(strings.TrimSpace(exchange))
	sym := strings.ToUpper(strings.TrimSpace(tradingsymbol))
	if ex == "" || sym == "" {
		return decimal.Zero, fmt.Errorf("%w: empty exchange or symbol", domain.ErrNotFound)
	}
	key := ex + ":" + sym

	c.mu.RLock()
	info, ok := c.lookupAliasLocked(ex, sym, key)
	if (!ok || info.TickSize.Sign() == 0) {
		if contract, err := ParseCanonicalContract(ex, sym); err == nil {
			c.enrichContractDay(&contract)
			for _, k := range contract.LookupKeys() {
				for _, b := range []string{"kite", "kotak", "kotakneo", "dhan", "angelone"} {
					if anyInfo, exists := c.canonicalMap[k+":"+b]; exists && anyInfo.TickSize.Sign() > 0 {
						info = anyInfo
						ok = true
						break
					}
				}
				if ok && info.TickSize.Sign() > 0 {
					break
				}
			}
		}
	}
	c.mu.RUnlock()

	if ok {
		if info.TickSize.Sign() < 0 {
			return decimal.Zero, domain.ErrNotFound
		}
		if info.TickSize.Sign() > 0 {
			return info.TickSize, nil
		}
	}

	tsStore, hasTickStore := c.store.(tickSizeStore)
	if !hasTickStore || c.store == nil {
		return decimal.Zero, domain.ErrNotFound
	}

	tickSize, err := tsStore.InstrumentTickSize(ctx, ex, sym)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			c.mu.Lock()
			if len(c.entries) < c.capacity {
				existing := c.entries[key]
				existing.TickSize = decimal.NewFromInt(-1)
				c.entries[key] = existing
			}
			c.mu.Unlock()
			return decimal.Zero, domain.ErrNotFound
		}
		return decimal.Zero, err
	}

	c.mu.Lock()
	if len(c.entries) < c.capacity {
		existing := c.entries[key]
		existing.TickSize = tickSize
		c.entries[key] = existing
	}
	c.mu.Unlock()

	return tickSize, nil
}

func (c *Cache) lookupAliasLocked(ex, sym, key string) (Info, bool) {
	if info, ok := c.entries[key]; ok {
		return info, true
	}
	switch ex {
	case "NFO":
		if info, ok := c.entries["NSE:"+sym]; ok {
			return info, true
		}
	case "NSE":
		if info, ok := c.entries["NFO:"+sym]; ok {
			return info, true
		}
	case "BFO":
		if info, ok := c.entries["BSE:"+sym]; ok {
			return info, true
		}
	case "BSE":
		if info, ok := c.entries["BFO:"+sym]; ok {
			return info, true
		}
	case "NCO", "NSE_COMM":
		if info, ok := c.entries["MCX:"+sym]; ok {
			return info, true
		}
	case "MCX":
		if info, ok := c.entries["NCO:"+sym]; ok {
			return info, true
		}
	}
	return Info{}, false
}

func isUsableForBroker(tb string, info Info) bool {
	switch tb {
	case "kite", "zerodha":
		return info.Tradingsymbol != ""
	case "kotak", "kotakneo":
		return info.Tradingsymbol != ""
	case "dhan":
		return info.SecurityID != ""
	case "angelone", "angel":
		return info.SecurityID != "" && info.Tradingsymbol != ""
	case "testbroker":
		return info.Tradingsymbol != ""
	case "":
		return info.SecurityID != "" || info.Tradingsymbol != ""
	default:
		return info.Tradingsymbol != "" || info.SecurityID != ""
	}
}

func defaultSegmentForBroker(tb, exchange string) string {
	ex := strings.ToUpper(strings.TrimSpace(exchange))
	switch tb {
	case "kotak", "kotakneo":
		switch ex {
		case "MCX", "MCX_FO", "MCX_COMM", "NCO", "NSE_COMM":
			return "mcx_fo"
		case "NFO", "NSE_FO", "NSE_FNO":
			return "nse_fo"
		case "BFO", "BSE_FO", "BSE_FNO":
			return "bse_fo"
		case "BSE", "BSE_CM":
			return "bse_cm"
		default:
			return "nse_cm"
		}
	case "kite", "zerodha":
		switch ex {
		case "MCX", "MCX_FO", "MCX_COMM", "NCO", "NSE_COMM":
			return "MCX"
		case "NFO", "NSE_FO", "NSE_FNO":
			return "NFO"
		case "BFO", "BSE_FO", "BSE_FNO":
			return "BFO"
		case "BSE", "BSE_CM":
			return "BSE"
		default:
			return "NSE"
		}
	case "dhan":
		switch ex {
		case "MCX", "MCX_FO", "MCX_COMM", "NCO", "NSE_COMM":
			return "MCX_COMM"
		case "NFO", "NSE_FO", "NSE_FNO":
			return "NSE_FNO"
		case "BFO", "BSE_FO", "BSE_FNO":
			return "BSE_FNO"
		case "BSE", "BSE_CM":
			return "BSE_EQ"
		default:
			return "NSE_EQ"
		}
	case "angelone", "angel":
		switch ex {
		case "MCX", "MCX_FO", "MCX_COMM", "NCO", "NSE_COMM":
			return "MCX"
		case "NFO", "NSE_FO", "NSE_FNO":
			return "NFO"
		case "BFO", "BSE_FO", "BSE_FNO":
			return "BFO"
		case "BSE", "BSE_CM":
			return "BSE"
		default:
			return "NSE"
		}
	default:
		return ex
	}
}

func (c *Cache) enrichContractDay(contract *CanonicalContract) {
	if contract.HasDay || contract.IsEquity {
		return
	}
	// Probe canonicalMap across known brokers for month key
	for _, k := range contract.LookupKeys() {
		for _, b := range []string{"dhan", "kotak", "kotakneo", "angelone", "kite"} {
			if info, exists := c.canonicalMap[k+":"+b]; exists && info.Tradingsymbol != "" {
				if parsed, err := ParseCanonicalContract(contract.Exchange, info.Tradingsymbol); err == nil && parsed.HasDay {
					contract.ExpiryDate = parsed.ExpiryDate
					contract.HasDay = true
					return
				}
			}
		}
	}
}

func canonicalDBBroker(tb string) string {
	switch strings.ToLower(strings.TrimSpace(tb)) {
	case "angel", "angelone":
		return "angelone"
	case "kotak", "kotakneo":
		return "kotakneo"
	case "zerodha", "kite":
		return "kite"
	default:
		return strings.ToLower(strings.TrimSpace(tb))
	}
}

func (c *Cache) lookupSecurityIDForBroker(ctx context.Context, targetBroker, exchange, sym string) (string, string, int, error) {
	dbBroker := canonicalDBBroker(targetBroker)
	if dbBroker != "" {
		if bs, ok := c.store.(securityIDByBrokerStore); ok {
			return bs.InstrumentSecurityIDByBroker(ctx, dbBroker, exchange, sym)
		}
	}
	return c.store.InstrumentSecurityID(ctx, exchange, sym)
}

func (c *Cache) lookupAliasForBrokerLocked(ex, sym, tb string) (Info, bool) {
	var aliasKey string
	switch ex {
	case "NFO":
		aliasKey = "NSE:" + sym
	case "NSE":
		aliasKey = "NFO:" + sym
	case "BFO":
		aliasKey = "BSE:" + sym
	case "BSE":
		aliasKey = "BFO:" + sym
	default:
		return Info{}, false
	}
	info, ok := c.entries[aliasKey]
	if !ok {
		return Info{}, false
	}
	if tb != "" && canonicalDBBroker(info.Broker) != canonicalDBBroker(tb) {
		return Info{}, false
	}
	if !isUsableForBroker(tb, info) {
		return Info{}, false
	}
	return info, true
}
// into the target broker's native parameters (ExchangeSegment, SecurityID, LotSize, TargetTradingsymbol).
func (c *Cache) ResolveForBroker(targetBroker, exchange, tradingsymbol string) (string, string, int, string, error) {
	ex := strings.ToUpper(strings.TrimSpace(exchange))
	rawSym := strings.TrimSpace(tradingsymbol)
	sym := strings.ToUpper(rawSym)
	tb := canonicalDBBroker(targetBroker)

	if ex == "" || sym == "" {
		return "", "", 0, "", fmt.Errorf("%w: empty exchange or symbol", domain.ErrNotFound)
	}

	key := ex + ":" + sym

	// 1. Direct in-memory check
	c.mu.RLock()
	info, ok := c.entries[key]
	if ok && (tb == "" || canonicalDBBroker(info.Broker) == tb) && isUsableForBroker(tb, info) {
		c.mu.RUnlock()
		exSeg := info.ExchangeSegment
		if exSeg == "" {
			exSeg = defaultSegmentForBroker(tb, ex)
		}
		return exSeg, info.SecurityID, info.LotSize, info.Tradingsymbol, nil
	}

	// 2. Canonical cross-broker in-memory lookup
	var fallbackLot int
	if contract, err := ParseCanonicalContract(ex, rawSym); err == nil {
		c.enrichContractDay(&contract)
		for _, k := range contract.LookupKeys() {
			canonKey := k + ":" + tb
			if cInfo, exists := c.canonicalMap[canonKey]; exists && isUsableForBroker(tb, cInfo) {
				c.mu.RUnlock()
				exSeg := cInfo.ExchangeSegment
				if exSeg == "" {
					exSeg = defaultSegmentForBroker(tb, ex)
				}
				return exSeg, cInfo.SecurityID, cInfo.LotSize, cInfo.Tradingsymbol, nil
			}
			for _, b := range []string{"dhan", "kite", "kotak", "kotakneo", "angelone"} {
				if anyInfo, exists := c.canonicalMap[k+":"+b]; exists && anyInfo.LotSize > 0 && fallbackLot == 0 {
					fallbackLot = anyInfo.LotSize
				}
			}
		}
	}

	// Secondary check for derivative aliases (e.g. NFO vs NSE, BFO vs BSE)
	if info, ok := c.lookupAliasForBrokerLocked(ex, sym, tb); ok {
		c.mu.RUnlock()
		return info.ExchangeSegment, info.SecurityID, info.LotSize, info.Tradingsymbol, nil
	}
	c.mu.RUnlock()

	// 3. Fall back to store if available
	if c.store != nil {
		// Try direct query (broker-scoped when supported)
		secID, exSeg, lot, err := c.lookupSecurityIDForBroker(context.Background(), tb, ex, rawSym)
		if err == nil && secID != "" && isUsableForBroker(tb, Info{SecurityID: secID, Tradingsymbol: rawSym}) {
			c.mu.Lock()
			if len(c.entries) < c.capacity {
				c.entries[key] = Info{
					LotSize:         lot,
					SecurityID:      secID,
					ExchangeSegment: exSeg,
					Tradingsymbol:   rawSym,
					Broker:          tb,
				}
				if exSeg != "" && secID != "" {
					revKey := strings.ToUpper(strings.TrimSpace(exSeg)) + ":" + strings.TrimSpace(secID)
					c.revSec[revKey] = key
					if dbB := canonicalDBBroker(tb); dbB != "" {
						c.revSecByBroker[dbB+":"+revKey] = key
					}
				}
			}
			c.mu.Unlock()
			if exSeg == "" {
				exSeg = defaultSegmentForBroker(tb, ex)
			}
			return exSeg, secID, lot, rawSym, nil
		}

		// Try canonical translated symbol query
		if contract, err := ParseCanonicalContract(ex, rawSym); err == nil {
			c.enrichContractDay(&contract)
			var altSym string
			if tb == "dhan" {
				altSym = contract.ToDhanSymbol()
			} else if tb == "kotak" || tb == "kotakneo" {
				altSym = contract.ToKotakSymbol()
			} else if tb == "kite" || tb == "zerodha" {
				altSym = contract.ToKiteSymbol()
			} else if tb == "angelone" {
				altSym = contract.ToAngelOneSymbol()
			}

			if altSym != "" {
				if tb == "kite" || tb == "zerodha" {
					lot := fallbackLot
					if lot <= 0 {
						lot, _ = c.store.InstrumentLotSize(context.Background(), ex, altSym)
					}
					if lot <= 0 && altSym != rawSym {
						lot, _ = c.store.InstrumentLotSize(context.Background(), ex, rawSym)
					}
					if lot <= 0 && contract.IsEquity {
						lot = 1
					}
					targetInfo := Info{
						LotSize:         lot,
						ExchangeSegment: defaultSegmentForBroker(tb, ex),
						Tradingsymbol:   altSym,
						Broker:          tb,
					}
					c.mu.Lock()
					if len(c.entries) < c.capacity {
						c.entries[key] = targetInfo
						for _, k := range contract.LookupKeys() {
							c.canonicalMap[k+":"+tb] = targetInfo
						}
					}
					c.mu.Unlock()
					return targetInfo.ExchangeSegment, "", lot, altSym, nil
				}

				if tb == "kotak" || tb == "kotakneo" {
					lot := fallbackLot
					if lot <= 0 {
						lot, _ = c.store.InstrumentLotSize(context.Background(), ex, altSym)
					}
					if lot <= 0 && altSym != rawSym {
						lot, _ = c.store.InstrumentLotSize(context.Background(), ex, rawSym)
					}
					if lot <= 0 && contract.IsEquity {
						lot = 1
					}
					targetInfo := Info{
						LotSize:         lot,
						ExchangeSegment: defaultSegmentForBroker(tb, ex),
						Tradingsymbol:   altSym,
						Broker:          tb,
					}
					c.mu.Lock()
					if len(c.entries) < c.capacity {
						c.entries[key] = targetInfo
						for _, k := range contract.LookupKeys() {
							c.canonicalMap[k+":"+tb] = targetInfo
						}
					}
					c.mu.Unlock()
					return targetInfo.ExchangeSegment, "", lot, altSym, nil
				}

				if tb == "dhan" || tb == "angelone" {
					secID, exSeg, lot, err := c.lookupSecurityIDForBroker(context.Background(), tb, ex, altSym)
					if err == nil && secID != "" {
						if exSeg == "" {
							exSeg = defaultSegmentForBroker(tb, ex)
						}
						c.mu.Lock()
						if len(c.entries) < c.capacity {
							targetInfo := Info{
								LotSize:         lot,
								SecurityID:      secID,
								ExchangeSegment: exSeg,
								Tradingsymbol:   altSym,
								Broker:          tb,
							}
							c.entries[key] = targetInfo
							for _, k := range contract.LookupKeys() {
								c.canonicalMap[k+":"+tb] = targetInfo
							}
						}
						c.mu.Unlock()
						return exSeg, secID, lot, altSym, nil
					}
				}
			}
		}
	} else {
		// Standalone algorithmic fallback (store is nil)
		if contract, err := ParseCanonicalContract(ex, rawSym); err == nil {
			c.enrichContractDay(&contract)
			if tb == "kotak" || tb == "kotakneo" {
				lot := fallbackLot
				if lot <= 0 && contract.IsEquity {
					lot = 1
				}
				return defaultSegmentForBroker(tb, ex), "", lot, contract.ToKotakSymbol(), nil
			}
			if tb == "kite" || tb == "zerodha" {
				lot := fallbackLot
				if lot <= 0 && contract.IsEquity {
					lot = 1
				}
				return defaultSegmentForBroker(tb, ex), "", lot, contract.ToKiteSymbol(), nil
			}
		}
	}

	return "", "", 0, "", fmt.Errorf("%w: %s:%s", domain.ErrNotFound, exchange, tradingsymbol)
}

// ResolveToSecurityID maps (exchange, tradingsymbol) to Dhan's (ExchangeSegment, SecurityID, lotSize).
func (c *Cache) ResolveToSecurityID(exchange, tradingsymbol string) (string, string, int, error) {
	exSeg, secID, lot, _, err := c.ResolveForBroker("dhan", exchange, tradingsymbol)
	return exSeg, secID, lot, err
}

// ResolveToSymbolForBroker maps a broker's (exchangeSegment, securityID) to canonical
// (exchange, tradingsymbol), checking the in-memory reverse cache first and falling back
// to Postgres on a miss (updating the cache on hit).
func (c *Cache) ResolveToSymbolForBroker(broker, exchangeSegment, securityID string) (string, string, error) {
	return c.resolveToSymbol(canonicalDBBroker(broker), exchangeSegment, securityID)
}

// ResolveToSymbol maps (exchangeSegment, securityID) to canonical (exchange, tradingsymbol),
// checking the in-memory reverse cache first and falling back to Postgres on a miss.
func (c *Cache) ResolveToSymbol(exchangeSegment, securityID string) (string, string, error) {
	return c.resolveToSymbol("", exchangeSegment, securityID)
}

func (c *Cache) resolveToSymbol(dbBroker, exchangeSegment, securityID string) (string, string, error) {
	seg := strings.ToUpper(strings.TrimSpace(exchangeSegment))
	secID := strings.TrimSpace(securityID)
	if seg == "" || secID == "" {
		return "", "", fmt.Errorf("%w: empty segment or securityId", domain.ErrNotFound)
	}

	revKey := seg + ":" + secID

	c.mu.RLock()
	var canonKey string
	var ok bool
	if dbBroker != "" {
		canonKey, ok = c.revSecByBroker[dbBroker+":"+revKey]
	} else {
		canonKey, ok = c.revSec[revKey]
	}
	if ok {
		ex, sym := c.symbolFromCanonKeyLocked(canonKey)
		c.mu.RUnlock()
		return ex, sym, nil
	}
	c.mu.RUnlock()

	if c.store == nil {
		return "", "", fmt.Errorf("%w: %s:%s", domain.ErrNotFound, exchangeSegment, securityID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var (
		ex, sym, foundBroker string
		lot                  int
		tick                 decimal.Decimal
		err                  error
		queried              bool
	)
	if dbBroker != "" {
		if bs, ok := c.store.(symbolBySecurityIDByBrokerStore); ok {
			queried = true
			foundBroker = dbBroker
			ex, sym, lot, tick, err = bs.InstrumentSymbolBySecurityIDByBroker(ctx, dbBroker, seg, secID)
		}
	}
	if !queried {
		if us, ok := c.store.(symbolBySecurityIDStore); ok {
			queried = true
			ex, sym, lot, tick, foundBroker, err = us.InstrumentSymbolBySecurityID(ctx, seg, secID)
		}
	}
	if !queried {
		return "", "", fmt.Errorf("%w: %s:%s", domain.ErrNotFound, exchangeSegment, securityID)
	}
	if err != nil {
		return "", "", fmt.Errorf("resolve symbol (%s:%s): %w", exchangeSegment, securityID, err)
	}

	ex = strings.ToUpper(strings.TrimSpace(ex))
	sym = strings.TrimSpace(sym)
	canonKey = ex + ":" + strings.ToUpper(sym)

	c.mu.Lock()
	if len(c.entries) < c.capacity {
		if _, exists := c.entries[canonKey]; !exists {
			c.entries[canonKey] = Info{
				LotSize:         lot,
				TickSize:        tick,
				SecurityID:      secID,
				ExchangeSegment: seg,
				Tradingsymbol:   sym,
				Broker:          foundBroker,
			}
		}
	}
	if len(c.revSec) < c.capacity {
		c.revSec[revKey] = canonKey
	}
	if b := canonicalDBBroker(foundBroker); b != "" && len(c.revSecByBroker) < c.capacity {
		c.revSecByBroker[b+":"+revKey] = canonKey
	}
	c.mu.Unlock()

	return ex, sym, nil
}

func (c *Cache) symbolFromCanonKeyLocked(canonKey string) (string, string) {
	parts := strings.SplitN(canonKey, ":", 2)
	if len(parts) != 2 {
		return "", ""
	}
	if info, ok := c.entries[canonKey]; ok && info.Tradingsymbol != "" {
		return parts[0], info.Tradingsymbol
	}
	return parts[0], parts[1]
}

// Count returns the number of currently cached instruments.
func (c *Cache) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// Size aliases Count for telemetry and status reporting.
func (c *Cache) Size() int {
	return c.Count()
}

// Capacity returns the maximum pre-allocated capacity of the cache.
func (c *Cache) Capacity() int {
	return c.capacity
}

// LastAutoLoad returns the timestamp of the last successful AutoLoadActiveFO.
func (c *Cache) LastAutoLoad() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastAutoLoad
}

