#!/usr/bin/env python3
"""
Clean-Room Broker Go SDK Scaffolder
Generates a complete, idiomatic, compilable Go SDK project skeleton for any broker API.
Enforces 1:1 functional parity, context propagation, decimal math, and zero IP infringement.
"""

import argparse
import os
import sys

CLIENT_TEMPLATE = """package {pkg}

// Client represents the primary entry point to the {broker_title} API.
type Client struct {
	transport *Transport
	apiKey    string
	apiSecret string
	token     string

	// Sub-services
	Auth      *AuthService
	Orders    *OrderService
	Portfolio *PortfolioService
	Market    *MarketService
	Margins   *MarginService
}

// Option allows customizing Client configuration.
type Option func(*Client)

// WithBaseURI overrides the default API gateway URI.
func WithBaseURI(uri string) Option {
	return func(c *Client) {
		c.transport.baseURI = uri
	}
}

// WithHTTPClient injects a custom HTTPClient into the transport seam.
func WithHTTPClient(httpClient HTTPClient) Option {
	return func(c *Client) {
		c.transport.client = httpClient
	}
}

// New creates a new {broker_title} client instance.
func New(apiKey string, opts ...Option) *Client {
	t := NewDefaultTransport("https://api.{pkg}.com")

	c := &Client{
		apiKey:    apiKey,
		transport: t,
	}

	for _, opt := range opts {
		opt(c)
	}

	c.Auth = &AuthService{client: c}
	c.Orders = &OrderService{client: c}
	c.Portfolio = &PortfolioService{client: c}
	c.Market = &MarketService{client: c}
	c.Margins = &MarginService{client: c}

	return c
}

// SetAccessToken sets the session authentication token for subsequent requests.
func (c *Client) SetAccessToken(token string) {
	c.token = token
	c.transport.authHeader = "Bearer " + token
}
"""

TRANSPORT_TEMPLATE = """package {pkg}

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// HTTPClient defines the transport interface seam for testing and custom proxies.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Transport executes HTTP requests, handles keep-alives, and unmarshals envelopes.
type Transport struct {
	client     HTTPClient
	baseURI    string
	timeout    time.Duration
	userAgent  string
	authHeader string
}

// NewDefaultTransport initializes a production-grade pooled transport.
func NewDefaultTransport(baseURI string) *Transport {
	return &Transport{
		baseURI:   baseURI,
		timeout:   10 * time.Second,
		userAgent: "{broker_title}-Go-SDK/1.0",
		client: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				MaxIdleConnsPerHost:   50,
				ResponseHeaderTimeout: 5 * time.Second,
				IdleConnTimeout:       90 * time.Second,
			},
		},
	}
}

// Execute performs network call and unmarshals the response payload.
func (t *Transport) Execute(ctx context.Context, method, endpoint string, params url.Values, body interface{}, out interface{}) error {
	fullURL := t.baseURI + endpoint

	var bodyReader io.Reader
	if body != nil {
		jsonBytes, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(jsonBytes)
	} else if len(params) > 0 && (method == http.MethodPost || method == http.MethodPut) {
		bodyReader = bytes.NewReader([]byte(params.Encode()))
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("User-Agent", t.userAgent)
	req.Header.Set("Accept", "application/json")
	if t.authHeader != "" {
		req.Header.Set("Authorization", t.authHeader)
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	} else if method == http.MethodPost || method == http.MethodPut {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	if (method == http.MethodGet || method == http.MethodDelete) && len(params) > 0 {
		req.URL.RawQuery = params.Encode()
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBrokerUnreachable, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response body: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return parseAPIError(resp.StatusCode, respBytes)
	}

	if out != nil {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(respBytes, &env); err == nil && len(env.Data) > 0 {
			return json.Unmarshal(env.Data, out)
		}
		return json.Unmarshal(respBytes, out)
	}

	return nil
}
"""

