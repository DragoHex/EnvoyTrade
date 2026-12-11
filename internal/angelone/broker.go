package angelone

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"

	"github.com/DragoHex/goangelone"
	"github.com/DragoHex/goangelone/models"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// API narrows *goangelone.Client methods required by the Broker adapter (PLAN.md §1).
type API interface {
	PlaceOrder(ctx context.Context, params models.OrderParams) (*models.OrderResponse, error)
	CancelOrder(ctx context.Context, variety, orderID string) (*models.OrderResponse, error)
	GetOrders(ctx context.Context) ([]models.Order, error)
	GetOrderHistory(ctx context.Context, uniqueOrderID string) ([]models.Order, error)
	GetPositions(ctx context.Context) ([]models.Position, error)
}

// InstrumentLookup resolves canonical symbols into Angel One's (ExchangeSegment, SymbolToken, LotSize, TradingSymbol).
type InstrumentLookup interface {
	ResolveForBroker(targetBroker, exchange, tradingsymbol string) (exchangeSegment string, securityID string, lotSize int, targetSymbol string, err error)
}

// Broker implements broker.Broker for Angel One SmartAPI.
type Broker struct {
	api      API
	proxied  bool
	resolver InstrumentLookup
}

// NewBroker constructs an Angel One Broker adapter.
func NewBroker(api API, proxied bool, resolver InstrumentLookup) *Broker {
	return &Broker{
		api:      api,
		proxied:  proxied,
		resolver: resolver,
	}
}

// NewLiveBroker constructs a live Angel One Broker configured with pooled static proxy or direct egress.
func NewLiveBroker(apiKey string, sess *SessionJSON, proxyCfg *goangelone.ProxyConfig, publicIP string, resolver InstrumentLookup) (*Broker, error) {
	var opts []goangelone.Option
	proxied := false
	if proxyCfg != nil && strings.TrimSpace(proxyCfg.Host) != "" {
		httpClient, err := broker.RESTClientFor(broker.ProxyConfig{
			Scheme:       proxyCfg.Scheme,
			Host:         proxyCfg.Host,
			Port:         proxyCfg.Port,
			ClientID:     proxyCfg.ClientID,
			ClientSecret: proxyCfg.ClientSecret,
		})
		if err != nil {
			return nil, fmt.Errorf("build angelone proxy client: %w", err)
		}
		opts = append(opts, goangelone.WithHTTPClient(httpClient))
		proxied = true
	} else {
		opts = append(opts, goangelone.WithHTTPClient(broker.DirectClient()))
	}
	if ip := strings.TrimSpace(publicIP); ip != "" {
		opts = append(opts, goangelone.WithClientIPs("", ip))
	}
	if sess != nil {
		if t := strings.TrimSpace(sess.JWTToken); t != "" {
			opts = append(opts, goangelone.WithAccessToken(t))
		}
		if r := strings.TrimSpace(sess.RefreshToken); r != "" {
			opts = append(opts, goangelone.WithRefreshToken(r))
		}
		if f := strings.TrimSpace(sess.FeedToken); f != "" {
			opts = append(opts, goangelone.WithFeedToken(f))
		}
		if c := strings.TrimSpace(sess.ClientCode); c != "" {
			opts = append(opts, goangelone.WithClientCode(c))
		}
	}

	client := goangelone.NewClient(strings.TrimSpace(apiKey), opts...)
	return NewBroker(client, proxied, resolver), nil
}

// IsProxied returns true when this Broker routes through a dedicated static proxy.
func (b *Broker) IsProxied() bool {
	return b.proxied
}

func mapProductToAngel(product string) string {
	switch strings.ToUpper(strings.TrimSpace(product)) {
	case "CNC", "DELIVERY":
		return "DELIVERY"
	case "MIS", "INTRADAY":
		return "INTRADAY"
	case "NRML", "MARGIN", "CARRYFORWARD":
		return "CARRYFORWARD"
	case "BO":
		return "BO"
	default:
		return "INTRADAY"
	}
}

func mapOrderTypeToAngel(orderType string) string {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case "LIMIT", "L":
		return "LIMIT"
	case "SL", "STOPLOSS_LIMIT":
		return "STOPLOSS_LIMIT"
	case "SL-M", "SLM", "STOPLOSS_MARKET":
		return "STOPLOSS_MARKET"
	default:
		return "MARKET"
	}
}

func mapVarietyToAngel(variety, angelOrderType string) string {
	v := strings.ToUpper(strings.TrimSpace(variety))
	if v == "AMO" || v == "ROBO" || v == "STOPLOSS" {
		return v
	}
	if angelOrderType == "STOPLOSS_LIMIT" || angelOrderType == "STOPLOSS_MARKET" {
		return "STOPLOSS"
	}
	return "NORMAL"
}

