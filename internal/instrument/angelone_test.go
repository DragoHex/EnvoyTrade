package instrument

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"envoytrade/internal/domain"

	"github.com/shopspring/decimal"
)

func TestSyncAngelOne_StreamFilterAndPaiseTick(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"token":"3045","symbol":"SBIN-EQ","name":"SBIN","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"99999","symbol":"SBIN-N1","name":"BOND","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"53376","symbol":"NIFTY03NOV2621000PE","name":"NIFTY","expiry":"03NOV2026","strike":"2100000.000000","lotsize":"65.0","instrumenttype":"OPTIDX","exch_seg":"NFO","tick_size":"5.000000"},
			{"token":"244001","symbol":"CRUDEOIL17NOV265000PE","name":"CRUDEOIL","expiry":"17NOV2026","strike":"500000.000000","lotsize":"100","instrumenttype":"OPTFUT","exch_seg":"MCX","tick_size":"100.000000"}
		]`))
	}))
	defer srv.Close()

	store := &mockSyncerStore{}
	syncer := NewSyncer(store, nil)
	syncer.SetAngelOneURL(srv.URL)

	if err := syncer.SyncAngelOne(context.Background()); err != nil {
		t.Fatalf("SyncAngelOne error = %v", err)
	}
	if store.prunedBroker != "angelone" {
		t.Errorf("prunedBroker = %q, want angelone", store.prunedBroker)
	}
	if len(store.insertedInstruments) != 3 {
		t.Fatalf("expected 3 retained rows (dropped SBIN-N1), got %d", len(store.insertedInstruments))
	}
	if store.insertedInstruments[0].Tradingsymbol != "SBIN-EQ" || !store.insertedInstruments[0].TickSize.Equal(decimal.RequireFromString("0.05")) {
		t.Errorf("unexpected equity row: %+v", store.insertedInstruments[0])
	}
	if store.insertedInstruments[1].LotSize != 65 || store.insertedInstruments[1].Expiry == nil || store.insertedInstruments[1].Expiry.Day() != 3 {
		t.Errorf("unexpected NFO row: %+v", store.insertedInstruments[1])
	}
	if !store.insertedInstruments[2].TickSize.Equal(decimal.RequireFromString("1")) {
		t.Errorf("expected MCX tick_size 1.00 INR, got %v", store.insertedInstruments[2].TickSize)
	}
	if store.vacuumCalls != 1 {
		t.Errorf("expected VacuumInstruments to be called once, got %d", store.vacuumCalls)
	}
}

func TestSyncAngelOne_FailureIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	store := &mockSyncerStore{}
	syncer := NewSyncer(store, nil)
	syncer.SetAngelOneURL(srv.URL)

	if err := syncer.SyncAngelOne(context.Background()); err == nil {
		t.Fatal("expected error on HTTP 500")
	}
	if store.prunedBroker != "" || len(store.insertedInstruments) != 0 {
		t.Errorf("expected no DB prune/insert on failure, got prune=%q inserted=%d", store.prunedBroker, len(store.insertedInstruments))
	}
}

func TestCanonical_ToAngelOneSymbolAndCrossBrokerCache(t *testing.T) {
	cWeekly, err := ParseCanonicalContract("NFO", "NIFTY26N0321000PE")
	if err != nil {
		t.Fatalf("ParseCanonicalContract weekly: %v", err)
	}
	if got := cWeekly.ToAngelOneSymbol(); got != "NIFTY03NOV2621000PE" {
		t.Errorf("ToAngelOneSymbol weekly = %q, want NIFTY03NOV2621000PE", got)
	}

	cEq, err := ParseCanonicalContract("NSE", "SBIN")
	if err != nil {
		t.Fatalf("ParseCanonicalContract eq: %v", err)
	}
	if got := cEq.ToAngelOneSymbol(); got != "SBIN-EQ" {
		t.Errorf("ToAngelOneSymbol eq = %q, want SBIN-EQ", got)
	}

	exp := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	ms := &mockStore{
		activeFO: []domain.Instrument{
			{
				Broker:          "kite",
				Exchange:        "NFO",
				Tradingsymbol:   "NIFTY26N0321000PE",
				LotSize:         65,
				TickSize:        decimal.RequireFromString("0.05"),
				ExchangeSegment: "NFO",
				Expiry:          &exp,
			},
			{
				Broker:          "angelone",
				Exchange:        "NFO",
				Tradingsymbol:   "NIFTY03NOV2621000PE",
				LotSize:         65,
				TickSize:        decimal.RequireFromString("0.05"),
				SecurityID:      "53376",
				ExchangeSegment: "NFO",
				Expiry:          &exp,
			},
		},
		secIDs: map[string]struct {
			secID string
			exSeg string
			lot   int
		}{
			"NSE:SBIN-EQ": {secID: "3045", exSeg: "NSE", lot: 1},
		},
	}

	cache := NewCache(100, ms, nil)
	if err := cache.AutoLoadActiveFO(context.Background()); err != nil {
		t.Fatalf("AutoLoadActiveFO error = %v", err)
	}

	// Kite -> AngelOne NFO weekly
	exSeg, secID, lot, sym, err := cache.ResolveForBroker("angelone", "NFO", "NIFTY26N0321000PE")
	if err != nil {
		t.Fatalf("ResolveForBroker angelone NFO error = %v", err)
	}
	if exSeg != "NFO" || secID != "53376" || lot != 65 || sym != "NIFTY03NOV2621000PE" {
		t.Errorf("unexpected resolved NFO: exSeg=%q secID=%q lot=%d sym=%q", exSeg, secID, lot, sym)
	}

	// AngelOne -> Kite NFO weekly
	exSegK, _, lotK, symK, err := cache.ResolveForBroker("kite", "NFO", "NIFTY03NOV2621000PE")
	if err != nil {
		t.Fatalf("ResolveForBroker kite NFO error = %v", err)
	}
	if exSegK != "NFO" || lotK != 65 || symK != "NIFTY26N0321000PE" {
		t.Errorf("unexpected resolved Kite NFO: exSeg=%q lot=%d sym=%q", exSegK, lotK, symK)
	}

	// Kite -> AngelOne Cash Equity (DB fallback)
	exSegEq, secIDEq, lotEq, symEq, err := cache.ResolveForBroker("angelone", "NSE", "SBIN")
	if err != nil {
		t.Fatalf("ResolveForBroker angelone NSE eq error = %v", err)
	}
	if exSegEq != "NSE" || secIDEq != "3045" || lotEq != 1 || symEq != "SBIN-EQ" {
		t.Errorf("unexpected resolved EQ: exSeg=%q secID=%q lot=%d sym=%q", exSegEq, secIDEq, lotEq, symEq)
	}

	// Reverse WS/Postback token lookup
	revEx, revSym, err := cache.ResolveToSymbol("NFO", "53376")
	if err != nil {
		t.Fatalf("ResolveToSymbol error = %v", err)
	}
	if revEx != "NFO" || revSym != "NIFTY03NOV2621000PE" {
		t.Errorf("unexpected reverse lookup: %s:%s", revEx, revSym)
	}
}

func TestSyncAngelOne_PartitionedTokensNoCrossSegmentCollision(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"token":"10099","symbol":"GODREJCP-EQ","name":"GODREJCP","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"10099","symbol":"NIFTY03NOV2621000PE","name":"NIFTY","expiry":"03NOV2026","strike":"2100000","lotsize":"65","instrumenttype":"OPTIDX","exch_seg":"NFO","tick_size":"5.000000"},
			{"token":"10099","symbol":"GODREJCP-EQ","name":"GODREJCP","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"BSE","tick_size":"5.000000"},
			{"token":"10099","symbol":"SENSEX03NOV2675000CE","name":"SENSEX","expiry":"03NOV2026","strike":"7500000","lotsize":"10","instrumenttype":"OPTIDX","exch_seg":"BFO","tick_size":"5.000000"},
			{"token":"10099","symbol":"CRUDEOIL17NOV265000PE","name":"CRUDEOIL","expiry":"17NOV2026","strike":"500000","lotsize":"100","instrumenttype":"OPTFUT","exch_seg":"MCX","tick_size":"100.000000"},
			{"token":"10099","symbol":"JPYINR27JAN55.75PE","name":"JPYINR","expiry":"27JAN2027","strike":"5575","lotsize":"1000","instrumenttype":"OPTCUR","exch_seg":"CDS","tick_size":"25.0000"},
			{"token":"3045","symbol":"SBIN-EQ","name":"SBIN","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"3045","symbol":"SBIN-BE","name":"SBIN","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"0","symbol":"ZERO-EQ","name":"ZERO","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"-5","symbol":"NEG-EQ","name":"NEG","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"ABC","symbol":"ALPHA-EQ","name":"ALPHA","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"},
			{"token":"100000000000","symbol":"OVERFLOW-EQ","name":"OVERFLOW","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"}
		]`))
	}))
	defer srv.Close()

	store := &mockSyncerStore{}
	syncer := NewSyncer(store, nil)
	syncer.SetAngelOneURL(srv.URL)

	if err := syncer.SyncAngelOne(context.Background()); err != nil {
		t.Fatalf("SyncAngelOne error = %v", err)
	}
	if len(store.insertedInstruments) != 12 {
		t.Fatalf("expected all 12 retained instruments without collision drop, got %d", len(store.insertedInstruments))
	}

	seen := make(map[int64]string, len(store.insertedInstruments))
	byKey := make(map[string]int64, len(store.insertedInstruments))
	for _, ins := range store.insertedInstruments {
		if ins.InstrumentToken < 3000000000000 || ins.InstrumentToken >= 4000000000000 {
			t.Errorf("token %d for %s:%s outside AngelOne range [3e12, 4e12)", ins.InstrumentToken, ins.Exchange, ins.Tradingsymbol)
		}
		if prev, dup := seen[ins.InstrumentToken]; dup {
			t.Errorf("duplicate InstrumentToken %d shared by %s and %s:%s", ins.InstrumentToken, prev, ins.Exchange, ins.Tradingsymbol)
		}
		key := ins.Exchange + ":" + ins.Tradingsymbol
		seen[ins.InstrumentToken] = key
		byKey[key] = ins.InstrumentToken
	}

	wantExact := map[string]int64{
		"NSE:GODREJCP-EQ":           3000000010099,
		"NFO:NIFTY03NOV2621000PE":   3100000010099,
		"BSE:GODREJCP-EQ":           3200000010099,
		"BFO:SENSEX03NOV2675000CE":  3300000010099,
		"MCX:CRUDEOIL17NOV265000PE": 3400000010099,
		"CDS:JPYINR27JAN55.75PE":    3500000010099,
		"NSE:SBIN-EQ":               3000000003045,
	}
	for k, want := range wantExact {
		if got := byKey[k]; got != want {
			t.Errorf("token[%s] = %d, want %d", k, got, want)
		}
	}

	for _, fbKey := range []string{"NSE:SBIN-BE", "NSE:ZERO-EQ", "NSE:NEG-EQ", "NSE:ALPHA-EQ", "NSE:OVERFLOW-EQ"} {
		tok := byKey[fbKey]
		if tok < 3800000000000 || tok >= 3900000000000 {
			t.Errorf("fallback token[%s] = %d, want in [3800000000000, 3900000000000)", fbKey, tok)
		}
	}
}

func TestSyncAngelOne_ReplaceErrorSkipsVacuum(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"token":"3045","symbol":"SBIN-EQ","name":"SBIN","expiry":"","strike":-1,"lotsize":"1","instrumenttype":"","exch_seg":"NSE","tick_size":"5.000000"}]`))
	}))
	defer srv.Close()

	store := &mockSyncerStore{insertError: context.DeadlineExceeded}
	syncer := NewSyncer(store, nil)
	syncer.SetAngelOneURL(srv.URL)

	if err := syncer.SyncAngelOne(context.Background()); err == nil {
		t.Fatal("expected error when store replace/insert fails")
	}
	if store.vacuumCalls != 0 {
		t.Errorf("expected 0 vacuum calls on error, got %d", store.vacuumCalls)
	}
}