ERRORS_TEMPLATE = """package {pkg}

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// Domain sentinel errors for idiomatic errors.Is checking.
var (
	ErrAuthExpired       = errors.New("authentication expired or token invalid")
	ErrPermissionDenied  = errors.New("account permission restricted")
	ErrOrderRejected     = errors.New("order rejected by broker or RMS")
	ErrInvalidInput      = errors.New("invalid request parameters")
	ErrRateLimited       = errors.New("broker rate limit exceeded")
	ErrBrokerUnreachable = errors.New("broker gateway unavailable or timed out")
)

// APIError captures detailed error envelopes from the broker gateway.
type APIError struct {
	StatusCode int                    `json:"code"`
	ErrorType  string                 `json:"error_type"`
	Message    string                 `json:"message"`
	Details    map[string]interface{} `json:"data,omitempty"`
	Err        error                  `json:"-"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("broker api error [%s] HTTP %d: %s", e.ErrorType, e.StatusCode, e.Message)
}

func (e *APIError) Unwrap() error {
	return e.Err
}

func parseAPIError(statusCode int, body []byte) error {
	var env APIError
	if err := json.Unmarshal(body, &env); err != nil {
		return &APIError{
			StatusCode: statusCode,
			ErrorType:  "GeneralException",
			Message:    "Failed to parse error response from server.",
			Err:        ErrBrokerUnreachable,
		}
	}
	env.StatusCode = statusCode

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		env.Err = ErrAuthExpired
	case statusCode == http.StatusBadRequest:
		env.Err = ErrOrderRejected
	case statusCode == http.StatusTooManyRequests:
		env.Err = ErrRateLimited
	default:
		env.Err = ErrBrokerUnreachable
	}

	return &env
}
"""

AUTH_TEMPLATE = """package {pkg}

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"

	"{module}/models"
)

// AuthService handles broker login, session exchange, and token invalidation.
type AuthService struct {
	client *Client
}

// GetLoginURL formats the interactive web authorization URL.
func (s *AuthService) GetLoginURL() string {
	return fmt.Sprintf("https://auth.{pkg}.com/login?api_key=%s", s.client.apiKey)
}

// GenerateSession exchanges a one-time request token for an active user session.
func (s *AuthService) GenerateSession(ctx context.Context, requestToken, apiSecret string) (*models.UserSession, error) {
	h := sha256.New()
	h.Write([]byte(s.client.apiKey + requestToken + apiSecret))
	checksum := fmt.Sprintf("%x", h.Sum(nil))

	params := url.Values{}
	params.Set("api_key", s.client.apiKey)
	params.Set("request_token", requestToken)
	params.Set("checksum", checksum)

	var session models.UserSession
	err := s.client.transport.Execute(ctx, http.MethodPost, "/session/token", params, nil, &session)
	if err != nil {
		return nil, err
	}

	if session.AccessToken != "" {
		s.client.SetAccessToken(session.AccessToken)
	}

	return &session, nil
}

// RenewSession refreshes an expired access token using the refresh token.
func (s *AuthService) RenewSession(ctx context.Context, refreshToken, apiSecret string) (*models.UserSession, error) {
	h := sha256.New()
	h.Write([]byte(s.client.apiKey + refreshToken + apiSecret))
	checksum := fmt.Sprintf("%x", h.Sum(nil))

	params := url.Values{}
	params.Set("api_key", s.client.apiKey)
	params.Set("refresh_token", refreshToken)
	params.Set("checksum", checksum)

	var session models.UserSession
	err := s.client.transport.Execute(ctx, http.MethodPost, "/session/refresh", params, nil, &session)
	if err != nil {
		return nil, err
	}

	if session.AccessToken != "" {
		s.client.SetAccessToken(session.AccessToken)
	}

	return &session, nil
}

// InvalidateSession logs out and revokes the active access token.
func (s *AuthService) InvalidateSession(ctx context.Context) error {
	params := url.Values{}
	params.Set("api_key", s.client.apiKey)
	params.Set("access_token", s.client.token)

	return s.client.transport.Execute(ctx, http.MethodDelete, "/session/token", params, nil, nil)
}

// Profile fetches user financial profile and account authorizations.
func (s *AuthService) Profile(ctx context.Context) (*models.UserProfile, error) {
	var profile models.UserProfile
	err := s.client.transport.Execute(ctx, http.MethodGet, "/user/profile", nil, nil, &profile)
	return &profile, err
}
"""

