package ws_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/dhan"
	dhanws "envoytrade/internal/dhan/ws"
	"envoytrade/internal/domain"
	"envoytrade/internal/instrument"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
	"go.uber.org/goleak"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

type fakePublisher[T any] struct {
	mu        sync.Mutex
	published []T
	notify    chan struct{}
}

func newFakePublisher[T any]() *fakePublisher[T] {
	return &fakePublisher[T]{
		notify: make(chan struct{}, 16),
	}
}

func (f *fakePublisher[T]) Publish(ctx context.Context, ev T) error {
	f.mu.Lock()
	f.published = append(f.published, ev)
	f.mu.Unlock()
	select {
	case f.notify <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakePublisher[T]) items() []T {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]T, len(f.published))
	copy(out, f.published)
	return out
}

func (f *fakePublisher[T]) waitCount(t *testing.T, want int, timeout time.Duration) []T {
	t.Helper()
	deadline := time.After(timeout)
	for {
		items := f.items()
		if len(items) >= want {
			return items
		}
		select {
		case <-f.notify:
		case <-deadline:
			t.Fatalf("timed out waiting for %d published items, got %d", want, len(f.items()))
			return nil
		}
	}
}

func setupTestResolver(t *testing.T) *dhan.InstrumentResolver {
	t.Helper()
	resolver := dhan.NewInstrumentResolver(nil)
	csvData := `SEM_EXM_EXCH_ID,SEM_SEGMENT,SEM_SMST_SECURITY_ID,SEM_TRADING_SYMBOL,SEM_LOT_UNITS
NSE,E,11536,TATASTEEL,1
NSE,D,53376,NIFTY-Nov2026-21000-PE,65
`
	if err := resolver.LoadFromReader(strings.NewReader(csvData)); err != nil {
		t.Fatalf("setupTestResolver failed: %v", err)
	}
	return resolver
}

type loginReqEnvelope struct {
	LoginReq struct {
		MsgCode  int    `json:"MsgCode"`
		ClientID string `json:"ClientId"`
		Token    string `json:"Token"`
	} `json:"LoginReq"`
	UserType string `json:"UserType"`
}

func readLoginReq(t *testing.T, conn *websocket.Conn) loginReqEnvelope {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read LoginReq failed: %v", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	var env loginReqEnvelope
	if err := json.Unmarshal(msg, &env); err != nil {
		t.Fatalf("unmarshal LoginReq failed: %v (raw=%s)", err, string(msg))
	}
	return env
}

// --- Positive Scenarios ---

func TestMasterTicker_SendsLoginReqAndPublishesOrderAlert(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		gotLogin loginReqEnvelope
		loginMu  sync.Mutex
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		login := readLoginReq(t, conn)
		loginMu.Lock()
		gotLogin = login
		loginMu.Unlock()

		alert := map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":        "1000000001",
				"OrderNo":         "dhan-ws-order-001",
				"CorrelationId":   "tag-ws-1",
				"Status":          "TRADED",
				"TxnType":         "B",
				"Exchange":        "NSE",
				"Segment":         "E",
				"Product":         "C",
				"OrderType":       "LMT",
				"TradingSymbol":   "TATASTEEL",
				"SecurityId":      "11536",
				"Quantity":        50,
				"TradedQty":       50,
				"Price":           120.50,
				"AvgTradedPrice":  120.25,
				"OrderDateTime":   "2026-12-09 10:00:00",
				"LastUpdatedTime": "2026-12-09 10:01:00",
			},
		}
		data, _ := json.Marshal(alert)
		_ = conn.WriteMessage(websocket.TextMessage, data)

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	masterID := uuid.New()
	pub := newFakePublisher[domain.MasterFill]()
	resolver := setupTestResolver(t)

	ticker := dhanws.NewMasterTicker(
		"1000000001",
		"test-jwt-token",
		masterID,
		pub,
		resolver,
		nil,
		dhanws.WithFeedURL(wsURL),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ticker.Start(ctx)
	items := pub.waitCount(t, 1, 2*time.Second)
	_ = ticker.Stop()

	loginMu.Lock()
	defer loginMu.Unlock()
	if gotLogin.LoginReq.MsgCode != 42 ||
		gotLogin.LoginReq.ClientID != "1000000001" ||
		gotLogin.LoginReq.Token != "test-jwt-token" ||
		gotLogin.UserType != "SELF" {
		t.Fatalf("unexpected LoginReq: %+v", gotLogin)
	}

	fill := items[0]
	if fill.MasterID != masterID || fill.BrokerOrderID != "dhan-ws-order-001" {
		t.Errorf("unexpected identity: %+v", fill)
	}
	if fill.Exchange != "NSE" || fill.Tradingsymbol != "TATASTEEL" {
		t.Errorf("got %s:%s, want NSE:TATASTEEL", fill.Exchange, fill.Tradingsymbol)
	}
	if fill.TransactionType != "BUY" {
		t.Errorf("TransactionType = %q, want BUY", fill.TransactionType)
	}
	if fill.Product != "CNC" {
		t.Errorf("Product = %q, want CNC", fill.Product)
	}
	if fill.OrderType != "LIMIT" {
		t.Errorf("OrderType = %q, want LIMIT", fill.OrderType)
	}
	if fill.FilledQuantity != 50 {
		t.Errorf("FilledQuantity = %d, want 50", fill.FilledQuantity)
	}
	if !fill.AveragePrice.Equal(decimal.NewFromFloat(120.25)) {
		t.Errorf("AveragePrice = %s, want 120.25", fill.AveragePrice)
	}
	if fill.Status != domain.TerminalComplete {
		t.Errorf("Status = %q, want %q", fill.Status, domain.TerminalComplete)
	}
}

