package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"envoytrade/internal/angelone"
	"envoytrade/internal/domain"
	"envoytrade/internal/queue"
	"envoytrade/internal/ticker"

	"github.com/DragoHex/goangelone/models"
	"github.com/DragoHex/goangelone/orderstream"
	"github.com/google/uuid"
)

// SymbolResolver maps Angel One's (exchange, symbolToken) to canonical (exchange, tradingsymbol).
type SymbolResolver interface {
	ResolveToSymbol(exchangeSegment, securityID string) (exchange string, tradingsymbol string, err error)
}

// ProxyResolver looks up forward proxy configuration for an IP address.
type ProxyResolver interface {
	ProxyIPByAddress(ctx context.Context, ip string) (domain.ProxyIP, error)
}

// MasterTickerOption configures MasterTicker behavior.
type MasterTickerOption func(*MasterTicker)

// WithOrderStreamURI overrides the default order update WebSocket URI (used in tests).
func WithOrderStreamURI(uri string) MasterTickerOption {
	return func(t *MasterTicker) {
		t.wsURI = uri
	}
}

// WithProxyURL configures static forward proxy tunneling for the order stream WebSocket.
func WithProxyURL(proxyURL string) MasterTickerOption {
	return func(t *MasterTicker) {
		t.proxyURL = proxyURL
	}
}

// MasterTicker streams real-time order updates for an Angel One master account.
type MasterTicker struct {
	masterID   uuid.UUID
	apiKey     string
	clientCode string
	jwtToken   string
	feedToken  string
	wsURI      string
	proxyURL   string
	queue      queue.Publisher[domain.MasterFill]
	resolver   SymbolResolver
	catchUp    func(context.Context) error
	logger     *slog.Logger

	client *orderstream.OrderStream
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
}

