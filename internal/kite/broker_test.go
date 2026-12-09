package kite_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"
	"envoytrade/internal/kite"

	"github.com/shopspring/decimal"
	kiteconnect "github.com/zerodha/gokiteconnect/v4"
	"github.com/zerodha/gokiteconnect/v4/models"
)

type fakeKiteAPI struct {
	placedVariety kiteconnect.OrderParams
	variety       string
	orderID       string
	placeErr      error
	orders        kiteconnect.Orders
	ordersErr     error
	history       []kiteconnect.Order
	historyErr    error
	positions     kiteconnect.Positions
	positionsErr  error
	holdings      kiteconnect.Holdings
	holdingsErr   error
	margins       kiteconnect.AllMargins
	marginsErr    error
}

func (f *fakeKiteAPI) PlaceOrder(variety string, orderParams kiteconnect.OrderParams) (kiteconnect.OrderResponse, error) {
	f.variety = variety
	f.placedVariety = orderParams
	if f.placeErr != nil {
		return kiteconnect.OrderResponse{}, f.placeErr
	}
	return kiteconnect.OrderResponse{OrderID: f.orderID}, nil
}

func (f *fakeKiteAPI) GetOrders() (kiteconnect.Orders, error) {
	if f.ordersErr != nil {
		return nil, f.ordersErr
	}
	return f.orders, nil
}

func (f *fakeKiteAPI) GetOrderHistory(orderID string) ([]kiteconnect.Order, error) {
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	return f.history, nil
}

func (f *fakeKiteAPI) GetPositions() (kiteconnect.Positions, error) {
	if f.positionsErr != nil {
		return kiteconnect.Positions{}, f.positionsErr
	}
	return f.positions, nil
}

func (f *fakeKiteAPI) GetHoldings() (kiteconnect.Holdings, error) {
	if f.holdingsErr != nil {
		return nil, f.holdingsErr
	}
	return f.holdings, nil
}

func (f *fakeKiteAPI) GetUserMargins() (kiteconnect.AllMargins, error) {
	if f.marginsErr != nil {
		return kiteconnect.AllMargins{}, f.marginsErr
	}
	return f.margins, nil
}

func (f *fakeKiteAPI) CancelOrder(variety string, orderID string, parentOrderID *string) (kiteconnect.OrderResponse, error) {
	if f.placeErr != nil {
		return kiteconnect.OrderResponse{}, f.placeErr
	}
	return kiteconnect.OrderResponse{OrderID: orderID}, nil
}

func TestBroker_PlaceOrder_TranslatesAndDelegates(t *testing.T) {
	api := &fakeKiteAPI{orderID: "kite-123"}
	b := kite.NewBroker(api, true)

	params := broker.OrderParams{
		Exchange:        "NFO",
		Tradingsymbol:   "NIFTY26SEP24000CE",
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Quantity:        50,
		Tag:             "idempotent-tag-1",
	}

	resp, err := b.PlaceOrder(context.Background(), "", params)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if resp.OrderID != "kite-123" {
		t.Errorf("OrderID = %q, want %q", resp.OrderID, "kite-123")
	}
	if api.variety != kiteconnect.VarietyRegular {
		t.Errorf("variety = %q, want %q", api.variety, kiteconnect.VarietyRegular)
	}
	if api.placedVariety.Tradingsymbol != params.Tradingsymbol {
		t.Errorf("Tradingsymbol = %q, want %q", api.placedVariety.Tradingsymbol, params.Tradingsymbol)
	}
	if api.placedVariety.Quantity != params.Quantity {
		t.Errorf("Quantity = %d, want %d", api.placedVariety.Quantity, params.Quantity)
	}
	if api.placedVariety.Tag != params.Tag {
		t.Errorf("Tag = %q, want %q", api.placedVariety.Tag, params.Tag)
	}
	if api.placedVariety.MarketProtection != kiteconnect.MarketProtectionAuto {
		t.Errorf("MarketProtection for MARKET = %v, want %v", api.placedVariety.MarketProtection, kiteconnect.MarketProtectionAuto)
	}
}

type fakeResolver struct {
	targetSymbol string
	err          error
}

