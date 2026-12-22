package instrument

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/domain"

	"github.com/shopspring/decimal"
)

type reverseLookupFakeStore struct {
	mu               sync.Mutex
	autoLoadRows     []domain.Instrument
	byBrokerFn       func(ctx context.Context, broker, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, error)
	unscopedFn       func(ctx context.Context, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, string, error)
	byBrokerCalls    atomic.Int32
	unscopedCalls    atomic.Int32
}

func (f *reverseLookupFakeStore) ActiveFOInstrumentsForCache(ctx context.Context) ([]domain.Instrument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.Instrument(nil), f.autoLoadRows...), nil
}

func (f *reverseLookupFakeStore) InstrumentLotSize(ctx context.Context, exchange, tradingsymbol string) (int, error) {
	return 0, domain.ErrNotFound
}

func (f *reverseLookupFakeStore) InstrumentSecurityID(ctx context.Context, exchange, tradingsymbol string) (string, string, int, error) {
	return "", "", 0, domain.ErrNotFound
}

func (f *reverseLookupFakeStore) InstrumentSymbolBySecurityIDByBroker(ctx context.Context, broker, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, error) {
	f.byBrokerCalls.Add(1)
	if f.byBrokerFn != nil {
		return f.byBrokerFn(ctx, broker, exchangeSegment, securityID)
	}
	return "", "", 0, decimal.Zero, domain.ErrNotFound
}

func (f *reverseLookupFakeStore) InstrumentSymbolBySecurityID(ctx context.Context, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, string, error) {
	f.unscopedCalls.Add(1)
	if f.unscopedFn != nil {
		return f.unscopedFn(ctx, exchangeSegment, securityID)
	}
	return "", "", 0, decimal.Zero, "", domain.ErrNotFound
}

func TestResolveToSymbolForBroker_CacheHitSkipsDB(t *testing.T) {
	store := &reverseLookupFakeStore{
		autoLoadRows: []domain.Instrument{
			{
				Broker:          "dhan",
				Exchange:        "NFO",
				Tradingsymbol:   "NIFTY-Dec2026-25700-PE",
				LotSize:         65,
				SecurityID:      "55501",
				ExchangeSegment: "NSE_FNO",
			},
		},
	}
	cache := NewCache(100, store, nil)
	if err := cache.AutoLoadActiveFO(context.Background()); err != nil {
		t.Fatalf("AutoLoadActiveFO: %v", err)
	}

	ex, sym, err := cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "55501")
	if err != nil {
		t.Fatalf("ResolveToSymbolForBroker error = %v", err)
	}
	if ex != "NFO" || sym != "NIFTY-Dec2026-25700-PE" {
		t.Errorf("got (%q, %q), want (NFO, NIFTY-Dec2026-25700-PE)", ex, sym)
	}
	if got := store.byBrokerCalls.Load(); got != 0 {
		t.Errorf("expected 0 DB calls on warm cache hit, got %d", got)
	}
}

func TestResolveToSymbolForBroker_CacheMissQueriesDBAndPopulatesCache(t *testing.T) {
	store := &reverseLookupFakeStore{
		byBrokerFn: func(_ context.Context, broker, seg, secID string) (string, string, int, decimal.Decimal, error) {
			if broker == "dhan" && seg == "NSE_FNO" && secID == "147951" {
				return "NFO", "TMPV-Dec2026-270-CE", 1600, decimal.RequireFromString("0.05"), nil
			}
			return "", "", 0, decimal.Zero, domain.ErrNotFound
		},
	}
	cache := NewCache(100, store, nil)

	// 1st call: cold cache -> DB hit
	ex, sym, err := cache.ResolveToSymbolForBroker("dhan", "nse_fno", "147951")
	if err != nil {
		t.Fatalf("1st ResolveToSymbolForBroker error = %v", err)
	}
	if ex != "NFO" || sym != "TMPV-Dec2026-270-CE" {
		t.Errorf("1st call got (%q, %q), want (NFO, TMPV-Dec2026-270-CE)", ex, sym)
	}
	if got := store.byBrokerCalls.Load(); got != 1 {
		t.Fatalf("expected 1 DB call after cold miss, got %d", got)
	}

	// 2nd call: must hit in-memory cache without querying DB again
	ex, sym, err = cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "147951")
	if err != nil {
		t.Fatalf("2nd ResolveToSymbolForBroker error = %v", err)
	}
	if ex != "NFO" || sym != "TMPV-Dec2026-270-CE" {
		t.Errorf("2nd call got (%q, %q), want (NFO, TMPV-Dec2026-270-CE)", ex, sym)
	}
	if got := store.byBrokerCalls.Load(); got != 1 {
		t.Errorf("expected still 1 DB call after cache write-back, got %d", got)
	}
}