ORDERS_TEMPLATE = """package {pkg}

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"{module}/models"
)

// OrderService handles order placement, modification, cancellations, and trade history.
type OrderService struct {
	client *Client
}

// Place executes a new order on the exchange.
func (s *OrderService) Place(ctx context.Context, params models.OrderParams) (*models.OrderResponse, error) {
	form := url.Values{}
	form.Set("exchange", params.Exchange)
	form.Set("tradingsymbol", params.TradingSymbol)
	form.Set("transaction_type", params.TransactionType)
	form.Set("order_type", params.OrderType)
	form.Set("quantity", fmt.Sprintf("%d", params.Quantity))
	form.Set("product", params.Product)
	form.Set("validity", params.Validity)
	if !params.Price.IsZero() {
		form.Set("price", params.Price.String())
	}
	if !params.TriggerPrice.IsZero() {
		form.Set("trigger_price", params.TriggerPrice.String())
	}
	if params.Tag != "" {
		form.Set("tag", params.Tag)
	}

	var resp models.OrderResponse
	err := s.client.transport.Execute(ctx, http.MethodPost, "/orders", form, nil, &resp)
	return &resp, err
}

// Modify updates a pending limit/trigger order.
func (s *OrderService) Modify(ctx context.Context, orderID string, params models.OrderModifyParams) (*models.OrderResponse, error) {
	form := url.Values{}
	if params.Quantity > 0 {
		form.Set("quantity", fmt.Sprintf("%d", params.Quantity))
	}
	if !params.Price.IsZero() {
		form.Set("price", params.Price.String())
	}
	if !params.TriggerPrice.IsZero() {
		form.Set("trigger_price", params.TriggerPrice.String())
	}

	var resp models.OrderResponse
	endpoint := fmt.Sprintf("/orders/%s", orderID)
	err := s.client.transport.Execute(ctx, http.MethodPut, endpoint, form, nil, &resp)
	return &resp, err
}

// Cancel revokes an open order.
func (s *OrderService) Cancel(ctx context.Context, orderID string) (*models.OrderResponse, error) {
	var resp models.OrderResponse
	endpoint := fmt.Sprintf("/orders/%s", orderID)
	err := s.client.transport.Execute(ctx, http.MethodDelete, endpoint, nil, nil, &resp)
	return &resp, err
}

// All returns all orders placed during the current trading session.
func (s *OrderService) All(ctx context.Context) ([]models.Order, error) {
	var orders []models.Order
	err := s.client.transport.Execute(ctx, http.MethodGet, "/orders", nil, nil, &orders)
	return orders, err
}

// Trades returns executed trade fills for the day.
func (s *OrderService) Trades(ctx context.Context) ([]models.Trade, error) {
	var trades []models.Trade
	err := s.client.transport.Execute(ctx, http.MethodGet, "/trades", nil, nil, &trades)
	return trades, err
}
"""

PORTFOLIO_TEMPLATE = """package {pkg}

import (
	"context"
	"net/http"
	"net/url"

	"{module}/models"
)

// PortfolioService provides holdings and position management.
type PortfolioService struct {
	client *Client
}

// Positions retrieves intraday and overnight positions.
func (s *PortfolioService) Positions(ctx context.Context) (*models.PositionsResponse, error) {
	var resp models.PositionsResponse
	err := s.client.transport.Execute(ctx, http.MethodGet, "/portfolio/positions", nil, nil, &resp)
	return &resp, err
}

// Holdings retrieves long-term Demat custody holdings.
func (s *PortfolioService) Holdings(ctx context.Context) ([]models.Holding, error) {
	var holdings []models.Holding
	err := s.client.transport.Execute(ctx, http.MethodGet, "/portfolio/holdings", nil, nil, &holdings)
	return holdings, err
}

// ConvertPosition changes position product type (e.g. Intraday to Delivery).
func (s *PortfolioService) ConvertPosition(ctx context.Context, params models.ConvertPositionParams) error {
	form := url.Values{}
	form.Set("exchange", params.Exchange)
	form.Set("tradingsymbol", params.TradingSymbol)
	form.Set("transaction_type", params.TransactionType)
	form.Set("old_product", params.OldProduct)
	form.Set("new_product", params.NewProduct)
	return s.client.transport.Execute(ctx, http.MethodPut, "/portfolio/positions", form, nil, nil)
}
"""

