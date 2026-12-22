package kite

import (
	"fmt"
	"net/http"

	"envoytrade/internal/broker"

	kiteconnect "github.com/zerodha/gokiteconnect/v4"
)

// ProxyConfig aliases broker.ProxyConfig for static IP egress configuration.
type ProxyConfig = broker.ProxyConfig

// TransportPool aliases broker.TransportPool so Kite shares the unified connection pool implementation.
type TransportPool = broker.TransportPool

// DefaultTransportPool aliases broker.DefaultTransportPool.
var DefaultTransportPool = broker.DefaultTransportPool

// NewTransportPool delegates to broker.NewTransportPool.
func NewTransportPool() *TransportPool {
	return broker.NewTransportPool()
}

// RESTClientFor builds or reuses an *http.Client that egresses requests
// through this account's dedicated proxy IP using DefaultTransportPool (PLAN.md §3.3).
func RESTClientFor(cfg ProxyConfig) (*http.Client, error) {
	return broker.RESTClientFor(cfg)
}

// NewLiveBroker creates a live kite.Broker client for Kite Connect API calls,
// routing through the specified proxy if configured. Mutating calls will be blocked
// if proxyCfg is nil or host is empty.
func NewLiveBroker(apiKey, accessToken string, proxyCfg *ProxyConfig, resolver ...InstrumentLookup) (*Broker, error) {
	kc := kiteconnect.New(apiKey)
	kc.SetAccessToken(accessToken)
	isProxied := false
	if proxyCfg != nil && proxyCfg.Host != "" {
		httpClient, err := RESTClientFor(*proxyCfg)
		if err != nil {
			return nil, fmt.Errorf("create proxy http client: %w", err)
		}
		kc.SetHTTPClient(httpClient)
		isProxied = true
	} else {
		kc.SetHTTPClient(broker.DirectClient())
	}
	return NewBroker(kc, isProxied, resolver...), nil
}