func TestMasterTicker_ResolvesFnOSymbolAndNormalizesEnums(t *testing.T) {
	defer goleak.VerifyNone(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		alert := map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":       "1000000001",
				"OrderNo":        "dhan-fno-001",
				"CorrelationId":  "tag-fno-1",
				"Status":         "TRADED",
				"TxnType":        "S",
				"Exchange":       "NSE",
				"Segment":        "F",
				"Product":        "M",
				"OrderType":      "MKT",
				"SecurityId":     "53376",
				"Quantity":       65,
				"TradedQty":      65,
				"AvgTradedPrice": 184.00,
			},
		}
		b, _ := json.Marshal(alert)
		_ = conn.WriteMessage(websocket.TextMessage, b)

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	resolver := setupTestResolver(t)

	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, resolver, nil, dhanws.WithFeedURL(wsURL))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ticker.Start(ctx)
	items := pub.waitCount(t, 1, 2*time.Second)
	_ = ticker.Stop()

	fill := items[0]
	if fill.Exchange != "NFO" {
		t.Errorf("Exchange = %q, want NFO", fill.Exchange)
	}
	if fill.Tradingsymbol != "NIFTY-Nov2026-21000-PE" {
		t.Errorf("Tradingsymbol = %q, want NIFTY-Nov2026-21000-PE", fill.Tradingsymbol)
	}
	if fill.TransactionType != "SELL" {
		t.Errorf("TransactionType = %q, want SELL", fill.TransactionType)
	}
	if fill.Product != "NRML" {
		t.Errorf("Product = %q, want NRML", fill.Product)
	}
	if fill.OrderType != "MARKET" {
		t.Errorf("OrderType = %q, want MARKET", fill.OrderType)
	}
}

func TestMasterTicker_TerminalStatuses(t *testing.T) {
	defer goleak.VerifyNone(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		for _, tc := range []struct {
			id     string
			status string
		}{
			{"ord-rej", "REJECTED"},
			{"ord-can", "CANCELLED"},
		} {
			alert := map[string]any{
				"Type": "order_alert",
				"Data": map[string]any{
					"ClientId":   "1000000001",
					"OrderNo":    tc.id,
					"Status":     tc.status,
					"TxnType":    "B",
					"Exchange":   "NSE",
					"Segment":    "E",
					"Product":    "I",
					"OrderType":  "LMT",
					"SecurityId": "11536",
					"Quantity":   10,
					"TradedQty":  0,
				},
			}
			b, _ := json.Marshal(alert)
			_ = conn.WriteMessage(websocket.TextMessage, b)
		}

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL(wsURL))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ticker.Start(ctx)
	items := pub.waitCount(t, 2, 2*time.Second)
	_ = ticker.Stop()

	if items[0].Status != domain.TerminalRejected {
		t.Errorf("first status = %q, want %q", items[0].Status, domain.TerminalRejected)
	}
	if items[1].Status != domain.TerminalCancelled {
		t.Errorf("second status = %q, want %q", items[1].Status, domain.TerminalCancelled)
	}
}