func (f *fakeResolver) ResolveForBroker(targetBroker, exchange, tradingsymbol string) (string, string, int, string, error) {
	if f.err != nil {
		return "", "", 0, "", f.err
	}
	return exchange, "", 100, f.targetSymbol, nil
}

func TestBroker_PlaceOrder_ResolvesSymbolViaLookup(t *testing.T) {
	api := &fakeKiteAPI{orderID: "kite-123"}
	resolver := &fakeResolver{targetSymbol: "CRUDEOIL26NOV5000PE"}
	b := kite.NewBroker(api, true, resolver)

	params := broker.OrderParams{
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL17NOV265000PE",
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Quantity:        100,
	}

	resp, err := b.PlaceOrder(context.Background(), "", params)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if resp.OrderID != "kite-123" {
		t.Errorf("OrderID = %q, want kite-123", resp.OrderID)
	}
	if api.placedVariety.Tradingsymbol != "CRUDEOIL26NOV5000PE" {
		t.Errorf("Tradingsymbol = %q, want CRUDEOIL26NOV5000PE", api.placedVariety.Tradingsymbol)
	}
}

func TestBroker_PlaceOrder_ResolverErrorFallsBackToOriginalSymbol(t *testing.T) {
	api := &fakeKiteAPI{orderID: "kite-456"}
	resolver := &fakeResolver{err: errors.New("not found")}
	b := kite.NewBroker(api, true, resolver)

	params := broker.OrderParams{
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL17NOV265000PE",
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Quantity:        100,
	}

	resp, err := b.PlaceOrder(context.Background(), "", params)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if resp.OrderID != "kite-456" {
		t.Errorf("OrderID = %q, want kite-456", resp.OrderID)
	}
	if api.placedVariety.Tradingsymbol != "CRUDEOIL17NOV265000PE" {
		t.Errorf("Tradingsymbol = %q, want CRUDEOIL17NOV265000PE", api.placedVariety.Tradingsymbol)
	}
}

func TestBroker_PlaceOrder_NormalizesExchangeAndCashEquities(t *testing.T) {
	api := &fakeKiteAPI{orderID: "kite-789"}
	b := kite.NewBroker(api, true)

	// 1. MCX_FO segment mapped to MCX
	params := broker.OrderParams{
		Exchange:        "MCX_FO",
		Tradingsymbol:   "CRUDEOIL26NOV5000PE",
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Quantity:        100,
	}

	_, err := b.PlaceOrder(context.Background(), "", params)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if api.placedVariety.Exchange != "MCX" {
		t.Errorf("Exchange = %q, want MCX", api.placedVariety.Exchange)
	}

	// 2. NSE_FO segment mapped to NFO
	params2 := broker.OrderParams{
		Exchange:        "NSE_FO",
		Tradingsymbol:   "NIFTY26N0328350CE",
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Quantity:        65,
	}
	_, err = b.PlaceOrder(context.Background(), "", params2)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if api.placedVariety.Exchange != "NFO" {
		t.Errorf("Exchange = %q, want NFO", api.placedVariety.Exchange)
	}

	// 3. Cash Equity RELIANCE-EQ mapped to RELIANCE on NSE
	params3 := broker.OrderParams{
		Exchange:        "NSE",
		Tradingsymbol:   "RELIANCE-EQ",
		TransactionType: "BUY",
		Product:         "CNC",
		OrderType:       "MARKET",
		Quantity:        10,
	}
	_, err = b.PlaceOrder(context.Background(), "", params3)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if api.placedVariety.Tradingsymbol != "RELIANCE" {
		t.Errorf("Tradingsymbol = %q, want RELIANCE (stripped -EQ)", api.placedVariety.Tradingsymbol)
	}
}