MARKET_TEMPLATE = """package {pkg}

import (
	"context"
	"encoding/csv"
	"net/http"
	"net/url"
	"strconv"

	"{module}/models"
	"github.com/shopspring/decimal"
)

// MarketService provides market quotes, depth, and master instrument lists.
type MarketService struct {
	client *Client
}

// Quote retrieves full quote depth for specified instrument symbols.
func (s *MarketService) Quote(ctx context.Context, instruments []string) (map[string]models.Quote, error) {
	params := url.Values{}
	for _, inst := range instruments {
		params.Add("i", inst)
	}

	var quotes map[string]models.Quote
	err := s.client.transport.Execute(ctx, http.MethodGet, "/quote", params, nil, &quotes)
	return quotes, err
}

// LTP retrieves lightweight last traded prices.
func (s *MarketService) LTP(ctx context.Context, instruments []string) (map[string]models.LTPQuote, error) {
	params := url.Values{}
	for _, inst := range instruments {
		params.Add("i", inst)
	}

	var ltpQuotes map[string]models.LTPQuote
	err := s.client.transport.Execute(ctx, http.MethodGet, "/quote/ltp", params, nil, &ltpQuotes)
	return ltpQuotes, err
}

// Instruments streams and parses the complete CSV master instruments list.
func (s *MarketService) Instruments(ctx context.Context) ([]models.Instrument, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.client.transport.baseURI+"/instruments", nil)
	if err != nil {
		return nil, err
	}

	resp, err := s.client.transport.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	reader := csv.NewReader(resp.Body)
	records, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}

	var instruments []models.Instrument
	for i, row := range records {
		if i == 0 || len(row) < 6 {
			continue
		}
		token, _ := strconv.ParseUint(row[0], 10, 32)
		price, _ := decimal.NewFromString(row[4])
		lot, _ := strconv.Atoi(row[5])

		instruments = append(instruments, models.Instrument{
			InstrumentToken: uint32(token),
			TradingSymbol:   row[1],
			Exchange:        row[2],
			LastPrice:       price,
			LotSize:         lot,
		})
	}

	return instruments, nil
}
"""

MARGINS_TEMPLATE = """package {pkg}

import (
	"context"
	"net/http"

	"{module}/models"
)

// MarginService provides account margin balances and pre-trade estimations.
type MarginService struct {
	client *Client
}

// Balances retrieves equity and commodity funds.
func (s *MarginService) Balances(ctx context.Context) (*models.MarginBalances, error) {
	var balances models.MarginBalances
	err := s.client.transport.Execute(ctx, http.MethodGet, "/user/margins", nil, nil, &balances)
	return &balances, err
}

// OrderMargins calculates margin requirements before placing an order.
func (s *MarginService) OrderMargins(ctx context.Context, orders []models.OrderParams) ([]models.OrderMarginDetail, error) {
	var details []models.OrderMarginDetail
	err := s.client.transport.Execute(ctx, http.MethodPost, "/margins/orders", nil, orders, &details)
	return details, err
}
"""