func TestMasterTicker_PingPongKeepalive(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		clientPings atomic.Int32
		clientPongs atomic.Int32
		connCount   atomic.Int32
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connCount.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		conn.SetPingHandler(func(appData string) error {
			clientPings.Add(1)
			return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
		})
		conn.SetPongHandler(func(string) error {
			clientPongs.Add(1)
			return nil
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()

		// Send server ping to verify client responds with Pong, and stay idle > 150ms.
		_ = conn.WriteControl(websocket.PingMessage, []byte("srv-ping"), time.Now().Add(time.Second))
		<-done
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker(
		"1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil,
		dhanws.WithFeedURL(wsURL),
		dhanws.WithPingInterval(40*time.Millisecond),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ticker.Start(ctx)
	time.Sleep(180 * time.Millisecond)
	_ = ticker.Stop()

	if connCount.Load() != 1 {
		t.Errorf("expected single persistent connection during idle keepalive, got %d connections", connCount.Load())
	}
	if clientPings.Load() < 2 {
		t.Errorf("expected >= 2 client ping frames, got %d", clientPings.Load())
	}
	if clientPongs.Load() < 1 {
		t.Errorf("expected >= 1 client pong response to server ping, got %d", clientPongs.Load())
	}
}

func TestMasterTicker_ReconnectsAndInvokesCatchUp(t *testing.T) {
	defer goleak.VerifyNone(t)

	var connNum atomic.Int32
	var catchUpCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connNum.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		if n == 1 {
			// Abruptly close first connection to force reconnect.
			return
		}

		alert := map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":   "1000000001",
				"OrderNo":    "ord-after-reconnect",
				"Status":     "TRADED",
				"TxnType":    "B",
				"Exchange":   "NSE",
				"Segment":    "E",
				"Product":    "C",
				"OrderType":  "MKT",
				"SecurityId": "11536",
				"Quantity":   5,
				"TradedQty":  5,
			},
		}
		b, _ := json.Marshal(alert)
		_ = conn.WriteMessage(websocket.TextMessage, b)

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL(wsURL))
	ticker.SetCatchUpHook(func(ctx context.Context) error {
		catchUpCount.Add(1)
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ticker.Start(ctx)
	items := pub.waitCount(t, 1, 4*time.Second)
	_ = ticker.Stop()

	if items[0].BrokerOrderID != "ord-after-reconnect" {
		t.Errorf("BrokerOrderID = %q, want ord-after-reconnect", items[0].BrokerOrderID)
	}
	if catchUpCount.Load() < 1 {
		t.Errorf("expected catchUp hook to be invoked on reconnect, got %d", catchUpCount.Load())
	}
}

func TestTickerFactory_CreateTicker(t *testing.T) {
	pub := newFakePublisher[domain.MasterFill]()
	resolver := setupTestResolver(t)
	factory := dhanws.NewTickerFactory(pub, resolver, nil)

	// 1. Missing credentials returns nil, nil
	tk, err := factory.CreateTicker(context.Background(), uuid.New(), domain.AccountAuthInfo{}, nil)
	if err != nil || tk != nil {
		t.Errorf("expected nil, nil for empty auth, got tk=%v, err=%v", tk, err)
	}

	// 2. Valid credentials returns Ticker instance
	auth := domain.AccountAuthInfo{
		ApiKey:      "1000000001",
		AccessToken: "test-token",
	}
	tk, err = factory.CreateTicker(context.Background(), uuid.New(), auth, nil)
	if err != nil || tk == nil {
		t.Errorf("expected valid ticker, got tk=%v, err=%v", tk, err)
	}
}

// --- Negative Scenarios ---

func TestMasterTicker_DialFailureRetriesWithoutLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Reserve and immediately close a local port to guarantee deterministic connection refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL("ws://"+addr))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ticker.Start(ctx)
	time.Sleep(120 * time.Millisecond)
	_ = ticker.Stop()

	if got := len(pub.items()); got != 0 {
		t.Errorf("expected 0 fills on dial failure, got %d", got)
	}
}