func TestBroker_PlaceOrder_LimitOrder_MapsPriceAndTriggerPrice(t *testing.T) {
	api := &fakeKiteAPI{orderID: "kite-limit-1"}
	b := kite.NewBroker(api, true)

	params := broker.OrderParams{
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL26OCT11000CE",
		TransactionType: "SELL",
		Product:         "NRML",
		OrderType:       "LIMIT",
		Quantity:        1,
		Price:           26.5,
		TriggerPrice:    25.0,
		Tag:             "idempotent-tag-limit",
	}

	resp, err := b.PlaceOrder(context.Background(), "", params)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if resp.OrderID != "kite-limit-1" {
		t.Errorf("OrderID = %q, want kite-limit-1", resp.OrderID)
	}
	if api.placedVariety.Price != 26.5 {
		t.Errorf("Price = %v, want 26.5", api.placedVariety.Price)
	}
	if api.placedVariety.TriggerPrice != 25.0 {
		t.Errorf("TriggerPrice = %v, want 25.0", api.placedVariety.TriggerPrice)
	}
	if api.placedVariety.MarketProtection != 0 {
		t.Errorf("MarketProtection for LIMIT = %v, want 0", api.placedVariety.MarketProtection)
	}
}

func TestBroker_PlaceOrder_SLMOrder_SetsMarketProtectionAuto(t *testing.T) {
	api := &fakeKiteAPI{orderID: "kite-slm-1"}
	b := kite.NewBroker(api, true)

	params := broker.OrderParams{
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL26OCT11000CE",
		TransactionType: "SELL",
		Product:         "NRML",
		OrderType:       "SL-M",
		Quantity:        1,
		TriggerPrice:    25.0,
	}

	_, err := b.PlaceOrder(context.Background(), "", params)
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if api.placedVariety.MarketProtection != kiteconnect.MarketProtectionAuto {
		t.Errorf("MarketProtection for SL-M = %v, want %v", api.placedVariety.MarketProtection, kiteconnect.MarketProtectionAuto)
	}
}

func TestBroker_PlaceOrder_PropagatesError(t *testing.T) {
	api := &fakeKiteAPI{placeErr: errors.New("insufficient funds")}
	b := kite.NewBroker(api, true)

	_, err := b.PlaceOrder(context.Background(), "regular", broker.OrderParams{})
	if err == nil {
		t.Fatal("PlaceOrder want error, got nil")
	}
}

func TestBroker_Unproxied_BlocksPlaceAndCancel(t *testing.T) {
	api := &fakeKiteAPI{orderID: "o-unproxied"}
	b := kite.NewBroker(api, false)

	// Mutating operations should be blocked
	_, err := b.PlaceOrder(context.Background(), "regular", broker.OrderParams{})
	if !errors.Is(err, domain.ErrUnproxiedNotAllowed) {
		t.Fatalf("PlaceOrder unproxied error = %v, want %v", err, domain.ErrUnproxiedNotAllowed)
	}

	_, err = b.CancelOrder(context.Background(), "regular", "o-unproxied")
	if !errors.Is(err, domain.ErrUnproxiedNotAllowed) {
		t.Fatalf("CancelOrder unproxied error = %v, want %v", err, domain.ErrUnproxiedNotAllowed)
	}

	// Read operations should still succeed
	orders, err := b.GetOrders(context.Background())
	if err != nil {
		t.Fatalf("GetOrders unproxied failed: %v", err)
	}
	if len(orders) != 0 {
		t.Fatalf("GetOrders unexpected count: %d", len(orders))
	}
}

func TestBroker_GetOrders_And_History(t *testing.T) {
	api := &fakeKiteAPI{
		orders:  kiteconnect.Orders{{OrderID: "o1"}},
		history: []kiteconnect.Order{{OrderID: "o1", Status: "COMPLETE"}},
	}
	b := kite.NewBroker(api, false)

	orders, err := b.GetOrders(context.Background())
	if err != nil {
		t.Fatalf("GetOrders: %v", err)
	}
	if len(orders) != 1 || orders[0].OrderID != "o1" {
		t.Fatalf("unexpected orders: %v", orders)
	}

	hist, err := b.GetOrderHistory(context.Background(), "o1")
	if err != nil {
		t.Fatalf("GetOrderHistory: %v", err)
	}
	if len(hist) != 1 || hist[0].Status != "COMPLETE" {
		t.Fatalf("unexpected history: %v", hist)
	}
}

