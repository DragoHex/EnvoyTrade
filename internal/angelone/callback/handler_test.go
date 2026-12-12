package callback

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"envoytrade/internal/callback"
	"envoytrade/internal/domain"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type fakeAccounts struct {
	accounts map[string]struct {
		id   uuid.UUID
		role string
	}
	followerByOrder map[string]uuid.UUID
	followerByTag   map[string]uuid.UUID
	followerLookupErr error
	singleMasterID  uuid.UUID
	singleMasterErr error
}

func (f *fakeAccounts) AccountByBrokerUserID(ctx context.Context, userID string) (uuid.UUID, string, string, error) {
	if a, ok := f.accounts[userID]; ok {
		return a.id, a.role, "", nil
	}
	return uuid.Nil, "", "", domain.ErrNotFound
}

func (f *fakeAccounts) FollowerAccountByOrderOrTag(ctx context.Context, brokerOrderID, tag string) (uuid.UUID, error) {
	if f.followerLookupErr != nil {
		return uuid.Nil, f.followerLookupErr
	}
	if tag != "" {
		if id, ok := f.followerByTag[tag]; ok {
			return id, nil
		}
	}
	if brokerOrderID != "" {
		if id, ok := f.followerByOrder[brokerOrderID]; ok {
			return id, nil
		}
	}
	return uuid.Nil, domain.ErrNotFound
}

func (f *fakeAccounts) SingleActiveMasterByBroker(ctx context.Context, brokerName string) (uuid.UUID, error) {
	if f.singleMasterErr != nil {
		return uuid.Nil, f.singleMasterErr
	}
	if f.singleMasterID != uuid.Nil {
		return f.singleMasterID, nil
	}
	return uuid.Nil, domain.ErrNotFound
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

func TestCallback_StringEncodedIntsAndOrderExecutionTime(t *testing.T) {
	masterID := uuid.New()
	masterPub := &fakePub[domain.MasterFill]{}
	h := &Handler{
		Accounts: &fakeAccounts{
			singleMasterID: masterID,
		},
		MasterFills: masterPub,
	}

	// Real SmartAPI docs style payload: string-encoded integers, no uniqueorderid, orderexecutiontime, no clientcode.
	body := `{"variety":"NORMAL","ordertype":"MARKET","producttype":"DELIVERY","duration":"DAY","price":"0","squareoff":"0","stoploss":"0","quantity":"10","tradingsymbol":"SBIN-EQ","symboltoken":"3045","transactiontype":"BUY","exchange":"NSE","orderid":"210611000001234","orderexecutiontime":"12-Dec-2026 10:30:15","status":"complete","text":"","filledshares":"10","unfilledshares":"0","averageprice":"435.50","orderstatus":"complete"}`
	req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(masterPub.items) != 1 {
		t.Fatalf("masterPub len = %d, want 1", len(masterPub.items))
	}
	fill := masterPub.items[0]
	if fill.MasterID != masterID || fill.FilledQuantity != 10 || fill.Tradingsymbol != "SBIN-EQ" {
		t.Fatalf("unexpected fill: %+v", fill)
	}
	if !fill.AveragePrice.Equal(decimal.RequireFromString("435.50")) {
		t.Errorf("avgPrice = %s, want 435.50", fill.AveragePrice)
	}
	if fill.OrderTimestamp.Year() != 2026 || fill.OrderTimestamp.Hour() != 10 || fill.OrderTimestamp.Minute() != 30 {
		t.Errorf("unexpected parsed orderexecutiontime: %v", fill.OrderTimestamp)
	}
}

func TestCallback_PayloadClientCodeAndOrderDataEnvelope(t *testing.T) {
	masterID := uuid.New()
	masterPub := &fakePub[domain.MasterFill]{}
	h := &Handler{
		Accounts: &fakeAccounts{
			accounts: map[string]struct {
				id   uuid.UUID
				role string
			}{"A999": {id: masterID, role: "master"}},
		},
		MasterFills: masterPub,
	}

	// Envelope + clientcode in JSON body + empty string integer field
	body := `{"user-id":"A999","order-status":"AB05","orderData":{"orderid":"2010200003","exchange":"NFO","tradingsymbol":"NIFTY03NOV2621000PE","transactiontype":"SELL","producttype":"CARRYFORWARD","ordertype":"LIMIT","quantity":"75","filledshares":"75","unfilledshares":"","averageprice":"120.25","uniqueorderid":"u-3"}}`
	req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(masterPub.items) != 1 || masterPub.items[0].MasterID != masterID || masterPub.items[0].FilledQuantity != 75 || masterPub.items[0].Status != domain.TerminalComplete {
		t.Fatalf("unexpected master fills: %+v", masterPub.items)
	}
}

func TestCallback_SharedURL_ResolvesFollowerByOrderOrTag(t *testing.T) {
	followerID := uuid.New()
	masterID := uuid.New()
	masterPub := &fakePub[domain.MasterFill]{}
	followerPub := &fakePub[domain.OrderUpdate]{}
	h := &Handler{
		Accounts: &fakeAccounts{
			followerByOrder: map[string]uuid.UUID{"ORD-F-1": followerID},
			followerByTag:   map[string]uuid.UUID{"abcdef1234567890abcd": followerID},
			singleMasterID:  masterID,
		},
		MasterFills:     masterPub,
		FollowerUpdates: followerPub,
	}

	// 1. Match by broker_order_id -> FollowerUpdates with non-nil FollowerID (not routed to single master)
	req1 := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"ORD-F-1","status":"complete","filledshares":"5","uniqueorderid":"u-f1"}`))
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || len(followerPub.items) != 1 || followerPub.items[0].FollowerID != followerID || len(masterPub.items) != 0 {
		t.Fatalf("match by orderid: code=%d follower=%+v master=%d", rec1.Code, followerPub.items, len(masterPub.items))
	}

	// 2. In-flight race: orderid not yet saved, match by ordertag -> FollowerUpdates with non-nil FollowerID
	req2 := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"ORD-RACE-2","ordertag":"abcdef1234567890abcd","status":"complete","filledshares":"5","uniqueorderid":"u-f2"}`))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || len(followerPub.items) != 2 || followerPub.items[1].FollowerID != followerID || len(masterPub.items) != 0 {
		t.Fatalf("match by tag: code=%d follower=%+v master=%d", rec2.Code, followerPub.items, len(masterPub.items))
	}
}

