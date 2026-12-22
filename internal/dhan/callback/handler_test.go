package callback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"envoytrade/internal/dhan"
	dhancallback "envoytrade/internal/dhan/callback"
	"envoytrade/internal/domain"

	"github.com/google/uuid"
)

type fakeAccounts struct {
	id   uuid.UUID
	role string
	err  error
}

func (f fakeAccounts) AccountByBrokerAndUserID(ctx context.Context, brokerName, brokerUserID string) (uuid.UUID, string, string, error) {
	if f.err != nil {
		return uuid.UUID{}, "", "", f.err
	}
	return f.id, f.role, "", nil
}

func (f fakeAccounts) AccountByBrokerUserID(ctx context.Context, brokerUserID string) (uuid.UUID, string, string, error) {
	return f.AccountByBrokerAndUserID(ctx, "dhan", brokerUserID)
}

type fakePublisher[T any] struct {
	published []T
	err       error
}

func (f *fakePublisher[T]) Publish(ctx context.Context, ev T) error {
	if f.err != nil {
		return f.err
	}
	f.published = append(f.published, ev)
	return nil
}

func setupTestResolver(t *testing.T) *dhan.InstrumentResolver {
	t.Helper()
	resolver := dhan.NewInstrumentResolver(nil)
	csvData := `SEM_EXM_EXCH_ID,SEM_SEGMENT,SEM_SMST_SECURITY_ID,SEM_TRADING_SYMBOL,SEM_LOT_UNITS
NSE,E,11536,TATASTEEL,1
`
	if err := resolver.LoadFromReader(strings.NewReader(csvData)); err != nil {
		t.Fatalf("setupTestResolver failed: %v", err)
	}
	return resolver
}

func TestHandler_MasterFill_Positive(t *testing.T) {
	masterID := uuid.New()
	accounts := fakeAccounts{id: masterID, role: "master"}
	masterQueue := &fakePublisher[domain.MasterFill]{}
	followerQueue := &fakePublisher[domain.OrderUpdate]{}
	resolver := setupTestResolver(t)

	handler := &dhancallback.Handler{
		Accounts:        accounts,
		MasterFills:     masterQueue,
		FollowerUpdates: followerQueue,
		Resolver:        resolver,
	}

	payload := map[string]any{
		"dhanClientId":        "1000000001",
		"orderId":             "dhan-ord-999",
		"correlationId":       "tag-m1",
		"orderStatus":         "TRADED",
		"transactionType":     "BUY",
		"exchangeSegment":     "NSE_EQ",
		"productType":         "CNC",
		"orderType":           "LIMIT",
		"securityId":          "11536",
		"quantity":            100,
		"filledQty":           100,
		"price":               120.50,
		"averageTradedPrice":  120.50,
		"createTime":          "2026-10-24 15:00:00",
	}
	body, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200", rec.Code)
	}
	if len(masterQueue.published) != 1 {
		t.Fatalf("got %d master fills, want 1", len(masterQueue.published))
	}
	fill := masterQueue.published[0]
	if fill.MasterID != masterID || fill.BrokerOrderID != "dhan-ord-999" || fill.FilledQuantity != 100 {
		t.Errorf("master fill mismatch: %+v", fill)
	}
	if fill.Tradingsymbol != "TATASTEEL" || fill.Exchange != "NSE" {
		t.Errorf("got symbol=%s, ex=%s; want TATASTEEL, NSE", fill.Tradingsymbol, fill.Exchange)
	}
	if len(followerQueue.published) != 0 {
		t.Errorf("expected 0 follower updates, got %d", len(followerQueue.published))
	}
}

func TestHandler_FollowerUpdate_Positive(t *testing.T) {
	followerID := uuid.New()
	accounts := fakeAccounts{id: followerID, role: "follower"}
	masterQueue := &fakePublisher[domain.MasterFill]{}
	followerQueue := &fakePublisher[domain.OrderUpdate]{}
	resolver := setupTestResolver(t)

	handler := &dhancallback.Handler{
		Accounts:        accounts,
		MasterFills:     masterQueue,
		FollowerUpdates: followerQueue,
		Resolver:        resolver,
	}

	payload := map[string]any{
		"dhanClientId":        "1000000002",
		"orderId":             "dhan-fol-888",
		"correlationId":       "tag-f1",
		"orderStatus":         "TRADED",
		"transactionType":     "BUY",
		"exchangeSegment":     "NSE_EQ",
		"productType":         "CNC",
		"orderType":           "LIMIT",
		"securityId":          "11536",
		"quantity":            100,
		"filledQty":           100,
		"price":               120.50,
		"averageTradedPrice":  120.50,
	}
	body, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200", rec.Code)
	}
	if len(followerQueue.published) != 1 {
		t.Fatalf("got %d follower updates, want 1", len(followerQueue.published))
	}
	update := followerQueue.published[0]
	if update.FollowerID != followerID || update.BrokerOrderID != "dhan-fol-888" || update.FilledQuantity != 100 {
		t.Errorf("follower update mismatch: %+v", update)
	}
	if update.Status != domain.TerminalComplete {
		t.Errorf("got status=%s, want %s", update.Status, domain.TerminalComplete)
	}
}

