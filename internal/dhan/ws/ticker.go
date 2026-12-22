package ws

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"strings"
	"sync"
	"time"

	"envoytrade/internal/dhan"
	dhancallback "envoytrade/internal/dhan/callback"
	"envoytrade/internal/domain"
	"envoytrade/internal/queue"
	"envoytrade/internal/ticker"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
)

const (
	// DefaultOrderUpdateURL is DhanHQ v2 Live Order Update WebSocket endpoint.
	DefaultOrderUpdateURL = "wss://api-order-update.dhan.co"
	defaultPingInterval   = 30 * time.Second
	maxReconnectBackoff   = 30 * time.Second
)

// SymbolResolver maps Dhan's (exchangeSegment, securityID) to canonical (exchange, tradingsymbol).
type SymbolResolver interface {
	ResolveToSymbol(exchangeSegment, securityID string) (exchange string, tradingsymbol string, err error)
}

// MasterTickerOption configures MasterTicker behavior.
type MasterTickerOption func(*MasterTicker)

// WithFeedURL overrides the default WebSocket endpoint for testing or private clusters.
func WithFeedURL(feedURL string) MasterTickerOption {
	return func(t *MasterTicker) {
		t.feedURL = feedURL
	}
}

// WithPingInterval overrides the WebSocket Ping keepalive interval (used in tests).
func WithPingInterval(d time.Duration) MasterTickerOption {
	return func(t *MasterTicker) {
		if d > 0 {
			t.pingInterval = d
		}
	}
}

type dhanLoginReq struct {
	LoginReq dhanLoginPayload `json:"LoginReq"`
	UserType string           `json:"UserType"`
}

type dhanLoginPayload struct {
	MsgCode  int    `json:"MsgCode"`
	ClientID string `json:"ClientId"`
	Token    string `json:"Token"`
}

type dhanOrderAlertEnvelope struct {
	Type string              `json:"Type"`
	Data dhanOrderAlertData  `json:"Data"`
}

type dhanOrderAlertData struct {
	ClientID        string          `json:"ClientId"`
	OrderNo         string          `json:"OrderNo"`
	ExchOrderNo     string          `json:"ExchOrderNo"`
	CorrelationID   string          `json:"CorrelationId"`
	Exchange        string          `json:"Exchange"`
	Segment         string          `json:"Segment"`
	SecurityID      string          `json:"SecurityId"`
	TradingSymbol   string          `json:"TradingSymbol"`
	Symbol          string          `json:"symbol"`
	Product         string          `json:"Product"`
	TxnType         string          `json:"TxnType"`
	OrderType       string          `json:"OrderType"`
	Validity        string          `json:"Validity"`
	Quantity        int32           `json:"Quantity"`
	TradedQty       int32           `json:"TradedQty"`
	Price           decimal.Decimal `json:"Price"`
	TriggerPrice    decimal.Decimal `json:"TriggerPrice"`
	TradedPrice     decimal.Decimal `json:"TradedPrice"`
	AvgTradedPrice  decimal.Decimal `json:"AvgTradedPrice"`
	Status          string          `json:"Status"`
	OrderDateTime   string          `json:"OrderDateTime"`
	LastUpdatedTime string          `json:"LastUpdatedTime"`
	Remarks         string          `json:"Remarks"`
}