func TestMasterTicker_BinaryDisconnectFrameLogsAndRetries(t *testing.T) {
	defer goleak.VerifyNone(t)

	var connCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connCount.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		// Send Dhan binary disconnect frame: response code 50 (0x32), len 10, error code 808 (0x0328 little-endian)
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte{50, 10, 0, 40, 3})
		time.Sleep(50 * time.Millisecond)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "bad-tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL(wsURL))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ticker.Start(ctx)
	time.Sleep(150 * time.Millisecond)
	_ = ticker.Stop()

	if got := len(pub.items()); got != 0 {
		t.Errorf("expected 0 fills on auth disconnect, got %d", got)
	}
	if connCount.Load() < 1 {
		t.Errorf("expected at least 1 connection attempt, got %d", connCount.Load())
	}
}

func TestMasterTicker_DropsNonTerminalAndMalformedFrames(t *testing.T) {
	defer goleak.VerifyNone(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		// 1. Malformed JSON
		_ = conn.WriteMessage(websocket.TextMessage, []byte("{not-json"))
		// 2. Non-order_alert type
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"Type":"heartbeat","Data":{}}`))
		// 3. Non-terminal statuses
		for _, status := range []string{"TRANSIT", "PENDING", "OPEN"} {
			b, _ := json.Marshal(map[string]any{
				"Type": "order_alert",
				"Data": map[string]any{
					"ClientId":   "1000000001",
					"OrderNo":    "ord-" + status,
					"Status":     status,
					"TxnType":    "B",
					"Exchange":   "NSE",
					"Segment":    "E",
					"SecurityId": "11536",
				},
			})
			_ = conn.WriteMessage(websocket.TextMessage, b)
		}
		// 4. Valid terminal frame afterwards proves loop stayed healthy
		b, _ := json.Marshal(map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":   "1000000001",
				"OrderNo":    "ord-valid",
				"Status":     "TRADED",
				"TxnType":    "B",
				"Exchange":   "NSE",
				"Segment":    "E",
				"Product":    "I",
				"OrderType":  "MKT",
				"SecurityId": "11536",
				"TradedQty":  10,
			},
		})
		_ = conn.WriteMessage(websocket.TextMessage, b)

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL(wsURL))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ticker.Start(ctx)
	items := pub.waitCount(t, 1, 2*time.Second)
	_ = ticker.Stop()

	if len(items) != 1 || items[0].BrokerOrderID != "ord-valid" {
		t.Errorf("expected only ord-valid to publish, got %+v", items)
	}
}

// --- Edge Scenarios ---

func TestMasterTicker_OrderTimestampPrecedence(t *testing.T) {
	defer goleak.VerifyNone(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		// 1. Both LastUpdatedTime and OrderDateTime present -> prefers LastUpdatedTime
		p1, _ := json.Marshal(map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":        "1000000001",
				"OrderNo":         "DHAN_WS_TS_1",
				"Status":          "TRADED",
				"TxnType":         "S",
				"Exchange":        "NSE",
				"Segment":         "F",
				"Product":         "M",
				"OrderType":       "LMT",
				"SecurityId":      "53376",
				"Quantity":        65,
				"TradedQty":       65,
				"OrderDateTime":   "2026-12-09 10:00:00",
				"LastUpdatedTime": "2026-12-09 14:22:10",
			},
		})
		_ = conn.WriteMessage(websocket.TextMessage, p1)

		// 2. LastUpdatedTime empty -> falls back to OrderDateTime
		p2, _ := json.Marshal(map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":      "1000000001",
				"OrderNo":       "DHAN_WS_TS_2",
				"Status":        "TRADED",
				"TxnType":       "S",
				"Exchange":      "NSE",
				"Segment":       "F",
				"Product":       "M",
				"OrderType":     "LMT",
				"SecurityId":    "53376",
				"Quantity":      65,
				"TradedQty":     65,
				"OrderDateTime": "2026-12-09 11:15:00",
			},
		})
		_ = conn.WriteMessage(websocket.TextMessage, p2)

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL(wsURL))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker.Start(ctx)
	items := pub.waitCount(t, 2, 2*time.Second)
	_ = ticker.Stop()

	want1 := time.Date(2026, 12, 9, 14, 22, 10, 0, domain.IST)
	if !items[0].OrderTimestamp.Equal(want1) {
		t.Errorf("OrderTimestamp[0] = %v, want %v", items[0].OrderTimestamp, want1)
	}
	want2 := time.Date(2026, 12, 9, 11, 15, 0, 0, domain.IST)
	if !items[1].OrderTimestamp.Equal(want2) {
		t.Errorf("OrderTimestamp[1] = %v, want %v", items[1].OrderTimestamp, want2)
	}
}

func TestMasterTicker_AveragePriceFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = readLoginReq(t, conn)

		// AvgTradedPrice == 0, TradedPrice > 0
		p1, _ := json.Marshal(map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":    "1000000001",
				"OrderNo":     "ord-traded-price",
				"Status":      "TRADED",
				"TxnType":     "B",
				"Exchange":    "NSE",
				"Segment":     "E",
				"SecurityId":  "11536",
				"TradedQty":   10,
				"TradedPrice": 155.75,
				"Price":       156.00,
			},
		})
		_ = conn.WriteMessage(websocket.TextMessage, p1)

		// AvgTradedPrice == 0, TradedPrice == 0, Price > 0
		p2, _ := json.Marshal(map[string]any{
			"Type": "order_alert",
			"Data": map[string]any{
				"ClientId":   "1000000001",
				"OrderNo":    "ord-limit-price",
				"Status":     "TRADED",
				"TxnType":    "B",
				"Exchange":   "NSE",
				"Segment":    "E",
				"SecurityId": "11536",
				"TradedQty":  10,
				"Price":      160.25,
			},
		})
		_ = conn.WriteMessage(websocket.TextMessage, p2)

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL(wsURL))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker.Start(ctx)
	items := pub.waitCount(t, 2, 2*time.Second)
	_ = ticker.Stop()

	if !items[0].AveragePrice.Equal(decimal.NewFromFloat(155.75)) {
		t.Errorf("AveragePrice[0] = %s, want 155.75", items[0].AveragePrice)
	}
	if !items[1].AveragePrice.Equal(decimal.NewFromFloat(160.25)) {
		t.Errorf("AveragePrice[1] = %s, want 160.25", items[1].AveragePrice)
	}
}

func TestMasterTicker_ConcurrentStartStopRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000000001", "tok", uuid.New(), pub, setupTestResolver(t), nil, dhanws.WithFeedURL(wsURL))

	ctx, cancel := context.WithCancel(context.Background())
	ticker.Start(ctx)
	time.Sleep(30 * time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = ticker.Stop()
	}()
	go func() {
		defer wg.Done()
		cancel()
	}()
	wg.Wait()
}

type coldCacheDBStore struct {
	dbCalls atomic.Int32
}

func (s *coldCacheDBStore) ActiveFOInstrumentsForCache(context.Context) ([]domain.Instrument, error) {
	return nil, nil
}

func (s *coldCacheDBStore) InstrumentLotSize(context.Context, string, string) (int, error) {
	return 0, domain.ErrNotFound
}

func (s *coldCacheDBStore) InstrumentSecurityID(context.Context, string, string) (string, string, int, error) {
	return "", "", 0, domain.ErrNotFound
}

func (s *coldCacheDBStore) InstrumentSymbolBySecurityIDByBroker(_ context.Context, broker, seg, secID string) (string, string, int, decimal.Decimal, error) {
	s.dbCalls.Add(1)
	if broker == "dhan" && seg == "NSE_FNO" && secID == "147951" {
		return "NFO", "TMPV-Dec2026-270-CE", 1600, decimal.RequireFromString("0.05"), nil
	}
	if secID == "888888" {
		return "", "", 0, decimal.Zero, context.DeadlineExceeded
	}
	return "", "", 0, decimal.Zero, domain.ErrNotFound
}

func TestMasterTicker_ColdCacheDBFallbackAndTruncatedSymbolFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &coldCacheDBStore{}
	cache := instrument.NewCache(100, store, nil)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// 1. Entry trade: cold cache, securityId 147951 -> DB fallback must resolve full symbol
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"Type": "order_alert",
			"Data": {
				"orderNo": "212261211425607",
				"status": "Traded",
				"exchange": "NSE",
				"segment": "D",
				"securityId": "147951",
				"symbol": "TMPV-Dec2026-27",
				"txnType": "B",
				"product": "M",
				"orderType": "LMT",
				"tradedQty": 1600,
				"avgTradedPrice": 6.2
			}
		}`))

		// 2. Exit trade: same securityId 147951 -> must hit updated cache (0 extra DB calls)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"Type": "order_alert",
			"Data": {
				"orderNo": "332261211432607",
				"status": "Traded",
				"exchange": "NSE",
				"segment": "D",
				"securityId": "147951",
				"symbol": "TMPV-Dec2026-27",
				"txnType": "S",
				"product": "M",
				"orderType": "LMT",
				"tradedQty": 1600,
				"avgTradedPrice": 6.35
			}
		}`))

		// 3. Cache+DB miss with Equity <=15 char lowercase "symbol" -> falls back to "SBIN"
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"Type": "order_alert",
			"Data": {
				"orderNo": "400000000000001",
				"status": "Traded",
				"exchange": "NSE",
				"segment": "E",
				"securityId": "999999",
				"symbol": "SBIN",
				"txnType": "B",
				"product": "C",
				"orderType": "MKT",
				"tradedQty": 10,
				"avgTradedPrice": 750.0
			}
		}`))

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000288445", "tok", uuid.New(), pub, cache, nil, dhanws.WithFeedURL(wsURL))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker.Start(ctx)
	items := pub.waitCount(t, 3, 2*time.Second)
	_ = ticker.Stop()

	if items[0].Exchange != "NFO" || items[0].Tradingsymbol != "TMPV-Dec2026-270-CE" {
		t.Errorf("fill[0] = %s:%s, want NFO:TMPV-Dec2026-270-CE", items[0].Exchange, items[0].Tradingsymbol)
	}
	if items[1].Exchange != "NFO" || items[1].Tradingsymbol != "TMPV-Dec2026-270-CE" {
		t.Errorf("fill[1] = %s:%s, want NFO:TMPV-Dec2026-270-CE", items[1].Exchange, items[1].Tradingsymbol)
	}
	if items[2].Exchange != "NSE" || items[2].Tradingsymbol != "SBIN" {
		t.Errorf("fill[2] = %s:%s, want NSE:SBIN", items[2].Exchange, items[2].Tradingsymbol)
	}
	// Expect 1 DB call for 147951 (cached on 2nd) + 1 DB call for unknown 999999 = 2 total
	if got := store.dbCalls.Load(); got != 2 {
		t.Errorf("dbCalls = %d, want 2", got)
	}
}