func TestHandler_NegativeAndEdgeCases(t *testing.T) {
	accounts := fakeAccounts{id: uuid.New(), role: "master"}
	masterQueue := &fakePublisher[domain.MasterFill]{}
	followerQueue := &fakePublisher[domain.OrderUpdate]{}

	handler := &dhancallback.Handler{
		Accounts:        accounts,
		MasterFills:     masterQueue,
		FollowerUpdates: followerQueue,
	}

	// 1. Non-JSON body returns 400
	req := httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", strings.NewReader("not-json"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("got status %d, want 400 for malformed json", rec.Code)
	}

	// 2. Unknown account returns 200 and drops
	accountsErr := fakeAccounts{err: domain.ErrNotFound}
	handlerUnknown := &dhancallback.Handler{
		Accounts:        accountsErr,
		MasterFills:     masterQueue,
		FollowerUpdates: followerQueue,
	}
	body, _ := json.Marshal(map[string]any{"dhanClientId": "UNKNOWN", "orderStatus": "TRADED"})
	req = httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	handlerUnknown.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200 for unknown account", rec.Code)
	}
	if len(masterQueue.published) != 0 {
		t.Errorf("expected 0 master fills for unknown account, got %d", len(masterQueue.published))
	}

	// 3. Non-terminal status ("PENDING" / "TRANSIT") ignored
	body, _ = json.Marshal(map[string]any{"dhanClientId": "1000000001", "orderStatus": "PENDING"})
	req = httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200", rec.Code)
	}
	if len(masterQueue.published) != 0 {
		t.Errorf("expected non-terminal status to be dropped, got %d", len(masterQueue.published))
	}
}

func TestHandler_OrderTimestampPrecedence(t *testing.T) {
	masterID := uuid.New()
	masterQueue := &fakePublisher[domain.MasterFill]{}
	resolver := setupTestResolver(t)

	handler := &dhancallback.Handler{
		Accounts:    fakeAccounts{id: masterID, role: "master"},
		MasterFills: masterQueue,
		Resolver:    resolver,
	}

	body, _ := json.Marshal(map[string]any{
		"dhanClientId":    "1000000001",
		"orderId":         "DHAN_PB_TS_1",
		"orderStatus":     "TRADED",
		"transactionType": "SELL",
		"exchangeSegment": "NSE_EQ",
		"productType":     "CNC",
		"orderType":       "LIMIT",
		"securityId":      "11536",
		"quantity":        10,
		"filledQty":       10,
		"createTime":      "2026-12-09 10:00:00",
		"exchangeTime":    "2026-12-09 13:10:00",
		"updateTime":      "2026-12-09 13:15:30",
	})
	req := httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", rec.Code)
	}
	if len(masterQueue.published) != 1 {
		t.Fatalf("expected 1 fill, got %d", len(masterQueue.published))
	}
	want := time.Date(2026, 12, 9, 13, 15, 30, 0, domain.IST)
	if !masterQueue.published[0].OrderTimestamp.Equal(want) {
		t.Errorf("OrderTimestamp = %v, want %v (UpdateTime)", masterQueue.published[0].OrderTimestamp, want)
	}
}

func TestHandler_NormalizesProduct(t *testing.T) {
	masterID := uuid.New()
	masterQueue := &fakePublisher[domain.MasterFill]{}
	handler := &dhancallback.Handler{
		Accounts:    fakeAccounts{id: masterID, role: "master"},
		MasterFills: masterQueue,
	}

	body, _ := json.Marshal(map[string]any{
		"dhanClientId":    "1000000001",
		"orderId":         "DHAN_PB_PROD_1",
		"orderStatus":     "TRADED",
		"transactionType": "BUY",
		"exchangeSegment": "NSE_FNO",
		"productType":     "MARGIN",
		"orderType":       "MARKET",
		"tradingSymbol":   "NIFTY26DEC24000CE",
		"quantity":        50,
		"filledQty":       50,
	})
	req := httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", rec.Code)
	}
	if len(masterQueue.published) != 1 || masterQueue.published[0].Product != "NRML" {
		t.Fatalf("published = %+v, want Product=NRML", masterQueue.published)
	}
}