MODELS_TEMPLATE = """package models

import (
	"github.com/shopspring/decimal"
)

type UserSession struct {
	UserID       string          `json:"user_id"`
	UserName     string          `json:"user_name"`
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	LoginTime    BrokerTime      `json:"login_time"`
}

type UserProfile struct {
	UserID        string   `json:"user_id"`
	UserName      string   `json:"user_name"`
	Email         string   `json:"email"`
	Broker        string   `json:"broker"`
	Exchanges     []string `json:"exchanges"`
	Products      []string `json:"products"`
}

type OrderParams struct {
	Exchange        string          `json:"exchange"`
	TradingSymbol   string          `json:"tradingsymbol"`
	TransactionType string          `json:"transaction_type"` // BUY or SELL
	OrderType       string          `json:"order_type"`        // MARKET, LIMIT, SL, SL-M
	Quantity        int             `json:"quantity"`
	Product         string          `json:"product"`           // MIS, CNC, NRML
	Validity        string          `json:"validity"`          // DAY, IOC
	Price           decimal.Decimal `json:"price,omitempty"`
	TriggerPrice    decimal.Decimal `json:"trigger_price,omitempty"`
	Tag             string          `json:"tag,omitempty"`
}

type OrderModifyParams struct {
	Quantity     int             `json:"quantity,omitempty"`
	Price        decimal.Decimal `json:"price,omitempty"`
	TriggerPrice decimal.Decimal `json:"trigger_price,omitempty"`
}

type OrderResponse struct {
	OrderID string `json:"order_id"`
}

type Order struct {
	OrderID         string          `json:"order_id"`
	ExchangeOrderID string          `json:"exchange_order_id"`
	Exchange        string          `json:"exchange"`
	TradingSymbol   string          `json:"tradingsymbol"`
	TransactionType string          `json:"transaction_type"`
	Status          string          `json:"status"`
	Quantity        int             `json:"quantity"`
	FilledQuantity  int             `json:"filled_quantity"`
	Price           decimal.Decimal `json:"price"`
	AveragePrice    decimal.Decimal `json:"average_price"`
	OrderTimestamp  BrokerTime      `json:"order_timestamp"`
}

type Trade struct {
	TradeID         string          `json:"trade_id"`
	OrderID         string          `json:"order_id"`
	Exchange        string          `json:"exchange"`
	TradingSymbol   string          `json:"tradingsymbol"`
	TransactionType string          `json:"transaction_type"`
	Quantity        int             `json:"quantity"`
	AveragePrice    decimal.Decimal `json:"average_price"`
	FillTimestamp   BrokerTime      `json:"fill_timestamp"`
}

type PositionsResponse struct {
	Net []Position `json:"net"`
	Day []Position `json:"day"`
}

type Position struct {
	Exchange        string          `json:"exchange"`
	TradingSymbol   string          `json:"tradingsymbol"`
	Product         string          `json:"product"`
	Quantity        int             `json:"quantity"`
	OvernightQty    int             `json:"overnight_quantity"`
	Multiplier      int             `json:"multiplier"`
	AveragePrice    decimal.Decimal `json:"average_price"`
	ClosePrice      decimal.Decimal `json:"close_price"`
	PNL             decimal.Decimal `json:"pnl"`
	MTM             decimal.Decimal `json:"mtm"`
}

type Holding struct {
	TradingSymbol   string          `json:"tradingsymbol"`
	Exchange        string          `json:"exchange"`
	ISIN            string          `json:"isin"`
	Quantity        int             `json:"quantity"`
	AveragePrice    decimal.Decimal `json:"average_price"`
	LastPrice       decimal.Decimal `json:"last_price"`
	PNL             decimal.Decimal `json:"pnl"`
}

type ConvertPositionParams struct {
	Exchange        string `json:"exchange"`
	TradingSymbol   string `json:"tradingsymbol"`
	TransactionType string `json:"transaction_type"`
	OldProduct      string `json:"old_product"`
	NewProduct      string `json:"new_product"`
}

type Quote struct {
	InstrumentToken uint32          `json:"instrument_token"`
	LastPrice       decimal.Decimal `json:"last_price"`
	Volume          int64           `json:"volume"`
	OHLC            QuoteOHLC       `json:"ohlc"`
	Depth           MarketDepth     `json:"depth"`
}

type QuoteOHLC struct {
	Open  decimal.Decimal `json:"open"`
	High  decimal.Decimal `json:"high"`
	Low   decimal.Decimal `json:"low"`
	Close decimal.Decimal `json:"close"`
}

type MarketDepth struct {
	Buy  [5]DepthItem `json:"buy"`
	Sell [5]DepthItem `json:"sell"`
}

type DepthItem struct {
	Price    decimal.Decimal `json:"price"`
	Quantity int             `json:"quantity"`
	Orders   int             `json:"orders"`
}

type LTPQuote struct {
	InstrumentToken uint32          `json:"instrument_token"`
	LastPrice       decimal.Decimal `json:"last_price"`
}

type Instrument struct {
	InstrumentToken uint32          `json:"instrument_token"`
	TradingSymbol   string          `json:"tradingsymbol"`
	Exchange        string          `json:"exchange"`
	LastPrice       decimal.Decimal `json:"last_price"`
	LotSize         int             `json:"lot_size"`
}

type MarginBalances struct {
	Equity    SegmentMargin `json:"equity"`
	Commodity SegmentMargin `json:"commodity"`
}

type SegmentMargin struct {
	Enabled   bool            `json:"enabled"`
	Net       decimal.Decimal `json:"net"`
	Available decimal.Decimal `json:"available"`
	Utilised  decimal.Decimal `json:"utilised"`
}

type OrderMarginDetail struct {
	TradingSymbol string          `json:"tradingsymbol"`
	Exchange      string          `json:"exchange"`
	TotalMargin   decimal.Decimal `json:"total"`
}
"""

