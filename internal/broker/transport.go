package broker

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ProxyConfig defines the proxy parameters required to route requests through a dedicated static IP.
type ProxyConfig struct {
	Scheme       string // "http" or "https"
	Host         string // e.g. "dc46-mum-01.algoip.in"
	Port         int
	ClientID     string
	ClientSecret string
}

func (p ProxyConfig) url() (*url.URL, error) {
	if p.Host == "" {
		return nil, fmt.Errorf("proxy host is required")
	}
	scheme := p.Scheme
	if scheme == "" {
		scheme = "https"
	}
	u := &url.URL{
		Scheme: scheme,
		User:   url.UserPassword(p.ClientID, p.ClientSecret),
		Host:   fmt.Sprintf("%s:%d", p.Host, p.Port),
	}
	return url.Parse(u.String())
}

// TransportPool manages persistent, reusable *http.Transport instances keyed by proxy URL
// alongside a single pooled direct (unproxied) *http.Transport.
// It ensures that TCP connections and TLS sessions are kept warm and reused across
// order placement, portfolio syncs, headless login, and reconciliation checks.
type TransportPool struct {
	mu         sync.RWMutex
	transports map[string]*http.Transport

	directOnce sync.Once
	direct     *http.Transport
}

// DefaultTransportPool is the shared transport pool available across broker adapters.
var DefaultTransportPool = NewTransportPool()

// NewTransportPool initializes an empty TransportPool.
func NewTransportPool() *TransportPool {
	return &TransportPool{
		transports: make(map[string]*http.Transport),
	}
}

func newPooledTransport(proxyURL *url.URL) *http.Transport {
	tr := &http.Transport{
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: false},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   50,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	return tr
}

func (p *TransportPool) getOrCreateProxyTransport(proxyURL *url.URL) *http.Transport {
	key := proxyURL.String()

	p.mu.RLock()
	tr, ok := p.transports[key]
	p.mu.RUnlock()
	if ok {
		return tr
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if tr, ok = p.transports[key]; ok {
		return tr
	}

	tr = newPooledTransport(proxyURL)
	p.transports[key] = tr
	return tr
}

// GetClient returns an *http.Client configured with a persistent *http.Transport for the given proxy.
func (p *TransportPool) GetClient(cfg ProxyConfig) (*http.Client, error) {
	proxyURL, err := cfg.url()
	if err != nil {
		return nil, fmt.Errorf("bad proxy config: %w", err)
	}

	return &http.Client{
		Transport: p.getOrCreateProxyTransport(proxyURL),
		Timeout:   10 * time.Second,
	}, nil
}

// GetDirectClient returns an *http.Client backed by the pool's persistent unproxied *http.Transport.
func (p *TransportPool) GetDirectClient() *http.Client {
	p.directOnce.Do(func() {
		p.direct = newPooledTransport(nil)
	})
	return &http.Client{
		Transport: p.direct,
		Timeout:   15 * time.Second,
	}
}

// GetClientByURL returns a pooled *http.Client for rawProxyURL (15s timeout).
// An empty rawProxyURL delegates to GetDirectClient.
func (p *TransportPool) GetClientByURL(rawProxyURL string) (*http.Client, error) {
	raw := strings.TrimSpace(rawProxyURL)
	if raw == "" {
		return p.GetDirectClient(), nil
	}
	proxyURL, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL %q: %w", rawProxyURL, err)
	}
	if (proxyURL.Scheme != "http" && proxyURL.Scheme != "https") || proxyURL.Host == "" {
		return nil, fmt.Errorf("invalid proxy URL %q: scheme (http/https) and host required", rawProxyURL)
	}
	return &http.Client{
		Transport: p.getOrCreateProxyTransport(proxyURL),
		Timeout:   15 * time.Second,
	}, nil
}

// RESTClientFor builds or reuses an *http.Client that egresses requests through this account's
// dedicated proxy IP using DefaultTransportPool.
func RESTClientFor(cfg ProxyConfig) (*http.Client, error) {
	return DefaultTransportPool.GetClient(cfg)
}

// DirectClient returns a shared direct *http.Client backed by DefaultTransportPool.
func DirectClient() *http.Client {
	return DefaultTransportPool.GetDirectClient()
}

// ClientForProxyURL returns a shared *http.Client for rawProxyURL (or direct if empty)
// backed by DefaultTransportPool.
func ClientForProxyURL(rawProxyURL string) (*http.Client, error) {
	return DefaultTransportPool.GetClientByURL(rawProxyURL)
}
