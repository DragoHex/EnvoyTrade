package ws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/domain"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
	"go.uber.org/goleak"
)

var testUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

type fakePublisher struct {
	mu    sync.Mutex
	fills []domain.MasterFill
	ch    chan domain.MasterFill
}

func (f *fakePublisher) Publish(ctx context.Context, fill domain.MasterFill) error {
	f.mu.Lock()
	f.fills = append(f.fills, fill)
	f.mu.Unlock()
	if f.ch != nil {
		f.ch <- fill
	}
	return nil
}

type fakeSymbolResolver struct{}

func (fakeSymbolResolver) ResolveToSymbol(exSeg, secID string) (string, string, error) {
	if strings.EqualFold(exSeg, "NFO") && secID == "53376" {
		return "NFO", "NIFTY03NOV2621000PE", nil
	}
	return "", "", domain.ErrNotFound
}

func TestMasterTicker_TerminalFillAndNonTerminalFilter(t *testing.T) {
	defer goleak.VerifyNone(t)

	pub := &fakePublisher{ch: make(chan domain.MasterFill, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "api-1" || r.Header.Get("x-client-code") != "A123" {
			t.Errorf("missing expected smartapi headers: %+v", r.Header)
		}
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Non-terminal updates (should be dropped)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"orderid":"1","status":"AB00"}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"orderid":"2","status":"AB01","filledshares":0}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"orderid":"3","status":"TRIGGER PENDING"}`))

		// Terminal execution update
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"orderid": "2010200001",
			"status": "AB05",
			"exchange": "NFO",
			"symboltoken": "53376",
			"tradingsymbol": "RAW_FALLBACK",
			"transactiontype": "SELL",
			"producttype": "CARRYFORWARD",
			"ordertype": "LIMIT",
			"filledshares": 65,
			"averageprice": 125.50,
			"updatetime": "20-Oct-2026 14:30:00",
			"ordertag": "ET999"
		}`))

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	masterID := uuid.New()
	mt := NewMasterTicker(masterID, "api-1", "A123", "jwt-1", "feed-1", pub, fakeSymbolResolver{}, nil, WithOrderStreamURI(wsURL))
	mt.Start(context.Background())

	select {
	case fill := <-pub.ch:
		if fill.MasterID != masterID || fill.BrokerOrderID != "2010200001" {
			t.Errorf("unexpected IDs: %+v", fill)
		}
		if fill.Exchange != "NFO" || fill.Tradingsymbol != "NIFTY03NOV2621000PE" {
			t.Errorf("expected reverse resolved symbol, got %s:%s", fill.Exchange, fill.Tradingsymbol)
		}
		if fill.Status != domain.TerminalComplete || fill.Product != "NRML" || fill.TransactionType != "SELL" || fill.FilledQuantity != 65 {
			t.Errorf("unexpected normalized fields: %+v", fill)
		}
		if !fill.AveragePrice.Equal(decimal.NewFromFloat(125.50)) {
			t.Errorf("AveragePrice = %v, want 125.50", fill.AveragePrice)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MasterFill")
	}

	if err := mt.Stop(); err != nil {
		t.Fatalf("Stop error = %v", err)
	}
	pub.mu.Lock()
	count := len(pub.fills)
	pub.mu.Unlock()
	if count != 1 {
		t.Errorf("expected exactly 1 terminal fill, got %d", count)
	}
}

func TestMasterTicker_ReconnectTriggersCatchUp(t *testing.T) {
	defer goleak.VerifyNone(t)

	var connCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		if connCount.Add(1) == 1 {
			time.Sleep(20 * time.Millisecond)
			_ = conn.Close()
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	catchUpCh := make(chan struct{}, 2)

	mt := NewMasterTicker(uuid.New(), "api-1", "A123", "jwt-1", "feed-1", &fakePublisher{}, nil, nil, WithOrderStreamURI(wsURL))
	mt.SetCatchUpHook(func(ctx context.Context) error {
		catchUpCh <- struct{}{}
		return nil
	})
	mt.Start(context.Background())

	select {
	case <-catchUpCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconnect catch-up hook")
	}

	if err := mt.Stop(); err != nil {
		t.Fatalf("Stop error = %v", err)
	}
}

func TestMasterTicker_OrderDataEnvelopeAndExchUpdateTimestamp(t *testing.T) {
	defer goleak.VerifyNone(t)

	pub := &fakePublisher{ch: make(chan domain.MasterFill, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Non-JSON keepalive and AB00 greeting should be ignored silently
		_ = conn.WriteMessage(websocket.TextMessage, []byte("pong"))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"user-id":"A123","status-code":"200","order-status":"AB00","orderData":{}}`))

		// Nested orderData fill with placement time 10:00:00 and exchange update time 14:35:00
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"user-id": "A123",
			"status-code": "200",
			"order-status": "AB05",
			"orderData": {
				"orderid": "2010200999",
				"uniqueorderid": "uid-999",
				"status": "complete",
				"orderstatus": "complete",
				"exchange": "NFO",
				"symboltoken": "53376",
				"tradingsymbol": "RAW_FALLBACK",
				"transactiontype": "BUY",
				"producttype": "CARRYFORWARD",
				"ordertype": "LIMIT",
				"filledshares": "65",
				"averageprice": 131.75,
				"updatetime": "20-Oct-2026 10:00:00",
				"exchorderupdatetime": "20-Oct-2026 14:35:00",
				"filltime": "14:35:00",
				"ordertag": "ET777"
			}
		}`))

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	masterID := uuid.New()
	mt := NewMasterTicker(masterID, "api-1", "A123", "jwt-1", "feed-1", pub, fakeSymbolResolver{}, nil, WithOrderStreamURI(wsURL))
	mt.Start(context.Background())

	select {
	case fill := <-pub.ch:
		if fill.BrokerOrderID != "2010200999" || fill.Tradingsymbol != "NIFTY03NOV2621000PE" {
			t.Errorf("unexpected fill symbol/id: %+v", fill)
		}
		if fill.OrderTimestamp.Hour() != 14 || fill.OrderTimestamp.Minute() != 35 {
			t.Errorf("OrderTimestamp = %v, want 14:35:00 IST from exchorderupdatetime", fill.OrderTimestamp)
		}
		if fill.FilledQuantity != 65 || !fill.AveragePrice.Equal(decimal.NewFromFloat(131.75)) {
			t.Errorf("unexpected fill qty/price: %+v", fill)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for wrapped orderData MasterFill")
	}

	if err := mt.Stop(); err != nil {
		t.Fatalf("Stop error = %v", err)
	}
}