func TestBroker_GetPositions_Delegates(t *testing.T) {
	api := &fakeKiteAPI{
		positions: kiteconnect.Positions{
			Net: []kiteconnect.Position{
				{Tradingsymbol: "NIFTY26SEP24000CE", Product: "NRML", Quantity: 50, M2M: 250.5},
			},
		},
	}
	b := kite.NewBroker(api, false)

	pos, err := b.GetPositions(context.Background())
	if err != nil {
		t.Fatalf("GetPositions: %v", err)
	}
	if len(pos) != 1 || pos[0].Tradingsymbol != "NIFTY26SEP24000CE" {
		t.Fatalf("unexpected positions: %+v", pos)
	}
}

func TestBroker_GetHoldings_Delegates(t *testing.T) {
	api := &fakeKiteAPI{
		holdings: kiteconnect.Holdings{
			{Tradingsymbol: "INFY", Quantity: 100, AveragePrice: 1500.0},
		},
	}
	b := kite.NewBroker(api, false)

	h, err := b.GetHoldings(context.Background())
	if err != nil {
		t.Fatalf("GetHoldings: %v", err)
	}
	if len(h) != 1 || h[0].Tradingsymbol != "INFY" {
		t.Fatalf("unexpected holdings: %+v", h)
	}
}

func TestBroker_GetUserMargins_Delegates(t *testing.T) {
	api := &fakeKiteAPI{
		margins: kiteconnect.AllMargins{
			Equity: kiteconnect.Margins{
				Available: kiteconnect.AvailableMargins{Cash: 50000.0, LiveBalance: 120000.0},
			},
		},
	}
	b := kite.NewBroker(api, false)

	m, err := b.GetUserMargins(context.Background())
	if err != nil {
		t.Fatalf("GetUserMargins: %v", err)
	}
	if m.Equity.Available.Cash != 50000.0 {
		t.Fatalf("unexpected margins: %+v", m)
	}
}

func TestRESTClientFor_BuildsClient(t *testing.T) {
	cfg := kite.ProxyConfig{
		Scheme:       "http",
		Host:         "proxy.example.com",
		Port:         8080,
		ClientID:     "user",
		ClientSecret: "pass",
	}
	client, err := kite.RESTClientFor(cfg)
	if err != nil {
		t.Fatalf("RESTClientFor: %v", err)
	}
	if client == nil {
		t.Fatal("client is nil")
	}

	badCfg := kite.ProxyConfig{}
	if _, err := kite.RESTClientFor(badCfg); err == nil {
		t.Fatal("RESTClientFor with empty host want error, got nil")
	}
}

func TestBroker_GetOrders_MapsToBrokerOrders(t *testing.T) {
	api := &fakeKiteAPI{
		orders: kiteconnect.Orders{
			{
				OrderID:        "order-101",
				Exchange:       "NSE",
				TradingSymbol:  "INFY",
				TransactionType: "BUY",
				Product:        "CNC",
				OrderType:      "LIMIT",
				Status:         "COMPLETE",
				StatusMessage:  "Executed",
				Quantity:       25,
				FilledQuantity: 25,
				Price:          1450.50,
				TriggerPrice:   0,
				AveragePrice:   1450.50,
				Tag:            "tag-kite",
			},
		},
	}
	b := kite.NewBroker(api, false)

	orders, err := b.GetOrders(context.Background())
	if err != nil {
		t.Fatalf("GetOrders failed: %v", err)
	}
	if len(orders) != 1 {
		t.Fatalf("expected 1 order, got %d", len(orders))
	}
	o := orders[0]
	if o.OrderID != "order-101" || o.Tradingsymbol != "INFY" || o.Exchange != "NSE" {
		t.Errorf("unexpected order info: %s %s:%s", o.OrderID, o.Exchange, o.Tradingsymbol)
	}
	if o.Quantity != 25 || o.FilledQuantity != 25 {
		t.Errorf("quantity = %d, filled = %d", o.Quantity, o.FilledQuantity)
	}
	if !o.AveragePrice.Equal(decimal.NewFromFloat(1450.50)) {
		t.Errorf("average price = %v, want 1450.50", o.AveragePrice)
	}
	if o.Tag != "tag-kite" {
		t.Errorf("tag = %s, want tag-kite", o.Tag)
	}
}