// NewMasterTicker creates an initialized Angel One MasterTicker.
func NewMasterTicker(
	masterID uuid.UUID,
	apiKey string,
	clientCode string,
	jwtToken string,
	feedToken string,
	queue queue.Publisher[domain.MasterFill],
	resolver SymbolResolver,
	logger *slog.Logger,
	opts ...MasterTickerOption,
) *MasterTicker {
	t := &MasterTicker{
		masterID:   masterID,
		apiKey:     apiKey,
		clientCode: clientCode,
		jwtToken:   jwtToken,
		feedToken:  feedToken,
		queue:      queue,
		resolver:   resolver,
		logger:     logger,
	}
	for _, opt := range opts {
		opt(t)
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

// Start initiates the Angel One Smart Order Update WebSocket stream.
func (t *MasterTicker) Start(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()

	opts := []orderstream.OrderStreamOption{
		orderstream.WithAutoReconnect(true),
	}
	if t.apiKey != "" {
		opts = append(opts, orderstream.WithAPIKey(t.apiKey))
	}
	if t.clientCode != "" {
		opts = append(opts, orderstream.WithClientCode(t.clientCode))
	}
	if t.feedToken != "" {
		opts = append(opts, orderstream.WithFeedToken(t.feedToken))
	}
	if t.wsURI != "" {
		opts = append(opts, orderstream.WithOrderStreamURI(t.wsURI))
	}
	if t.proxyURL != "" {
		opts = append(opts, orderstream.WithOrderStreamProxyURL(t.proxyURL))
	}

	client := orderstream.NewOrderStream(t.jwtToken, opts...)
	client.OnConnect(func() {
		t.log().Info("angelone ws: master ticker connected", "master_id", t.masterID)
	})
	client.OnReconnected(func() {
		t.log().Info("angelone ws: master ticker reconnected", "master_id", t.masterID)
		t.mu.Lock()
		hook := t.catchUp
		t.mu.Unlock()
		if hook != nil {
			t.wg.Add(1)
			go func() {
				defer t.wg.Done()
				if err := hook(context.Background()); err != nil {
					t.log().Warn("angelone ws: catch-up hook failed", "error", err)
				}
			}()
		}
	})
	client.OnOrderUpdate(func(update orderstream.OrderUpdate) {
		t.handleOrderUpdate(update)
	})
	client.OnReconnect(func(attempt int, delay time.Duration) {
		t.log().Debug("angelone ws: order stream retrying connection", "master_id", t.masterID, "attempt", attempt, "delay", delay)
	})
	client.OnError(func(err error) {
		t.log().Warn("angelone ws: order stream error", "error", err)
	})

	t.client = client
	runCtx, cancel := context.WithCancel(ctx)
	t.cancel = cancel

	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		backoff := time.Second
		for {
			if runCtx.Err() != nil {
				return
			}
			dialCtx, dialCancel := context.WithTimeout(runCtx, 10*time.Second)
			err := client.Connect(dialCtx)
			dialCancel()
			if err == nil {
				return
			}
			t.log().Warn("angelone ws: initial connect failed, retrying", "master_id", t.masterID, "error", err)
			timer := time.NewTimer(backoff)
			select {
			case <-runCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}()
}

// Stop terminates the WebSocket stream and waits for all background goroutines to exit.
func (t *MasterTicker) Stop() error {
	t.mu.Lock()
	cancel := t.cancel
	client := t.client
	t.cancel = nil
	t.client = nil
	t.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var err error
	if client != nil {
		err = client.Close()
	}
	t.wg.Wait()
	return err
}

func (t *MasterTicker) handleOrderUpdate(update orderstream.OrderUpdate) {
	if !update.IsTerminal() {
		return
	}

	normStatus := update.NormalizedStatus()
	exchange := angelone.NormalizeExchange(update.Exchange)
	tradingsymbol := strings.TrimSpace(update.TradingSymbol)

	if t.resolver != nil && strings.TrimSpace(update.SymbolToken) != "" {
		seg := strings.TrimSpace(update.Exchange)
		if seg == "" {
			seg = exchange
		}
		if ex, sym, err := t.resolver.ResolveToSymbol(seg, update.SymbolToken); err == nil {
			exchange = ex
			tradingsymbol = sym
		}
	}

	ts := domain.NowIST()
	if rawTS := strings.TrimSpace(update.UpdateTime); rawTS != "" {
		if parsed := domain.ParseIST(rawTS); !parsed.IsZero() {
			ts = parsed
		} else {
			var bt models.BrokerTime
			if err := bt.UnmarshalJSON([]byte(`"` + rawTS + `"`)); err == nil && !bt.IsZero() {
				ts = bt.In(domain.IST)
			}
		}
	}

	txType := "BUY"
	switch strings.ToUpper(strings.TrimSpace(update.TransactionType)) {
	case "S", "SELL":
		txType = "SELL"
	}

	orderType := "MARKET"
	switch strings.ToUpper(strings.TrimSpace(update.OrderType)) {
	case "LIMIT", "L":
		orderType = "LIMIT"
	case "STOPLOSS_LIMIT", "SL":
		orderType = "SL"
	case "STOPLOSS_MARKET", "SL-M", "SLM":
		orderType = "SL-M"
	}

	raw, _ := json.Marshal(update)

	fill := domain.MasterFill{
		MasterID:        t.masterID,
		BrokerOrderID:   update.OrderID,
		Exchange:        exchange,
		Tradingsymbol:   tradingsymbol,
		TransactionType: txType,
		Product:         angelone.NormalizeProduct(update.ProductType),
		OrderType:       orderType,
		FilledQuantity:  int(update.FilledShares),
		Price:           update.AveragePrice,
		AveragePrice:    update.AveragePrice,
		Status:          normStatus,
		OrderTimestamp:  ts,
		RawPayload:      raw,
		Tag:             update.OrderTag,
	}

	if t.queue != nil {
		if err := t.queue.Publish(context.Background(), fill); err != nil {
			t.log().Error("angelone ws: failed to publish master fill", "order_id", update.OrderID, "error", err)
		}
	}
}

// TickerFactory implements ticker.Factory for Angel One master accounts.
type TickerFactory struct {
	queue         queue.Publisher[domain.MasterFill]
	resolver      SymbolResolver
	proxyResolver ProxyResolver
	logger        *slog.Logger
}

// NewMasterTickerFactory creates a ticker.Factory for Angel One master accounts.
func NewMasterTickerFactory(
	queue queue.Publisher[domain.MasterFill],
	resolver SymbolResolver,
	logger *slog.Logger,
) *TickerFactory {
	return &TickerFactory{
		queue:    queue,
		resolver: resolver,
		logger:   logger,
	}
}

// SetProxyResolver configures proxy lookup for master WebSocket connections.
func (f *TickerFactory) SetProxyResolver(resolver ProxyResolver) {
	f.proxyResolver = resolver
}

// CreateTicker satisfies ticker.Factory.
func (f *TickerFactory) CreateTicker(
	ctx context.Context,
	masterID uuid.UUID,
	auth domain.AccountAuthInfo,
	catchUp func(context.Context) error,
) (ticker.Ticker, error) {
	if strings.TrimSpace(auth.AccessToken) == "" {
		return nil, nil
	}

	sess, err := angelone.DeserializeSession(auth.AccessToken)
	if err != nil || strings.TrimSpace(sess.JWTToken) == "" {
		return nil, fmt.Errorf("%w: invalid Angel One session token for ticker", domain.ErrAuthExpired)
	}

	var opts []MasterTickerOption
	if f.proxyResolver != nil && auth.IPAddress != "" {
		if proxy, err := f.proxyResolver.ProxyIPByAddress(ctx, auth.IPAddress); err == nil {
			u := &url.URL{
				Scheme: "https",
				Host:   proxy.Host + ":" + strconv.Itoa(proxy.Port),
			}
			if proxy.Username != "" {
				u.User = url.UserPassword(proxy.Username, proxy.Password)
			}
			opts = append(opts, WithProxyURL(u.String()))
		}
	}

	clientCode := strings.TrimSpace(sess.ClientCode)
	if clientCode == "" {
		clientCode = strings.TrimSpace(auth.BrokerAccountID)
	}

	t := NewMasterTicker(
		masterID,
		auth.ApiKey,
		clientCode,
		sess.JWTToken,
		sess.FeedToken,
		f.queue,
		f.resolver,
		f.logger,
		opts...,
	)
	t.SetCatchUpHook(catchUp)
	return t, nil
}