func TestCallback_SharedURL_NegativeAndEdgeCases(t *testing.T) {
	masterID := uuid.New()
	masterPub := &fakePub[domain.MasterFill]{}
	followerPub := &fakePub[domain.OrderUpdate]{}

	t.Run("Invalid string integer returns 400", func(t *testing.T) {
		h := &Handler{Accounts: &fakeAccounts{singleMasterID: masterID}, MasterFills: masterPub}
		req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"1","status":"complete","filledshares":"notanumber"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("Ambiguous or zero masters drops with 200", func(t *testing.T) {
		h := &Handler{
			Accounts:        &fakeAccounts{singleMasterErr: domain.ErrNotFound},
			MasterFills:     masterPub,
			FollowerUpdates: followerPub,
		}
		req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"ORD-UNK","status":"complete","filledshares":"5","uniqueorderid":"u-unk"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(masterPub.items) != 0 || len(followerPub.items) != 0 {
			t.Errorf("expected 200 drop: code=%d master=%d follower=%d", rec.Code, len(masterPub.items), len(followerPub.items))
		}
	})

	t.Run("Follower-prefixed tag never routes to single master", func(t *testing.T) {
		h := &Handler{
			Accounts:        &fakeAccounts{singleMasterID: masterID},
			MasterFills:     masterPub,
			FollowerUpdates: followerPub,
		}
		req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"ORD-SQ","ordertag":"sqoff123456","status":"complete","filledshares":"5","uniqueorderid":"u-sq"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(masterPub.items) != 0 {
			t.Errorf("sqoff tag must not route to master: code=%d master=%d", rec.Code, len(masterPub.items))
		}
	})

	t.Run("End-to-end AdaptiveRouter to AngelOne Handler on /broker-callback", func(t *testing.T) {
		masterPubE2E := &fakePub[domain.MasterFill]{}
		h := &Handler{
			Accounts:    &fakeAccounts{singleMasterID: masterID},
			MasterFills: masterPubE2E,
		}
		router := callback.NewAdaptiveRouter()
		router.Register("angelone", h)

		body := `{"orderid":"210611000001234","symboltoken":"3045","tradingsymbol":"SBIN-EQ","exchange":"NSE","transactiontype":"BUY","producttype":"DELIVERY","ordertype":"MARKET","quantity":"10","filledshares":"10","averageprice":"435.50","status":"complete"}`
		req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || len(masterPubE2E.items) != 1 || masterPubE2E.items[0].MasterID != masterID {
			t.Fatalf("e2e router->handler failed: code=%d items=%+v", rec.Code, masterPubE2E.items)
		}
	})

	t.Run("Transient DB error on follower lookup does NOT fall back to single master", func(t *testing.T) {
		masterPubTransient := &fakePub[domain.MasterFill]{}
		followerPubTransient := &fakePub[domain.OrderUpdate]{}
		h := &Handler{
			Accounts: &fakeAccounts{
				followerLookupErr: errors.New("connection timeout"),
				singleMasterID:    masterID,
			},
			MasterFills:     masterPubTransient,
			FollowerUpdates: followerPubTransient,
		}
		req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"ORD-F-TRANSIENT","status":"complete","filledshares":"5","uniqueorderid":"u-t"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(masterPubTransient.items) != 0 || len(followerPubTransient.items) != 0 {
			t.Fatalf("transient DB error must drop without master fallback: code=%d master=%d follower=%d",
				rec.Code, len(masterPubTransient.items), len(followerPubTransient.items))
		}
	})

	t.Run("Empty string decimal fields parse as zero", func(t *testing.T) {
		masterPubDec := &fakePub[domain.MasterFill]{}
		h := &Handler{
			Accounts:    &fakeAccounts{singleMasterID: masterID},
			MasterFills: masterPubDec,
		}
		body := `{"orderid":"ORD-DEC-1","tradingsymbol":"SBIN-EQ","exchange":"NSE","price":"","triggerprice":"","squareoff":"","stoploss":"","trailingstoploss":"","strikeprice":"","averageprice":"","quantity":"1","filledshares":"1","status":"complete"}`
		req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(masterPubDec.items) != 1 {
			t.Fatalf("empty decimal fields failed: code=%d items=%+v", rec.Code, masterPubDec.items)
		}
	})

	t.Run("NaN, Inf, and out-of-range int32 strings return 400", func(t *testing.T) {
		h := &Handler{Accounts: &fakeAccounts{singleMasterID: masterID}, MasterFills: masterPub}
		for _, bad := range []string{"NaN", "Inf", "-Inf", "99999999999999"} {
			req := httptest.NewRequest(http.MethodPost, "/broker-callback", bytes.NewBufferString(`{"orderid":"1","status":"complete","filledshares":"`+bad+`"}`))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("filledshares=%q: status=%d, want 400", bad, rec.Code)
			}
		}
	})

	t.Run("Oversized body returns 400", func(t *testing.T) {
		h := &Handler{Accounts: &fakeAccounts{singleMasterID: masterID}, MasterFills: masterPub}
		huge := bytes.Repeat([]byte("a"), (1<<20)+64)
		req := httptest.NewRequest(http.MethodPost, "/broker-callback/angelone", bytes.NewReader(huge))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("oversized body: status=%d, want 400", rec.Code)
		}
	})
}