// MasterTicker manages a direct WebSocket connection to Dhan's Live Order Update stream for a master account.
type MasterTicker struct {
	clientID     string
	accessToken  string
	masterID     uuid.UUID
	queue        queue.Publisher[domain.MasterFill]
	resolver     SymbolResolver
	catchUp      func(context.Context) error
	logger       *slog.Logger
	feedURL      string
	pingInterval time.Duration

	mu     sync.Mutex
	conn   *websocket.Conn
	cancel context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

// NewMasterTicker creates a new initialized MasterTicker.
func NewMasterTicker(
	clientID string,
	accessToken string,
	masterID uuid.UUID,
	queue queue.Publisher[domain.MasterFill],
	resolver SymbolResolver,
	logger *slog.Logger,
	opts ...MasterTickerOption,
) *MasterTicker {
	t := &MasterTicker{
		clientID:     clientID,
		accessToken:  accessToken,
		masterID:     masterID,
		queue:        queue,
		resolver:     resolver,
		logger:       logger,
		feedURL:      DefaultOrderUpdateURL,
		pingInterval: defaultPingInterval,
	}

	for _, opt := range opts {
		opt(t)
	}
	if strings.TrimSpace(t.feedURL) == "" {
		t.feedURL = DefaultOrderUpdateURL
	}

	return t
}

func (t *MasterTicker) log() *slog.Logger {
	if t.logger != nil {
		return t.logger
	}
	return slog.Default()
}

// SetCatchUpHook sets the reconciliation hook invoked upon WebSocket reconnection.
func (t *MasterTicker) SetCatchUpHook(hook func(context.Context) error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.catchUp = hook
}

// Start initiates the WebSocket reader, keepalive, and reconnect loop in the background.
func (t *MasterTicker) Start(ctx context.Context) {
	t.mu.Lock()
	runCtx, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	t.closed = false
	t.wg.Add(1)
	t.mu.Unlock()

	go t.serveLoop(runCtx)
}

// Stop closes the WebSocket connection and waits for all background goroutines to exit.
func (t *MasterTicker) Stop() error {
	t.mu.Lock()
	t.closed = true
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	if t.conn != nil {
		_ = t.conn.Close()
		t.conn = nil
	}
	t.mu.Unlock()

	t.wg.Wait()
	return nil
}

func (t *MasterTicker) isStopped(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	return closed
}

func (t *MasterTicker) serveLoop(ctx context.Context) {
	defer t.wg.Done()

	backoff := time.Second
	connectedOnce := false

	for !t.isStopped(ctx) {
		err := t.connectAndRead(ctx, &connectedOnce)
		if t.isStopped(ctx) {
			return
		}
		if err != nil {
			t.log().Warn("dhan ws: connection closed or failed", "master_id", t.masterID, "error", err)
		}

		delay := backoff + time.Duration(rand.Intn(500))*time.Millisecond
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}

		backoff *= 2
		if backoff > maxReconnectBackoff {
			backoff = maxReconnectBackoff
		}
	}
}

func (t *MasterTicker) connectAndRead(ctx context.Context, connectedOnce *bool) error {
	dialer := &websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	conn, _, err := dialer.DialContext(ctx, t.feedURL, nil)
	if err != nil {
		return fmt.Errorf("dial websocket: %w", err)
	}

	t.mu.Lock()
	if t.closed || ctx.Err() != nil {
		t.mu.Unlock()
		_ = conn.Close()
		return nil
	}
	t.conn = conn
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		if t.conn == conn {
			t.conn = nil
		}
		t.mu.Unlock()
		_ = conn.Close()
	}()

	conn.SetPingHandler(func(appData string) error {
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
	})

	loginPayload, err := json.Marshal(dhanLoginReq{
		LoginReq: dhanLoginPayload{
			MsgCode:  42,
			ClientID: t.clientID,
			Token:    t.accessToken,
		},
		UserType: "SELF",
	})
	if err != nil {
		return fmt.Errorf("marshal LoginReq: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, loginPayload); err != nil {
		return fmt.Errorf("send LoginReq: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	if !*connectedOnce {
		*connectedOnce = true
		t.log().Info("dhan ws: master ticker connected", "master_id", t.masterID)
	} else {
		t.log().Info("dhan ws: master ticker reconnected", "master_id", t.masterID)
		t.triggerCatchUp(ctx)
	}

	readDone := make(chan struct{})
	var pingWG sync.WaitGroup
	pingWG.Add(1)
	go func() {
		defer pingWG.Done()
		t.pingLoop(ctx, conn, readDone)
	}()

	defer func() {
		close(readDone)
		pingWG.Wait()
	}()

	for {
		if t.isStopped(ctx) {
			return nil
		}
		msgType, msg, err := conn.ReadMessage()
		if err != nil {
			if t.isStopped(ctx) {
				return nil
			}
			return fmt.Errorf("read message: %w", err)
		}

		switch msgType {
		case websocket.BinaryMessage:
			if len(msg) >= 5 && msg[0] == 50 {
				code := binary.LittleEndian.Uint16(msg[3:5])
				return fmt.Errorf("server disconnect (code=%d)", code)
			}
		case websocket.TextMessage:
			t.handleTextMessage(msg)
		}
	}
}

func (t *MasterTicker) pingLoop(ctx context.Context, conn *websocket.Conn, readDone <-chan struct{}) {
	ticker := time.NewTicker(t.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-readDone:
			return
		case <-ticker.C:
			if err := conn.WriteControl(websocket.PingMessage, []byte("keepalive"), time.Now().Add(2*time.Second)); err != nil {
				return
			}
		}
	}
}