func TestBroker_GetOrders_OrderTimestampPrecedence(t *testing.T) {
	tExchPlace := time.Date(2026, 12, 9, 13, 32, 38, 0, time.UTC)
	tOrder := time.Date(2026, 12, 9, 13, 34, 1, 0, time.UTC)
	tExchUpdate := time.Date(2026, 12, 9, 14, 15, 0, 0, time.UTC)

	api := &fakeKiteAPI{
		orders: kiteconnect.Orders{
			{
				OrderID:                 "kite-exch-update",
				ExchangeUpdateTimestamp: models.Time{Time: tExchUpdate},
				OrderTimestamp:          models.Time{Time: tOrder},
				ExchangeTimestamp:       models.Time{Time: tExchPlace},
			},
			{
				// Negative: ExchangeUpdateTimestamp zero; must use OrderTimestamp, NOT older ExchangeTimestamp.
				OrderID:           "kite-order-ts-over-exch-ts",
				OrderTimestamp:    models.Time{Time: tOrder},
				ExchangeTimestamp: models.Time{Time: tExchPlace},
			},
			{
				// Fallback when only ExchangeTimestamp is set.
				OrderID:           "kite-exch-ts-fallback",
				ExchangeTimestamp: models.Time{Time: tExchPlace},
			},
			{
				OrderID: "kite-zero-ts",
			},
		},
	}
	b := kite.NewBroker(api, false)
	orders, err := b.GetOrders(context.Background())
	if err != nil {
		t.Fatalf("GetOrders failed: %v", err)
	}
	if len(orders) != 4 {
		t.Fatalf("got %d orders, want 4", len(orders))
	}
	if !orders[0].OrderTimestamp.Equal(tExchUpdate) {
		t.Errorf("orders[0].OrderTimestamp = %v, want %v (ExchangeUpdateTimestamp)", orders[0].OrderTimestamp, tExchUpdate)
	}
	if !orders[1].OrderTimestamp.Equal(tOrder) {
		t.Errorf("orders[1].OrderTimestamp = %v, want %v (OrderTimestamp)", orders[1].OrderTimestamp, tOrder)
	}
	if !orders[2].OrderTimestamp.Equal(tExchPlace) {
		t.Errorf("orders[2].OrderTimestamp = %v, want %v (ExchangeTimestamp)", orders[2].OrderTimestamp, tExchPlace)
	}
	if !orders[3].OrderTimestamp.IsZero() {
		t.Errorf("orders[3].OrderTimestamp = %v, want zero", orders[3].OrderTimestamp)
	}
}

func TestBroker_GetOrderHistory_MapsToBrokerOrders(t *testing.T) {
	api := &fakeKiteAPI{
		history: []kiteconnect.Order{
			{
				OrderID:        "order-hist-1",
				Status:         "UPDATE",
				Quantity:       10,
				FilledQuantity: 0,
			},
			{
				OrderID:        "order-hist-1",
				Status:         "COMPLETE",
				Quantity:       10,
				FilledQuantity: 10,
				AveragePrice:   200.0,
			},
		},
	}
	b := kite.NewBroker(api, false)

	history, err := b.GetOrderHistory(context.Background(), "order-hist-1")
	if err != nil {
		t.Fatalf("GetOrderHistory failed: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("expected 2 history entries, got %d", len(history))
	}
	if history[1].Status != "COMPLETE" || history[1].FilledQuantity != 10 {
		t.Errorf("history[1] = %+v", history[1])
	}
}

func TestBroker_GetOrders_PropagatesError(t *testing.T) {
	api := &fakeKiteAPI{ordersErr: errors.New("network timeout")}
	b := kite.NewBroker(api, false)

	_, err := b.GetOrders(context.Background())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestBroker_GetOrderHistory_PropagatesError(t *testing.T) {
	api := &fakeKiteAPI{historyErr: errors.New("unauthorized")}
	b := kite.NewBroker(api, false)

	_, err := b.GetOrderHistory(context.Background(), "order-1")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestBroker_GetOrders_Empty(t *testing.T) {
	api := &fakeKiteAPI{orders: kiteconnect.Orders{}}
	b := kite.NewBroker(api, false)

	orders, err := b.GetOrders(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if orders == nil || len(orders) != 0 {
		t.Fatalf("expected empty non-nil slice, got %+v", orders)
	}
}
