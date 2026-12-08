package callback

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"envoytrade/internal/domain"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type fakeAccounts struct {
	accounts map[string]struct {
		id   uuid.UUID
		role string
	}
}

func (f *fakeAccounts) AccountByBrokerUserID(ctx context.Context, userID string) (uuid.UUID, string, string, error) {
	if a, ok := f.accounts[userID]; ok {
		return a.id, a.role, "", nil
	}
	return uuid.Nil, "", "", domain.ErrNotFound
}

type fakePub[T any] struct {
	items []T
	err   error
}

func (f *fakePub[T]) Publish(ctx context.Context, item T) error {
	if f.err != nil {
		return f.err
	}
	f.items = append(f.items, item)
	return nil
}

type fakeResolver struct{}

func (fakeResolver) ResolveToSymbol(seg, tok string) (string, string, error) {
	if seg == "NSE" && tok == "3045" {
		return "NSE", "SBIN-EQ", nil
	}
	return "", "", domain.ErrNotFound
}

func TestCallback_MasterViaClientCodeParam(t *testing.T) {
	masterID := uuid.New()
	masterPub := &fakePub[domain.MasterFill]{}
	h := &Handler{
		Accounts: &fakeAccounts{
			accounts: map[string]struct {
				id   uuid.UUID
				role string
			}{"A123": {id: masterID, role: "master"}},
		},
		MasterFills: masterPub,
		Resolver:    fakeResolver{},
	}

	body := `{"orderid":"2010200001","uniqueorderid":"u-1","exchange":"NSE","symboltoken":"3045","tradingsymbol":"SBIN-EQ","transactiontype":"BUY","producttype":"DELIVERY","ordertype":"LIMIT","price":500,"filledshares":10,"averageprice":499.5,"status":"complete","updatetime":"20-Oct-2026 14:30:00"}`
	req := httptest.NewRequest(http.MethodPost, "/broker-callback/angelone?client_code=A123", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(masterPub.items) != 1 || masterPub.items[0].MasterID != masterID || masterPub.items[0].Product != "CNC" {
		t.Fatalf("unexpected master fills: %+v", masterPub.items)
	}
	if !masterPub.items[0].AveragePrice.Equal(decimal.NewFromFloat(499.5)) {
		t.Errorf("avgPrice = %v, want 499.5", masterPub.items[0].AveragePrice)
	}
}

func TestCallback_FollowerWithoutClientCodeFallback(t *testing.T) {
	followerPub := &fakePub[domain.OrderUpdate]{}
	h := &Handler{
		FollowerUpdates: followerPub,
		Resolver:        fakeResolver{},
	}

	body := `{"orderid":"2010200002","uniqueorderid":"u-2","exchange":"NSE","symboltoken":"3045","tradingsymbol":"SBIN-EQ","transactiontype":"SELL","producttype":"INTRADAY","ordertype":"MARKET","quantity":5,"filledshares":5,"averageprice":501,"orderstatus":"AB05"}`
	req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(followerPub.items) != 1 || followerPub.items[0].BrokerOrderID != "2010200002" || followerPub.items[0].Status != domain.TerminalComplete {
		t.Fatalf("unexpected follower updates: %+v", followerPub.items)
	}
}

func TestCallback_NonTerminalUnknownAndMalformed(t *testing.T) {
	masterPub := &fakePub[domain.MasterFill]{}
	followerPub := &fakePub[domain.OrderUpdate]{err: errors.New("queue full")}
	h := &Handler{
		Accounts:        &fakeAccounts{},
		MasterFills:     masterPub,
		FollowerUpdates: followerPub,
	}

	// Non-terminal -> 200 OK, dropped
	req1 := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"1","status":"open","filledshares":0,"uniqueorderid":"u"}`))
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || len(masterPub.items) != 0 {
		t.Fatalf("non-terminal: code=%d items=%d", rec1.Code, len(masterPub.items))
	}

	// Unknown client_code -> 200 OK, dropped
	req2 := httptest.NewRequest(http.MethodPost, "/broker-callback?client_code=UNKNOWN", bytes.NewBufferString(`{"orderid":"1","status":"complete","filledshares":1,"uniqueorderid":"u"}`))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("unknown client_code: code=%d, want 200", rec2.Code)
	}

	// Full queue -> still 200 OK
	req3 := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"1","status":"complete","filledshares":1,"uniqueorderid":"u"}`))
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("full queue: code=%d, want 200", rec3.Code)
	}

	// Malformed JSON -> 400 Bad Request
	req4 := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{bad-json`))
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("malformed json: code=%d, want 400", rec4.Code)
	}
}