func (t *MasterTicker) triggerCatchUp(ctx context.Context) {
	t.mu.Lock()
	hook := t.catchUp
	t.mu.Unlock()
	if hook == nil {
		return
	}

	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		if err := hook(ctx); err != nil && !t.isStopped(ctx) {
			t.log().Warn("dhan ws: catch-up hook failed", "master_id", t.masterID, "error", err)
		}
	}()
}

func (t *MasterTicker) handleTextMessage(msg []byte) {
	var env dhanOrderAlertEnvelope
	if err := json.Unmarshal(msg, &env); err != nil {
		t.log().Debug("dhan ws: ignoring malformed text frame", "master_id", t.masterID, "error", err)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(env.Type), "order_alert") {
		return
	}
	t.handleOrderAlert(env.Data, msg)
}

func (t *MasterTicker) handleOrderAlert(data dhanOrderAlertData, raw []byte) {
	canonicalStatus := mapOrderAlertStatus(data.Status)
	if !domain.IsTerminal(canonicalStatus) {
		return
	}

	exSegment := dhan.MapExchangeSegment(data.Exchange, data.Segment)
	var exchange, symbol string
	if t.resolver != nil && exSegment != "" && data.SecurityID != "" {
		var ex, sym string
		var err error
		if br, ok := t.resolver.(interface {
			ResolveToSymbolForBroker(broker, exchangeSegment, securityID string) (string, string, error)
		}); ok {
			ex, sym, err = br.ResolveToSymbolForBroker("dhan", exSegment, data.SecurityID)
		} else {
			ex, sym, err = t.resolver.ResolveToSymbol(exSegment, data.SecurityID)
		}
		if err == nil {
			exchange = ex
			symbol = sym
		}
	}
	if symbol == "" {
		symbol = strings.TrimSpace(data.TradingSymbol)
	}
	if symbol == "" {
		symbol = strings.TrimSpace(data.Symbol)
	}
	if exchange == "" {
		exchange = normalizeDhanExchange(data.Exchange, data.Segment)
	}

	ts := domain.ParseFirstIST(data.LastUpdatedTime, data.OrderDateTime)
	if ts.IsZero() {
		ts = domain.NowIST()
	}

	avgPrice := data.AvgTradedPrice
	if avgPrice.IsZero() && !data.TradedPrice.IsZero() {
		avgPrice = data.TradedPrice
	}
	if avgPrice.IsZero() && !data.Price.IsZero() {
		avgPrice = data.Price
	}

	fill := domain.MasterFill{
		MasterID:        t.masterID,
		BrokerOrderID:   data.OrderNo,
		Exchange:        exchange,
		Tradingsymbol:   symbol,
		TransactionType: normalizeDhanTxnType(data.TxnType),
		Product:         normalizeDhanProduct(data.Product),
		OrderType:       normalizeDhanOrderType(data.OrderType),
		FilledQuantity:  int(data.TradedQty),
		Price:           data.Price,
		TriggerPrice:    data.TriggerPrice,
		AveragePrice:    avgPrice,
		Status:          canonicalStatus,
		OrderTimestamp:  ts,
		RawPayload:      raw,
		Tag:             data.CorrelationID,
	}

	if t.queue != nil {
		if err := t.queue.Publish(context.Background(), fill); err != nil {
			t.log().Warn("dhan ws: failed to publish master fill", "master_id", t.masterID, "error", err)
		}
	}
}