func mapExchangeToAngel(seg string) string {
	s := strings.ToUpper(strings.TrimSpace(seg))
	switch {
	case strings.HasPrefix(s, "NFO") || strings.HasPrefix(s, "NSE_FO") || strings.HasPrefix(s, "NSE_FNO"):
		return "NFO"
	case strings.HasPrefix(s, "BFO") || strings.HasPrefix(s, "BSE_FO") || strings.HasPrefix(s, "BSE_FNO"):
		return "BFO"
	case strings.HasPrefix(s, "MCX") || s == "NCO" || s == "NSE_COMM":
		return "MCX"
	case strings.HasPrefix(s, "CDS"):
		return "CDS"
	case strings.HasPrefix(s, "BSE"):
		return "BSE"
	default:
		return "NSE"
	}
}

// NormalizeProduct converts Angel One ProductType to EnvoyTrade canonical CNC/MIS/NRML.
func NormalizeProduct(product string) string {
	switch strings.ToUpper(strings.TrimSpace(product)) {
	case "DELIVERY", "CNC":
		return "CNC"
	case "INTRADAY", "MIS":
		return "MIS"
	case "CARRYFORWARD", "MARGIN", "NRML":
		return "NRML"
	default:
		return strings.ToUpper(strings.TrimSpace(product))
	}
}

// NormalizeExchange converts Angel One exchange codes to canonical NSE/BSE/NFO/BFO/MCX/CDS.
func NormalizeExchange(ex string) string {
	return mapExchangeToAngel(ex)
}

// PlaceOrder translates broker.OrderParams into Angel One OrderParams and executes via static proxy.
func (b *Broker) PlaceOrder(ctx context.Context, variety string, params broker.OrderParams) (broker.OrderResponse, error) {
	if !b.proxied {
		return broker.OrderResponse{}, fmt.Errorf("angelone place order: %w", domain.ErrUnproxiedNotAllowed)
	}
	if params.Quantity <= 0 {
		return broker.OrderResponse{}, fmt.Errorf("angelone place order: %w: quantity must be positive", ErrInvalidInput)
	}
	if b.resolver == nil {
		return broker.OrderResponse{}, fmt.Errorf("angelone place order: %w: instrument resolver not configured", domain.ErrNotFound)
	}

	exSeg, symbolToken, _, targetSym, err := b.resolver.ResolveForBroker("angelone", params.Exchange, params.Tradingsymbol)
	if err != nil {
		return broker.OrderResponse{}, fmt.Errorf("angelone place order: %w", err)
	}
	if strings.TrimSpace(symbolToken) == "" || strings.TrimSpace(targetSym) == "" {
		return broker.OrderResponse{}, fmt.Errorf("angelone place order: %w: unresolved token or symbol for %s:%s", domain.ErrNotFound, params.Exchange, params.Tradingsymbol)
	}

	angelOrderType := mapOrderTypeToAngel(params.OrderType)
	angelVariety := mapVarietyToAngel(variety, angelOrderType)

	req := models.OrderParams{
		Variety:         angelVariety,
		TradingSymbol:   targetSym,
		SymbolToken:     symbolToken,
		TransactionType: strings.ToUpper(strings.TrimSpace(params.TransactionType)),
		Exchange:        mapExchangeToAngel(exSeg),
		OrderType:       angelOrderType,
		ProductType:     mapProductToAngel(params.Product),
		Duration:        "DAY",
		Quantity:        int32(params.Quantity),
		OrderTag:        params.Tag,
	}

	if (angelOrderType == "LIMIT" || angelOrderType == "STOPLOSS_LIMIT") && params.Price > 0 {
		req.Price = decimal.NewFromFloat(params.Price)
	}
	if (angelOrderType == "STOPLOSS_LIMIT" || angelOrderType == "STOPLOSS_MARKET") && params.TriggerPrice > 0 {
		req.TriggerPrice = decimal.NewFromFloat(params.TriggerPrice)
	}

	resp, err := b.api.PlaceOrder(ctx, req)
	if err != nil {
		return broker.OrderResponse{}, fmt.Errorf("angelone place order: %w", TranslateError(err))
	}

	orderID := ""
	if resp != nil {
		orderID = strings.TrimSpace(resp.OrderID)
		if orderID == "" {
			orderID = strings.TrimSpace(resp.UniqueOrderID)
		}
	}
	return broker.OrderResponse{OrderID: orderID}, nil
}

// CancelOrder cancels an open Angel One order via static proxy.
func (b *Broker) CancelOrder(ctx context.Context, variety, orderID string) (broker.OrderResponse, error) {
	if !b.proxied {
		return broker.OrderResponse{}, fmt.Errorf("angelone cancel order: %w", domain.ErrUnproxiedNotAllowed)
	}
	variety = mapVarietyToAngel(variety, "")

	resp, err := b.api.CancelOrder(ctx, variety, orderID)
	if err != nil {
		return broker.OrderResponse{}, fmt.Errorf("angelone cancel order: %w", TranslateError(err))
	}

	id := orderID
	if resp != nil && strings.TrimSpace(resp.OrderID) != "" {
		id = strings.TrimSpace(resp.OrderID)
	}
	return broker.OrderResponse{OrderID: id}, nil
}