func TestResolveToSymbolForBroker_BrokerIsolationAndAliasNormalization(t *testing.T) {
	store := &reverseLookupFakeStore{
		byBrokerFn: func(_ context.Context, broker, seg, secID string) (string, string, int, decimal.Decimal, error) {
			if seg == "MCX_COMM" && secID == "999" {
				switch broker {
				case "dhan":
					return "MCX", "GOLDM-FUT-DHAN", 1, decimal.RequireFromString("1"), nil
				case "kotakneo":
					return "MCX", "GOLDM-FUT-KOTAK", 1, decimal.RequireFromString("1"), nil
				}
			}
			return "", "", 0, decimal.Zero, domain.ErrNotFound
		},
	}
	cache := NewCache(100, store, nil)

	ex1, sym1, err := cache.ResolveToSymbolForBroker("dhan", "MCX_COMM", "999")
	if err != nil || ex1 != "MCX" || sym1 != "GOLDM-FUT-DHAN" {
		t.Fatalf("dhan lookup = (%q,%q,%v)", ex1, sym1, err)
	}
	ex2, sym2, err := cache.ResolveToSymbolForBroker("kotak", "MCX_COMM", "999")
	if err != nil || ex2 != "MCX" || sym2 != "GOLDM-FUT-KOTAK" {
		t.Fatalf("kotak alias lookup = (%q,%q,%v)", ex2, sym2, err)
	}

	// Verify cached values remain isolated per broker
	_, sym1Again, err := cache.ResolveToSymbolForBroker("dhan", "MCX_COMM", "999")
	if err != nil || sym1Again != "GOLDM-FUT-DHAN" {
		t.Errorf("dhan cached value polluted: %q (%v)", sym1Again, err)
	}
	_, sym2Again, err := cache.ResolveToSymbolForBroker("kotakneo", "MCX_COMM", "999")
	if err != nil || sym2Again != "GOLDM-FUT-KOTAK" {
		t.Errorf("kotakneo cached value polluted: %q (%v)", sym2Again, err)
	}
	if got := store.byBrokerCalls.Load(); got != 2 {
		t.Errorf("expected 2 DB calls total (1 per broker), got %d", got)
	}
}

func TestResolveToSymbol_UnscopedFallbackUpdatesCache(t *testing.T) {
	store := &reverseLookupFakeStore{
		unscopedFn: func(_ context.Context, seg, secID string) (string, string, int, decimal.Decimal, string, error) {
			if seg == "NSE_FNO" && secID == "103598" {
				return "NFO", "DIVISLAB-Dec2026-12800-CE", 100, decimal.RequireFromString("0.05"), "dhan", nil
			}
			return "", "", 0, decimal.Zero, "", domain.ErrNotFound
		},
	}
	cache := NewCache(100, store, nil)

	ex, sym, err := cache.ResolveToSymbol("NSE_FNO", "103598")
	if err != nil || ex != "NFO" || sym != "DIVISLAB-Dec2026-12800-CE" {
		t.Fatalf("1st ResolveToSymbol = (%q,%q,%v)", ex, sym, err)
	}
	ex, sym, err = cache.ResolveToSymbol("NSE_FNO", "103598")
	if err != nil || ex != "NFO" || sym != "DIVISLAB-Dec2026-12800-CE" {
		t.Fatalf("2nd ResolveToSymbol = (%q,%q,%v)", ex, sym, err)
	}
	if got := store.unscopedCalls.Load(); got != 1 {
		t.Errorf("expected 1 unscoped DB call, got %d", got)
	}
}

