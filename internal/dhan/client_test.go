package dhan_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/dhan"

	"github.com/DragoHex/godhan"
)

func TestDefaultHTTPTransport(t *testing.T) {
	tr := dhan.DefaultHTTPTransport()
	if tr == nil {
		t.Fatal("expected non-nil http.Transport")
	}
	if !tr.ForceAttemptHTTP2 {
		t.Errorf("ForceAttemptHTTP2 = false, want true")
	}
	if tr.ResponseHeaderTimeout != 10*time.Second {
		t.Errorf("ResponseHeaderTimeout = %v, want 10s", tr.ResponseHeaderTimeout)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if tr.MaxIdleConns != 100 {
		t.Errorf("MaxIdleConns = %d, want 100", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 50 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 50", tr.MaxIdleConnsPerHost)
	}
}

func TestDefaultHTTPClient(t *testing.T) {
	client := dhan.DefaultHTTPClient()
	if client == nil {
		t.Fatal("expected non-nil http.Client")
	}
	if client.Timeout != 15*time.Second {
		t.Errorf("Timeout = %v, want 15s", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected Transport to be *http.Transport, got %T", client.Transport)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Errorf("ForceAttemptHTTP2 = false, want true")
	}
}

func TestBuildClientOptions_DirectNoProxy(t *testing.T) {
	opts, err := dhan.BuildClientOptions(nil)
	if err != nil {
		t.Fatalf("BuildClientOptions(nil): %v", err)
	}
	if len(opts) == 0 {
		t.Fatal("expected at least WithHTTPClient option")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	opts = append(opts, godhan.WithBaseURI(server.URL))
	client := godhan.NewClient("client123", "token123", opts...)
	positions, err := client.GetPositions(context.Background())
	if err != nil {
		t.Fatalf("GetPositions: %v", err)
	}
	if len(positions) != 0 {
		t.Errorf("positions count = %d, want 0", len(positions))
	}
}

func TestBuildClientOptions_WithProxy(t *testing.T) {
	proxyHit := false
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer proxyServer.Close()

	cfg := &dhan.ProxyConfig{
		Scheme:       "http",
		Host:         proxyServer.Listener.Addr().String(),
		ClientID:     "proxy-user",
		ClientSecret: "proxy-pass",
	}

	opts, err := dhan.BuildClientOptions(cfg, godhan.WithBaseURI("http://dummy-upstream.dhan.co"))
	if err != nil {
		t.Fatalf("BuildClientOptions(cfg): %v", err)
	}
	client := godhan.NewClient("client123", "token123", opts...)

	positions, err := client.GetPositions(context.Background())
	if err != nil {
		t.Fatalf("GetPositions via proxy: %v", err)
	}
	if !proxyHit {
		t.Errorf("expected request to route through proxy server")
	}
	if len(positions) != 0 {
		t.Errorf("positions count = %d, want 0", len(positions))
	}
}

func TestBuildClientOptions_EmptyHostInProxyConfig(t *testing.T) {
	cfg := &dhan.ProxyConfig{
		Host: "",
	}
	opts, err := dhan.BuildClientOptions(cfg)
	if err != nil {
		t.Fatalf("BuildClientOptions(empty host): %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	opts = append(opts, godhan.WithBaseURI(server.URL))
	client := godhan.NewClient("client123", "token123", opts...)
	positions, err := client.GetPositions(context.Background())
	if err != nil {
		t.Fatalf("GetPositions with empty host proxy config: %v", err)
	}
	if len(positions) != 0 {
		t.Errorf("positions count = %d, want 0", len(positions))
	}
}

func TestNewLiveBroker_ProxiedFlag(t *testing.T) {
	bDirect, err := dhan.NewLiveBroker("client1", "token1", nil, nil)
	if err != nil {
		t.Fatalf("NewLiveBroker(nil): %v", err)
	}
	if bDirect.IsProxied() {
		t.Errorf("bDirect.IsProxied() = true, want false")
	}

	cfg := &dhan.ProxyConfig{
		Host: "proxy.local",
		Port: 8080,
	}
	bProxied, err := dhan.NewLiveBroker("client2", "token2", cfg, nil)
	if err != nil {
		t.Fatalf("NewLiveBroker(cfg): %v", err)
	}
	if !bProxied.IsProxied() {
		t.Errorf("bProxied.IsProxied() = false, want true")
	}
}

func TestDefaultHTTPClient_ReusesTransport(t *testing.T) {
	c1 := dhan.DefaultHTTPClient()
	c2 := dhan.DefaultHTTPClient()
	if c1.Timeout != 15*time.Second || c2.Timeout != 15*time.Second {
		t.Fatalf("expected 15s timeout, got %v and %v", c1.Timeout, c2.Timeout)
	}
	tr1, ok1 := c1.Transport.(*http.Transport)
	tr2, ok2 := c2.Transport.(*http.Transport)
	if !ok1 || !ok2 || tr1 == nil {
		t.Fatal("expected *http.Transport on DefaultHTTPClient")
	}
	if tr1 != tr2 {
		t.Errorf("expected DefaultHTTPClient to reuse transport pointer: %p != %p", tr1, tr2)
	}
}

func TestBuildClientOptions_ReusesTCPConnectionAcrossClients(t *testing.T) {
	// Direct clients built via BuildClientOptions must reuse a persistent TCP connection pool.
	var directConns atomic.Int64
	directSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	directSrv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			directConns.Add(1)
		}
	}
	directSrv.Start()
	defer directSrv.Close()

	for i := 0; i < 3; i++ {
		baseOpts, err := dhan.BuildClientOptions(nil)
		if err != nil {
			t.Fatalf("BuildClientOptions(nil): %v", err)
		}
		opts := append(baseOpts, godhan.WithBaseURI(directSrv.URL))
		c := godhan.NewClient("client-1", "tok-1", opts...)
		if _, err := c.GetPositions(context.Background()); err != nil {
			t.Fatalf("direct call %d failed: %v", i, err)
		}
	}
	if got := directConns.Load(); got != 1 {
		t.Errorf("direct BuildClientOptions opened %d TCP connections across 3 clients, want 1", got)
	}

	// Proxied clients built via BuildClientOptions must reuse the proxy TCP connection pool.
	var proxyConns atomic.Int64
	proxySrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	proxySrv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			proxyConns.Add(1)
		}
	}
	proxySrv.Start()
	defer proxySrv.Close()

	u, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("parse proxySrv URL: %v", err)
	}
	proxyCfg := &dhan.ProxyConfig{
		Scheme: "http",
		Host:   u.Host,
	}
	for i := 0; i < 3; i++ {
		baseOpts, err := dhan.BuildClientOptions(proxyCfg)
		if err != nil {
			t.Fatalf("BuildClientOptions(proxyCfg): %v", err)
		}
		opts := append(baseOpts, godhan.WithBaseURI("http://example.invalid"))
		c := godhan.NewClient("client-2", "tok-2", opts...)
		if _, err := c.GetPositions(context.Background()); err != nil {
			t.Fatalf("proxied call %d failed: %v", i, err)
		}
	}
	if got := proxyConns.Load(); got != 1 {
		t.Errorf("proxied BuildClientOptions opened %d TCP connections across 3 clients, want 1", got)
	}
}

func TestBuildClientOptions_InvalidProxyReturnsError(t *testing.T) {
	cfg := &dhan.ProxyConfig{
		Scheme: "ftp",
		Host:   "10.0.0.1",
		Port:   8080,
	}
	if _, err := dhan.BuildClientOptions(cfg); err == nil {
		t.Fatalf("expected error for invalid proxy scheme, got nil")
	}
}
