package angelone

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"

	"github.com/DragoHex/goangelone"
	"github.com/DragoHex/goangelone/models"
	"github.com/shopspring/decimal"
)

type fakeBrokerAPI struct {
	placeFn   func(ctx context.Context, params models.OrderParams) (*models.OrderResponse, error)
	cancelFn  func(ctx context.Context, variety, orderID string) (*models.OrderResponse, error)
	ordersFn  func(ctx context.Context) ([]models.Order, error)
	historyFn func(ctx context.Context, uniqueOrderID string) ([]models.Order, error)
	posFn     func(ctx context.Context) ([]models.Position, error)
}

func (f *fakeBrokerAPI) PlaceOrder(ctx context.Context, params models.OrderParams) (*models.OrderResponse, error) {
	return f.placeFn(ctx, params)
}
func (f *fakeBrokerAPI) CancelOrder(ctx context.Context, variety, orderID string) (*models.OrderResponse, error) {
	return f.cancelFn(ctx, variety, orderID)
}
func (f *fakeBrokerAPI) GetOrders(ctx context.Context) ([]models.Order, error) {
	return f.ordersFn(ctx)
}
func (f *fakeBrokerAPI) GetOrderHistory(ctx context.Context, uid string) ([]models.Order, error) {
	return f.historyFn(ctx, uid)
}
func (f *fakeBrokerAPI) GetPositions(ctx context.Context) ([]models.Position, error) {
	return f.posFn(ctx)
}

type fakeResolver struct {
	exSeg     string
	secID     string
	lotSize   int
	targetSym string
	err       error
}

func (f fakeResolver) ResolveForBroker(targetBroker, exchange, tradingsymbol string) (string, string, int, string, error) {
	return f.exSeg, f.secID, f.lotSize, f.targetSym, f.err
}

func TestBroker_PlaceOrder_UnproxiedBlocked(t *testing.T) {
	called := false
	b := NewBroker(&fakeBrokerAPI{
		placeFn: func(ctx context.Context, p models.OrderParams) (*models.OrderResponse, error) {
			called = true
			return nil, nil
		},
	}, false, fakeResolver{exSeg: "NSE", secID: "3045", targetSym: "SBIN-EQ"})

	_, err := b.PlaceOrder(context.Background(), "", broker.OrderParams{
		Exchange:        "NSE",
		Tradingsymbol:   "SBIN",
		TransactionType: "BUY",
		Product:         "CNC",
		OrderType:       "MARKET",
		Quantity:        1,
	})
	if !errors.Is(err, domain.ErrUnproxiedNotAllowed) {
		t.Fatalf("expected ErrUnproxiedNotAllowed, got %v", err)
	}
	if called {
		t.Error("expected 0 API calls when unproxied")
	}
}

func TestBroker_PlaceOrder_MappingsAndTags(t *testing.T) {
	var captured models.OrderParams
	b := NewBroker(&fakeBrokerAPI{
		placeFn: func(ctx context.Context, p models.OrderParams) (*models.OrderResponse, error) {
			captured = p
			return &models.OrderResponse{OrderID: "2010200001", UniqueOrderID: "05ebf91b-bea4-4a1d-b0f2-4259606570e3"}, nil
		},
	}, true, fakeResolver{exSeg: "NFO", secID: "53376", lotSize: 65, targetSym: "NIFTY03NOV2621000PE"})

	resp, err := b.PlaceOrder(context.Background(), "", broker.OrderParams{
		Exchange:        "NFO",
		Tradingsymbol:   "NIFTY26N0321000PE",
		TransactionType: "SELL",
		Product:         "NRML",
		OrderType:       "SL",
		Quantity:        65,
		Price:           120.5,
		TriggerPrice:    121.0,
		Tag:             "ET1234567890",
	})
	if err != nil {
		t.Fatalf("PlaceOrder error = %v", err)
	}
	if resp.OrderID != "2010200001" {
		t.Errorf("OrderID = %q, want 2010200001", resp.OrderID)
	}
	if captured.SymbolToken != "53376" || captured.TradingSymbol != "NIFTY03NOV2621000PE" {
		t.Errorf("unexpected token/symbol: %+v", captured)
	}
	if captured.ProductType != "CARRYFORWARD" || captured.OrderType != "STOPLOSS_LIMIT" || captured.Variety != "STOPLOSS" {
		t.Errorf("unexpected enum mapping: %+v", captured)
	}
	if captured.OrderTag != "ET1234567890" || !captured.Price.Equal(decimal.NewFromFloat(120.5)) || !captured.TriggerPrice.Equal(decimal.NewFromFloat(121.0)) {
		t.Errorf("unexpected prices/tag: %+v", captured)
	}
}