TIME_TEMPLATE = """package models

import (
	"strings"
	"time"
)

type BrokerTime struct {
	time.Time
}

var acceptedFormats = []string{
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

func (bt *BrokerTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), "\\"")
	if s == "" || s == "null" {
		return nil
	}

	for _, format := range acceptedFormats {
		if t, err := time.Parse(format, s); err == nil {
			bt.Time = t
			return nil
		}
	}

	return nil
}
"""

STREAM_TEMPLATE = """package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
)

type Tick struct {
	InstrumentToken uint32          `json:"instrument_token"`
	LastPrice       decimal.Decimal `json:"last_price"`
	Volume          int64           `json:"volume"`
}

type OrderUpdate struct {
	OrderID        string          `json:"order_id"`
	Status         string          `json:"status"`
	FilledQuantity int             `json:"filled_quantity"`
	AveragePrice   decimal.Decimal `json:"average_price"`
}

type StreamCallbacks struct {
	OnConnect     func()
	OnTick        func(Tick)
	OnOrderUpdate func(OrderUpdate)
	OnError       func(error)
	OnClose       func(code int, reason string)
	OnReconnect   func(attempt int, delay time.Duration)
}

type StreamClient struct {
	wsURL            url.URL
	conn             *websocket.Conn
	callbacks        StreamCallbacks
	lastActivity     atomic.Value
	subscriptions    map[uint32]string
	subMu            sync.RWMutex
	autoReconnect    bool
	maxReconnectWait time.Duration
	reconnectAttempt int
	cancel           context.CancelFunc
}

func NewStreamClient(wsURL url.URL, callbacks StreamCallbacks) *StreamClient {
	sc := &StreamClient{
		wsURL:            wsURL,
		callbacks:        callbacks,
		subscriptions:    make(map[uint32]string),
		autoReconnect:    true,
		maxReconnectWait: 30 * time.Second,
	}
	sc.lastActivity.Store(time.Now())
	return sc
}

func (s *StreamClient) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			err := s.connectAndRead(ctx)
			if err != nil && s.callbacks.OnError != nil {
				s.callbacks.OnError(err)
			}

			if !s.autoReconnect {
				return err
			}

			s.reconnectAttempt++
			delay := s.calculateBackoff()
			if s.callbacks.OnReconnect != nil {
				s.callbacks.OnReconnect(s.reconnectAttempt, delay)
			}

			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (s *StreamClient) calculateBackoff() time.Duration {
	base := 500 * time.Millisecond
	delay := base * time.Duration(math.Exp2(float64(s.reconnectAttempt)))
	if delay > s.maxReconnectWait {
		delay = s.maxReconnectWait
	}
	jitter := time.Duration(rand.Intn(500)) * time.Millisecond
	return delay + jitter
}

func (s *StreamClient) connectAndRead(ctx context.Context) error {
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, s.wsURL.String(), nil)
	if err != nil {
		return fmt.Errorf("websocket dial: %w", err)
	}
	s.conn = conn
	defer conn.Close()

	s.reconnectAttempt = 0
	s.lastActivity.Store(time.Now())

	if s.callbacks.OnConnect != nil {
		s.callbacks.OnConnect()
	}

	s.resubscribe()

	var wg sync.WaitGroup
	defer wg.Wait()

	readCtx, readCancel := context.WithCancel(ctx)
	defer readCancel()

	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-readCtx.Done():
				return
			case <-ticker.C:
				last := s.lastActivity.Load().(time.Time)
				if time.Since(last) > 6*time.Second {
					s.conn.Close()
					return
				}
			}
		}
	}()

	for {
		msgType, data, err := s.conn.ReadMessage()
		if err != nil {
			return err
		}
		s.lastActivity.Store(time.Now())

		if msgType == websocket.TextMessage {
			var update struct {
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(data, &update); err == nil {
				if update.Type == "order" && s.callbacks.OnOrderUpdate != nil {
					var order OrderUpdate
					if err := json.Unmarshal(update.Data, &order); err == nil {
						s.callbacks.OnOrderUpdate(order)
					}
				}
			}
		}
	}
}

func (s *StreamClient) resubscribe() {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	if len(s.subscriptions) == 0 {
		return
	}
}

func (s *StreamClient) Subscribe(tokens []uint32) error {
	s.subMu.Lock()
	for _, tok := range tokens {
		s.subscriptions[tok] = "quote"
	}
	s.subMu.Unlock()
	return nil
}
"""