func TestResolveToSymbolForBroker_NegativeAndErrorCases(t *testing.T) {
	t.Run("Empty inputs return ErrNotFound without querying DB", func(t *testing.T) {
		store := &reverseLookupFakeStore{}
		cache := NewCache(100, store, nil)

		for _, tc := range [][2]string{{"", "147951"}, {"NSE_FNO", ""}, {"   ", "  "}} {
			if _, _, err := cache.ResolveToSymbolForBroker("dhan", tc[0], tc[1]); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("(%q,%q) error = %v, want ErrNotFound", tc[0], tc[1], err)
			}
		}
		if got := store.byBrokerCalls.Load(); got != 0 {
			t.Errorf("expected 0 DB calls on invalid input, got %d", got)
		}
	})

	t.Run("Nil store returns ErrNotFound", func(t *testing.T) {
		cache := NewCache(100, nil, nil)
		if _, _, err := cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "147951"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("error = %v, want ErrNotFound", err)
		}
	})

	t.Run("DB ErrNotFound is not cached", func(t *testing.T) {
		store := &reverseLookupFakeStore{}
		cache := NewCache(100, store, nil)

		if _, _, err := cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "999999"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
		if _, _, err := cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "999999"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
		if got := store.byBrokerCalls.Load(); got != 2 {
			t.Errorf("expected 2 DB calls (misses not cached), got %d", got)
		}
	})

	t.Run("DB transient error propagates wrapped", func(t *testing.T) {
		store := &reverseLookupFakeStore{
			byBrokerFn: func(_ context.Context, _, _, _ string) (string, string, int, decimal.Decimal, error) {
				return "", "", 0, decimal.Zero, context.DeadlineExceeded
			},
		}
		cache := NewCache(100, store, nil)

		_, _, err := cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "147951")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected wrapped DeadlineExceeded, got %v", err)
		}
	})
}

func TestResolveToSymbolForBroker_EdgeCasesCapacityAndConcurrency(t *testing.T) {
	t.Run("Full capacity cache still returns DB result without growing past capacity", func(t *testing.T) {
		store := &reverseLookupFakeStore{
			autoLoadRows: []domain.Instrument{
				{
					Broker:          "dhan",
					Exchange:        "NFO",
					Tradingsymbol:   "EXISTING-1",
					LotSize:         50,
					SecurityID:      "111",
					ExchangeSegment: "NSE_FNO",
				},
			},
			byBrokerFn: func(_ context.Context, _, seg, secID string) (string, string, int, decimal.Decimal, error) {
				if seg == "NSE_FNO" && secID == "147951" {
					return "NFO", "TMPV-Dec2026-270-CE", 1600, decimal.RequireFromString("0.05"), nil
				}
				return "", "", 0, decimal.Zero, domain.ErrNotFound
			},
		}
		cache := NewCache(1, store, nil)
		if err := cache.AutoLoadActiveFO(context.Background()); err != nil {
			t.Fatalf("AutoLoadActiveFO: %v", err)
		}

		ex, sym, err := cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "147951")
		if err != nil || ex != "NFO" || sym != "TMPV-Dec2026-270-CE" {
			t.Fatalf("expected DB result even at full capacity, got (%q,%q,%v)", ex, sym, err)
		}
		if cache.Count() != 1 {
			t.Errorf("cache count = %d, want 1 (must not exceed capacity)", cache.Count())
		}
	})

	t.Run("Concurrent lookups and AutoLoadActiveFO are race-free", func(t *testing.T) {
		store := &reverseLookupFakeStore{
			autoLoadRows: []domain.Instrument{
				{
					Broker:          "dhan",
					Exchange:        "NFO",
					Tradingsymbol:   "NIFTY-Dec2026-25700-CE",
					LotSize:         65,
					SecurityID:      "55502",
					ExchangeSegment: "NSE_FNO",
				},
			},
			byBrokerFn: func(_ context.Context, _, seg, secID string) (string, string, int, decimal.Decimal, error) {
				time.Sleep(time.Millisecond)
				if seg == "NSE_FNO" && secID == "147951" {
					return "NFO", "TMPV-Dec2026-270-CE", 1600, decimal.RequireFromString("0.05"), nil
				}
				return "", "", 0, decimal.Zero, domain.ErrNotFound
			},
		}
		cache := NewCache(100, store, nil)

		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if idx%5 == 0 {
					_ = cache.AutoLoadActiveFO(context.Background())
				}
				ex, sym, err := cache.ResolveToSymbolForBroker("dhan", "NSE_FNO", "147951")
				if err != nil || ex != "NFO" || sym != "TMPV-Dec2026-270-CE" {
					t.Errorf("concurrent lookup failed: (%q,%q,%v)", ex, sym, err)
				}
			}(i)
		}
		wg.Wait()
	})
}