func TestBroker_PlaceOrder_RMSRejectionTerminal(t *testing.T) {
	b := NewBroker(&fakeBrokerAPI{
		placeFn: func(ctx context.Context, p models.OrderParams) (*models.OrderResponse, error) {
			return nil, &goangelone.APIError{StatusCode: 200, ErrorCode: "AB1007", Message: "RMS:Rule: Insufficient margin"}
		},
	}, true, fakeResolver{exSeg: "NSE", secID: "3045", targetSym: "SBIN-EQ"})

	_, err := b.PlaceOrder(context.Background(), "", broker.OrderParams{
		Exchange:        "NSE",
		Tradingsymbol:   "SBIN",
		TransactionType: "BUY",
		Product:         "MIS",
		OrderType:       "MARKET",
		Quantity:        10,
	})
	if !IsTerminalRejection(err) {
		t.Fatalf("expected terminal rejection, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "timeout") {
		t.Errorf("terminal rejection must not contain timeout: %v", err)
	}
}

func TestBroker_GetOrderHistory_NumericOrderIDResolution(t *testing.T) {
	uid := "05ebf91b-bea4-4a1d-b0f2-4259606570e3"
	var queriedUID string

	b := NewBroker(&fakeBrokerAPI{
		ordersFn: func(ctx context.Context) ([]models.Order, error) {
			return []models.Order{
				{
					OrderID:       "2010200001",
					UniqueOrderID: uid,
					TradingSymbol: "SBIN-EQ",
					Exchange:      "NSE",
					OrderStatus:   "AB05",
					FilledShares:  10,
					AveragePrice:  decimal.NewFromFloat(500.25),
					UpdateTime:    "20-Oct-2026 14:30:00",
				},
			}, nil
		},
		historyFn: func(ctx context.Context, uniqueOrderID string) ([]models.Order, error) {
			queriedUID = uniqueOrderID
			return []models.Order{
				{
					OrderID:       "2010200001",
					UniqueOrderID: uniqueOrderID,
					TradingSymbol: "SBIN-EQ",
					Exchange:      "NSE",
					OrderStatus:   "complete",
					FilledShares:  10,
					AveragePrice:  decimal.NewFromFloat(500.25),
					UpdateTime:    "20-Oct-2026 14:30:00",
				},
			}, nil
		},
	}, true, nil)

	hist, err := b.GetOrderHistory(context.Background(), "2010200001")
	if err != nil {
		t.Fatalf("GetOrderHistory error = %v", err)
	}
	if queriedUID != uid {
		t.Errorf("queriedUID = %q, want %q", queriedUID, uid)
	}
	if len(hist) != 1 || hist[0].Status != "COMPLETE" || hist[0].OrderTimestamp.IsZero() {
		t.Errorf("unexpected history: %+v", hist)
	}
}

func TestBroker_GetPositions_CFAndDay(t *testing.T) {
	b := NewBroker(&fakeBrokerAPI{
		posFn: func(ctx context.Context) ([]models.Position, error) {
			return []models.Position{
				{
					Exchange:      "NFO",
					TradingSymbol: "NIFTY03NOV2621000PE",
					ProductType:   "CARRYFORWARD",
					CFBuyQty:      65,
					CFBuyAmount:   decimal.NewFromFloat(6500),
					BuyQty:        65,
					BuyAmount:     decimal.NewFromFloat(7800),
					Pnl:           decimal.NewFromFloat(500),
					Unrealised:    decimal.NewFromFloat(500),
					LTP:           decimal.NewFromFloat(113.85),
				},
			}, nil
		},
	}, true, nil)

	pos, err := b.GetPositions(context.Background())
	if err != nil {
		t.Fatalf("GetPositions error = %v", err)
	}
	if len(pos) != 1 || pos[0].Quantity != 130 || pos[0].Product != "NRML" || pos[0].AveragePrice != 110 {
		t.Errorf("unexpected position: %+v", pos)
	}
}

func TestBroker_CancelOrder_VarietyNormalization(t *testing.T) {
	cases := []struct {
		name        string
		inVariety   string
		wantVariety string
		resp        *models.OrderResponse
	}{
		{name: "kite regular maps to NORMAL", inVariety: "regular", wantVariety: "NORMAL", resp: &models.OrderResponse{OrderID: "ORD-1"}},
		{name: "whitespace regular maps to NORMAL", inVariety: "  REGULAR ", wantVariety: "NORMAL", resp: &models.OrderResponse{OrderID: "ORD-2"}},
		{name: "empty defaults to NORMAL", inVariety: "", wantVariety: "NORMAL", resp: &models.OrderResponse{OrderID: "ORD-3"}},
		{name: "unknown variety falls back to NORMAL", inVariety: "iceberg", wantVariety: "NORMAL", resp: &models.OrderResponse{OrderID: "ORD-4"}},
		{name: "lowercase amo preserved as AMO", inVariety: "amo", wantVariety: "AMO", resp: &models.OrderResponse{OrderID: "ORD-5"}},
		{name: "ROBO preserved", inVariety: "ROBO", wantVariety: "ROBO", resp: &models.OrderResponse{OrderID: "ORD-6"}},
		{name: "STOPLOSS preserved", inVariety: "stoploss", wantVariety: "STOPLOSS", resp: &models.OrderResponse{OrderID: "ORD-7"}},
		{name: "nil response falls back to input orderID", inVariety: "regular", wantVariety: "NORMAL", resp: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotVariety, gotOrderID string
			b := NewBroker(&fakeBrokerAPI{
				cancelFn: func(_ context.Context, variety, orderID string) (*models.OrderResponse, error) {
					gotVariety = variety
					gotOrderID = orderID
					return tc.resp, nil
				},
			}, true, nil)

			res, err := b.CancelOrder(context.Background(), tc.inVariety, "ORD-INPUT")
			if err != nil {
				t.Fatalf("CancelOrder error = %v", err)
			}
			if gotVariety != tc.wantVariety {
				t.Errorf("CancelOrder passed variety = %q, want %q", gotVariety, tc.wantVariety)
			}
			if gotOrderID != "ORD-INPUT" {
				t.Errorf("CancelOrder passed orderID = %q, want ORD-INPUT", gotOrderID)
			}
			wantID := "ORD-INPUT"
			if tc.resp != nil && tc.resp.OrderID != "" {
				wantID = tc.resp.OrderID
			}
			if res.OrderID != wantID {
				t.Errorf("OrderResponse.OrderID = %q, want %q", res.OrderID, wantID)
			}
		})
	}
}