func mapOrderAlertStatus(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "FILLED" {
		return domain.TerminalComplete
	}
	return dhancallback.MapTerminalStatus(s)
}

func normalizeDhanExchange(exchange, segment string) string {
	ex := strings.ToUpper(strings.TrimSpace(exchange))
	seg := strings.ToUpper(strings.TrimSpace(segment))
	if ex == "NSE" && (seg == "F" || seg == "D") {
		return "NFO"
	}
	if ex != "" {
		return ex
	}
	return "NSE"
}

func normalizeDhanTxnType(txn string) string {
	switch strings.ToUpper(strings.TrimSpace(txn)) {
	case "B", "BUY":
		return "BUY"
	case "S", "SELL":
		return "SELL"
	default:
		return strings.ToUpper(strings.TrimSpace(txn))
	}
}

func normalizeDhanProduct(product string) string {
	switch strings.ToUpper(strings.TrimSpace(product)) {
	case "C", "CNC":
		return "CNC"
	case "I", "INTRA", "INTRADAY":
		return "MIS"
	case "M", "MARGIN":
		return "NRML"
	case "F", "MTF":
		return "MTF"
	case "CO":
		return "CO"
	case "BO":
		return "BO"
	default:
		return domain.NormalizeProduct(product)
	}
}

func normalizeDhanOrderType(orderType string) string {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case "LMT", "LIMIT":
		return "LIMIT"
	case "MKT", "MARKET":
		return "MARKET"
	case "SL", "STOP_LOSS":
		return "STOP_LOSS"
	case "SLM", "SL-M", "STOP_LOSS_MARKET":
		return "STOP_LOSS_MARKET"
	default:
		return strings.ToUpper(strings.TrimSpace(orderType))
	}
}

// TickerFactory produces master WebSocket ticker instances for Dhan master accounts.
type TickerFactory struct {
	queue    queue.Publisher[domain.MasterFill]
	resolver SymbolResolver
	logger   *slog.Logger
	feedURL  string
}

// NewTickerFactory creates a new Dhan TickerFactory.
func NewTickerFactory(queue queue.Publisher[domain.MasterFill], resolver SymbolResolver, logger *slog.Logger) *TickerFactory {
	return &TickerFactory{
		queue:    queue,
		resolver: resolver,
		logger:   logger,
	}
}

// SetFeedURL overrides default Dhan order-update URL for testing.
func (f *TickerFactory) SetFeedURL(url string) {
	f.feedURL = url
}

// CreateTicker creates an isolated direct WebSocket ticker for a Dhan master account.
// If auth credentials (BrokerAccountID/ApiKey or AccessToken) are missing, it returns nil, nil to skip.
func (f *TickerFactory) CreateTicker(
	ctx context.Context,
	masterID uuid.UUID,
	auth domain.AccountAuthInfo,
	catchUp func(context.Context) error,
) (ticker.Ticker, error) {
	clientID := strings.TrimSpace(auth.BrokerAccountID)
	if clientID == "" {
		clientID = strings.TrimSpace(auth.ApiKey)
	}
	token := strings.TrimSpace(auth.AccessToken)

	if clientID == "" || token == "" {
		return nil, nil
	}

	var opts []MasterTickerOption
	if f.feedURL != "" {
		opts = append(opts, WithFeedURL(f.feedURL))
	}

	masterTicker := NewMasterTicker(clientID, token, masterID, f.queue, f.resolver, f.logger, opts...)
	if catchUp != nil {
		masterTicker.SetCatchUpHook(catchUp)
	}

	return masterTicker, nil
}