// ParseOrderTimestamp returns the first non-zero IST timestamp from broker order timestamp candidates.
func ParseOrderTimestamp(candidates ...string) time.Time {
	for _, candidate := range candidates {
		s := strings.TrimSpace(candidate)
		if s == "" {
			continue
		}
		if ts := domain.ParseIST(s); !ts.IsZero() {
			return ts
		}
		var bt models.BrokerTime
		if err := bt.UnmarshalJSON([]byte(`"` + s + `"`)); err == nil && !bt.IsZero() {
			return bt.In(domain.IST)
		}
	}
	return time.Time{}
}

func parseOrderTimestamp(o models.Order) time.Time {
	return ParseOrderTimestamp(o.ExchOrderUpdate, o.UpdateTime, o.FillTime)
}

func toBrokerOrder(o models.Order) broker.Order {
	raw, _ := json.Marshal(o)
	return broker.Order{
		OrderID:         o.OrderID,
		Exchange:        o.NormalizedExchange(),
		Tradingsymbol:   o.TradingSymbol,
		TransactionType: o.NormalizedTransactionType(),
		Product:         o.NormalizedProduct(),
		OrderType:       o.NormalizedOrderType(),
		Status:          o.NormalizedStatus(),
		StatusMessage:   o.Text,
		Quantity:        int(o.Quantity),
		FilledQuantity:  int(o.FilledShares),
		Price:           o.Price,
		TriggerPrice:    o.TriggerPrice,
		AveragePrice:    o.AveragePrice,
		OrderTimestamp:  parseOrderTimestamp(o),
		Tag:             o.OrderTag,
		RawPayload:      raw,
	}
}

// GetOrders retrieves all orders for the current trading day.
func (b *Broker) GetOrders(ctx context.Context) ([]broker.Order, error) {
	orders, err := b.api.GetOrders(ctx)
	if err != nil {
		return nil, fmt.Errorf("angelone get orders: %w", TranslateError(err))
	}
	out := make([]broker.Order, 0, len(orders))
	for _, o := range orders {
		out = append(out, toBrokerOrder(o))
	}
	return out, nil
}

// GetOpenOrders retrieves non-terminal orders from the order book.
func (b *Broker) GetOpenOrders(ctx context.Context) ([]broker.Order, error) {
	orders, err := b.api.GetOrders(ctx)
	if err != nil {
		return nil, fmt.Errorf("angelone get open orders: %w", TranslateError(err))
	}
	out := make([]broker.Order, 0)
	for _, o := range orders {
		if !o.IsTerminal() {
			out = append(out, toBrokerOrder(o))
		}
	}
	return out, nil
}

// GetOrderHistory resolves order history by UniqueOrderID directly if UUID-shaped, or via GetOrders lookup for OMS OrderID.
func (b *Broker) GetOrderHistory(ctx context.Context, orderID string) ([]broker.Order, error) {
	cleanID := strings.TrimSpace(orderID)
	if cleanID == "" {
		return nil, fmt.Errorf("angelone get order history: %w: empty orderID", ErrInvalidInput)
	}

	if _, err := uuid.Parse(cleanID); err == nil {
		hist, err := b.api.GetOrderHistory(ctx, cleanID)
		if err != nil {
			return nil, fmt.Errorf("angelone get order history: %w", TranslateError(err))
		}
		out := make([]broker.Order, 0, len(hist))
		for _, o := range hist {
			out = append(out, toBrokerOrder(o))
		}
		return out, nil
	}

	orders, err := b.api.GetOrders(ctx)
	if err != nil {
		return nil, fmt.Errorf("angelone get order history: %w", TranslateError(err))
	}
	for _, o := range orders {
		if strings.TrimSpace(o.OrderID) == cleanID {
			if uid := strings.TrimSpace(o.UniqueOrderID); uid != "" {
				if hist, err := b.api.GetOrderHistory(ctx, uid); err == nil && len(hist) > 0 {
					out := make([]broker.Order, 0, len(hist))
					for _, h := range hist {
						out = append(out, toBrokerOrder(h))
					}
					return out, nil
				}
			}
			return []broker.Order{toBrokerOrder(o)}, nil
		}
	}

	return []broker.Order{}, nil
}

// GetPositions retrieves user net positions normalized to EnvoyTrade broker.Position.
func (b *Broker) GetPositions(ctx context.Context) ([]broker.Position, error) {
	positions, err := b.api.GetPositions(ctx)
	if err != nil {
		return nil, fmt.Errorf("angelone get positions: %w", TranslateError(err))
	}
	out := make([]broker.Position, 0, len(positions))
	for _, p := range positions {
		avgPrice := p.AverageBuyPrice()
		if p.NetQuantity() < 0 {
			avgPrice = p.AverageSellPrice()
		}
		avgF, _ := avgPrice.Float64()
		ltpF, _ := p.LTP.Float64()
		pnlF, _ := p.Pnl.Float64()
		unrealF, _ := p.Unrealised.Float64()

		out = append(out, broker.Position{
			Exchange:      NormalizeExchange(p.Exchange),
			Tradingsymbol: p.TradingSymbol,
			Product:       NormalizeProduct(p.ProductType),
			Quantity:      int(p.NetQuantity()),
			AveragePrice:  avgF,
			LastPrice:     ltpF,
			M2M:           unrealF,
			PnL:           pnlF,
		})
	}
	return out, nil
}