func TestBroker_CancelOrder_UnproxiedAndTranslatedError(t *testing.T) {
	called := false
	unproxied := NewBroker(&fakeBrokerAPI{
		cancelFn: func(_ context.Context, _, _ string) (*models.OrderResponse, error) {
			called = true
			return nil, nil
		},
	}, false, nil)
	if _, err := unproxied.CancelOrder(context.Background(), "regular", "ORD-1"); !errors.Is(err, domain.ErrUnproxiedNotAllowed) {
		t.Fatalf("expected ErrUnproxiedNotAllowed, got %v", err)
	}
	if called {
		t.Fatal("expected 0 API calls when unproxied")
	}

	proxied := NewBroker(&fakeBrokerAPI{
		cancelFn: func(_ context.Context, _, _ string) (*models.OrderResponse, error) {
			return nil, &goangelone.APIError{ErrorCode: "AG8001", Message: "Invalid Token"}
		},
	}, true, nil)
	if _, err := proxied.CancelOrder(context.Background(), "regular", "ORD-1"); !errors.Is(err, domain.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}
}

func TestNewLiveBroker_TargetsV2BaseURI(t *testing.T) {
	cases := []struct {
		name     string
		publicIP string
	}{
		{name: "ipv6 proxy IP", publicIP: "2401:c080:2400:16b8:609f:1239:b900:5ff4"},
		{name: "ipv4 proxy IP", publicIP: "148.113.41.42"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxySrv, seenHosts := newConnectCaptureProxy(t)
			u, err := url.Parse(proxySrv.URL)
			if err != nil {
				t.Fatalf("parse proxy url: %v", err)
			}
			host, portStr, err := net.SplitHostPort(u.Host)
			if err != nil {
				t.Fatalf("split host port: %v", err)
			}
			port, err := strconv.Atoi(portStr)
			if err != nil {
				t.Fatalf("atoi port: %v", err)
			}

			b, err := NewLiveBroker("api-key-1", &SessionJSON{JWTToken: "jwt-1", ClientCode: "A123"}, &goangelone.ProxyConfig{
				Scheme: u.Scheme,
				Host:   host,
				Port:   port,
			}, tc.publicIP, nil)
			if err != nil {
				t.Fatalf("NewLiveBroker error = %v", err)
			}
			if !b.IsProxied() {
				t.Fatal("expected IsProxied() = true")
			}

			_, _ = b.GetOrders(context.Background())

			if len(*seenHosts) == 0 {
				t.Fatalf("expected CONNECT request through proxy, got none")
			}
			if (*seenHosts)[0] != "apiconnect-v2.angelone.in:443" {
				t.Fatalf("CONNECT host = %q, want %q", (*seenHosts)[0], "apiconnect-v2.angelone.in:443")
			}
		})
	}
}

func TestNewLiveBroker_DirectAndInvalidProxy(t *testing.T) {
	direct, err := NewLiveBroker("api-key-1", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("NewLiveBroker direct error = %v", err)
	}
	if direct.IsProxied() {
		t.Fatal("expected IsProxied() = false for nil proxyCfg")
	}

	if _, err := NewLiveBroker("api-key-1", nil, &goangelone.ProxyConfig{Scheme: "ftp", Host: "proxy.example", Port: 443}, "", nil); err != nil {
		// Note: broker.RESTClientFor validates host only; empty host falls back to direct.
		t.Fatalf("unexpected error: %v", err)
	}
}