func TestMasterTicker_DBTimeoutAndTruncatedFOFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &coldCacheDBStore{}
	cache := instrument.NewCache(100, store, nil)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// 1. DB timeout (context.DeadlineExceeded) with truncated F&O "symbol" -> surfaces NFO:TMPV-Dec2026-27 without crashing
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"Type": "order_alert",
			"Data": {
				"orderNo": "500000000000001",
				"status": "Traded",
				"exchange": "NSE",
				"segment": "D",
				"securityId": "888888",
				"symbol": "TMPV-Dec2026-27",
				"txnType": "B",
				"product": "M",
				"orderType": "LMT",
				"tradedQty": 1600,
				"avgTradedPrice": 6.2
			}
		}`))

		// 2. Cache+DB miss with empty symbol/tradingSymbol -> surfaces empty symbol without panic/hang
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"Type": "order_alert",
			"Data": {
				"orderNo": "500000000000002",
				"status": "Traded",
				"exchange": "NSE",
				"segment": "D",
				"securityId": "777777",
				"txnType": "S",
				"product": "M",
				"orderType": "MKT",
				"tradedQty": 1600,
				"avgTradedPrice": 6.3
			}
		}`))

		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	pub := newFakePublisher[domain.MasterFill]()
	ticker := dhanws.NewMasterTicker("1000288445", "tok", uuid.New(), pub, cache, nil, dhanws.WithFeedURL(wsURL))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker.Start(ctx)
	items := pub.waitCount(t, 2, 2*time.Second)
	_ = ticker.Stop()

	if items[0].Exchange != "NFO" || items[0].Tradingsymbol != "TMPV-Dec2026-27" {
		t.Errorf("fill[0] = %s:%s, want NFO:TMPV-Dec2026-27", items[0].Exchange, items[0].Tradingsymbol)
	}
	if items[1].Exchange != "NFO" || items[1].Tradingsymbol != "" {
		t.Errorf("fill[1] = %s:%s, want NFO:''", items[1].Exchange, items[1].Tradingsymbol)
	}
	if got := store.dbCalls.Load(); got != 2 {
		t.Errorf("dbCalls = %d, want 2", got)
	}
}