type fakeBrokerScopedResolver struct {
	brokerCalls   int
	unscopedCalls int
	lastBroker    string
	err           error
}

func (f *fakeBrokerScopedResolver) ResolveToSymbol(exSeg, secID string) (string, string, error) {
	f.unscopedCalls++
	return "MCX", "WRONG_UNSCOPED", nil
}

func (f *fakeBrokerScopedResolver) ResolveToSymbolForBroker(broker, exSeg, secID string) (string, string, error) {
	f.brokerCalls++
	f.lastBroker = broker
	if f.err != nil {
		return "", "", f.err
	}
	return "NFO", "TMPV-Dec2026-270-CE", nil
}

func TestHandler_PrefersBrokerScopedSymbolResolution(t *testing.T) {
	masterID := uuid.New()

	t.Run("prefers ResolveToSymbolForBroker(dhan) over ResolveToSymbol", func(t *testing.T) {
		masterQueue := &fakePublisher[domain.MasterFill]{}
		resolver := &fakeBrokerScopedResolver{}
		handler := &dhancallback.Handler{
			Accounts:    fakeAccounts{id: masterID, role: "master"},
			MasterFills: masterQueue,
			Resolver:    resolver,
		}

		body, _ := json.Marshal(map[string]any{
			"dhanClientId":    "1000000001",
			"orderId":         "DHAN_PB_SCOPED_1",
			"orderStatus":     "TRADED",
			"transactionType": "BUY",
			"exchangeSegment": "NSE_FNO",
			"productType":     "MARGIN",
			"orderType":       "LIMIT",
			"securityId":      "147951",
			"tradingSymbol":   "PAYLOAD_FALLBACK",
			"quantity":        1600,
			"filledQty":       1600,
		})
		req := httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200", rec.Code)
		}
		if resolver.brokerCalls != 1 || resolver.lastBroker != "dhan" {
			t.Fatalf("expected 1 ResolveToSymbolForBroker('dhan') call, got calls=%d broker=%q", resolver.brokerCalls, resolver.lastBroker)
		}
		if resolver.unscopedCalls != 0 {
			t.Fatalf("expected 0 unscoped ResolveToSymbol calls, got %d", resolver.unscopedCalls)
		}
		if len(masterQueue.published) != 1 {
			t.Fatalf("expected 1 fill, got %d", len(masterQueue.published))
		}
		fill := masterQueue.published[0]
		if fill.Exchange != "NFO" || fill.Tradingsymbol != "TMPV-Dec2026-270-CE" {
			t.Errorf("got %s:%s, want NFO:TMPV-Dec2026-270-CE", fill.Exchange, fill.Tradingsymbol)
		}
	})

	t.Run("falls back to payload tradingSymbol when ResolveToSymbolForBroker errors", func(t *testing.T) {
		masterQueue := &fakePublisher[domain.MasterFill]{}
		resolver := &fakeBrokerScopedResolver{err: domain.ErrNotFound}
		handler := &dhancallback.Handler{
			Accounts:    fakeAccounts{id: masterID, role: "master"},
			MasterFills: masterQueue,
			Resolver:    resolver,
		}

		body, _ := json.Marshal(map[string]any{
			"dhanClientId":    "1000000001",
			"orderId":         "DHAN_PB_SCOPED_2",
			"orderStatus":     "TRADED",
			"transactionType": "SELL",
			"exchangeSegment": "NSE_FNO",
			"productType":     "MARGIN",
			"orderType":       "LIMIT",
			"securityId":      "999999",
			"tradingSymbol":   "NIFTY26DEC24000CE",
			"quantity":        50,
			"filledQty":       50,
		})
		req := httptest.NewRequest(http.MethodPost, "/broker-callback/dhan", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200", rec.Code)
		}
		if len(masterQueue.published) != 1 {
			t.Fatalf("expected 1 fill, got %d", len(masterQueue.published))
		}
		fill := masterQueue.published[0]
		if fill.Exchange != "NFO" || fill.Tradingsymbol != "NIFTY26DEC24000CE" {
			t.Errorf("got %s:%s, want NFO:NIFTY26DEC24000CE", fill.Exchange, fill.Tradingsymbol)
		}
	})
}