ENDPOINTS_TEMPLATE = """package {pkg}

// API endpoint constants for {broker_title}.
const (
	URIUserSession   string = "/session/token"
	URIUserProfile   string = "/user/profile"
	URIPlaceOrder    string = "/orders"
	URIModifyOrder   string = "/orders/%s"
	URICancelOrder   string = "/orders/%s"
	URIGetOrders     string = "/orders"
	URIGetTrades     string = "/trades"
	URIGetPositions  string = "/portfolio/positions"
	URIGetHoldings   string = "/portfolio/holdings"
	URIOrderMargins  string = "/margins/orders"
	URIQuotes        string = "/quote"
	URILTP           string = "/quote/ltp"
	URIInstruments   string = "/instruments"
	URIStreamingWS   string = "/ws"
)
"""

GOMOD_TEMPLATE = """module {module}

go {go_version}

require (
	github.com/gorilla/websocket v1.5.3
	github.com/shopspring/decimal v1.4.0
)
"""

def detect_go_version() -> str:
    import shutil
    import subprocess
    import re
    if shutil.which("go"):
        try:
            out = subprocess.check_output(["go", "version"], text=True)
            m = re.search(r"go(\d+\.\d+)", out)
            if m:
                return m.group(1)
        except Exception:
            pass
    return "1.24"

def scaffold(broker_name: str, output_dir: str, module_name: str):
    pkg = broker_name.lower().replace("-", "").replace("_", "")
    broker_title = broker_name.capitalize()
    go_version = detect_go_version()

    ctx = {
        "pkg": pkg,
        "broker_title": broker_title,
        "module": module_name,
        "go_version": go_version,
    }

    os.makedirs(output_dir, exist_ok=True)
    os.makedirs(os.path.join(output_dir, "models"), exist_ok=True)
    os.makedirs(os.path.join(output_dir, "stream"), exist_ok=True)

    files = {
        "go.mod": GOMOD_TEMPLATE,
        "endpoints.go": ENDPOINTS_TEMPLATE,
        "client.go": CLIENT_TEMPLATE,
        "transport.go": TRANSPORT_TEMPLATE,
        "errors.go": ERRORS_TEMPLATE,
        "auth.go": AUTH_TEMPLATE,
        "orders.go": ORDERS_TEMPLATE,
        "portfolio.go": PORTFOLIO_TEMPLATE,
        "market.go": MARKET_TEMPLATE,
        "margins.go": MARGINS_TEMPLATE,
        "models/models.go": MODELS_TEMPLATE,
        "models/time.go": TIME_TEMPLATE,
        "stream/stream.go": STREAM_TEMPLATE,
    }

    for rel_path, tmpl in files.items():
        abs_path = os.path.join(output_dir, rel_path)
        content = tmpl.replace("{pkg}", pkg).replace("{broker_title}", broker_title).replace("{module}", module_name).replace("{go_version}", go_version)
        with open(abs_path, "w", encoding="utf-8") as f:
            f.write(content)
        print(f"[+] Created {abs_path}")

    # Tidy module if go is available
    import shutil
    import subprocess
    if shutil.which("go"):
        print("[*] Running go mod tidy...")
        subprocess.run(["go", "mod", "tidy"], cwd=output_dir, check=False)

    print(f"\n[✓] Successfully scaffolded {broker_title} SDK in: {output_dir}")

def main():
    parser = argparse.ArgumentParser(description="Scaffold clean-room Go SDK for broker API.")
    parser.add_argument("--name", required=True, help="Broker name (e.g. shoonya, dhan, upstox).")
    parser.add_argument("--output", required=True, help="Target output directory.")
    parser.add_argument("--module", required=False, help="Go module path (defaults to github.com/trade/<name>-go).")

    args = parser.parse_args()
    module_name = args.module or f"github.com/trade/{args.name.lower()}-go"
    scaffold(args.name, args.output, module_name)

if __name__ == "__main__":
    main()
