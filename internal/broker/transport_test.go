package broker_test

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"envoytrade/internal/broker"
)

func TestTransportPool_ReusesTransport(t *testing.T) {
	pool := broker.NewTransportPool()

	cfg := broker.ProxyConfig{
		Scheme:       "https",
		Host:         "192.168.1.100",
		Port:         8080,
		ClientID:     "user1",
		ClientSecret: "pass1",
	}

	client1, err := pool.GetClient(cfg)
	if err != nil {
		t.Fatalf("first GetClient failed: %v", err)
	}

	client2, err := pool.GetClient(cfg)
	if err != nil {
		t.Fatalf("second GetClient failed: %v", err)
	}

	if client1.Transport == nil || client2.Transport == nil {
		t.Fatalf("expected non-nil Transports")
	}

	// Pointer equality confirms TCP/TLS keep-alive connection reuse
	if client1.Transport != client2.Transport {
		t.Errorf("expected client1.Transport == client2.Transport, got different pointers")
	}
}

func TestTransportPool_InvalidProxy(t *testing.T) {
	pool := broker.NewTransportPool()

	cfg := broker.ProxyConfig{
		Host: "", // missing host
	}

	_, err := pool.GetClient(cfg)
	if err == nil {
		t.Errorf("expected error for empty proxy host, got nil")
	}
}

func TestTransportPool_ConcurrentAccess(t *testing.T) {
	pool := broker.NewTransportPool()
	cfg := broker.ProxyConfig{
		Scheme:       "https",
		Host:         "10.0.0.1",
		Port:         8888,
		ClientID:     "u",
		ClientSecret: "p",
	}

	const concurrency = 50
	var wg sync.WaitGroup
	wg.Add(concurrency)

	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			client, err := pool.GetClient(cfg)
			if err != nil {
				t.Errorf("GetClient error: %v", err)
				return
			}
			if client.Timeout != 10*time.Second {
				t.Errorf("Timeout = %v, want 10s", client.Timeout)
			}
		}()
	}

	wg.Wait()
}

func TestTransportPool_DirectClientReusesTransport(t *testing.T) {
	pool := broker.NewTransportPool()

	c1 := pool.GetDirectClient()
	c2 := pool.GetDirectClient()
	if c1 == nil || c2 == nil {
		t.Fatal("expected non-nil direct HTTP clients")
	}
	if c1.Timeout != 15*time.Second {
		t.Errorf("direct client Timeout = %v, want 15s", c1.Timeout)
	}
	tr1, ok1 := c1.Transport.(*http.Transport)
	tr2, ok2 := c2.Transport.(*http.Transport)
	if !ok1 || !ok2 || tr1 == nil {
		t.Fatal("expected *http.Transport on direct clients")
	}
	if tr1 != tr2 {
		t.Errorf("expected same *http.Transport pointer for direct client: %p != %p", tr1, tr2)
	}
	if tr1.Proxy != nil {
		t.Errorf("expected nil Proxy on direct transport")
	}

	// Package-level DirectClient() must also reuse a single transport.
	d1 := broker.DirectClient()
	d2 := broker.DirectClient()
	if d1.Transport != d2.Transport {
		t.Errorf("expected broker.DirectClient() to reuse transport")
	}
}

func TestTransportPool_GetClientByURL_ReusesAndIsolates(t *testing.T) {
	pool := broker.NewTransportPool()

	// Empty proxy URL delegates to direct pooled transport.
	directViaURL, err := pool.GetClientByURL("")
	if err != nil {
		t.Fatalf("GetClientByURL(\"\") error: %v", err)
	}
	if directViaURL.Transport != pool.GetDirectClient().Transport {
		t.Errorf("empty proxyURL should reuse direct transport")
	}

	// Same proxy URL reuses identical *http.Transport pointer with 15s timeout.
	c1, err := pool.GetClientByURL("http://user:pass@10.0.0.1:8080")
	if err != nil {
		t.Fatalf("GetClientByURL valid error: %v", err)
	}
	c2, err := pool.GetClientByURL("  http://user:pass@10.0.0.1:8080  ")
	if err != nil {
		t.Fatalf("GetClientByURL trimmed valid error: %v", err)
	}
	if c1.Timeout != 15*time.Second {
		t.Errorf("Timeout = %v, want 15s", c1.Timeout)
	}
	if c1.Transport != c2.Transport {
		t.Errorf("expected same transport pointer for same proxy URL: %p != %p", c1.Transport, c2.Transport)
	}

	// Distinct proxy URL allocates distinct *http.Transport pointer.
	c3, err := pool.GetClientByURL("https://user:pass@10.0.0.2:8443")
	if err != nil {
		t.Fatalf("GetClientByURL second proxy error: %v", err)
	}
	if c1.Transport == c3.Transport {
		t.Errorf("expected distinct transport pointers for distinct proxy URLs")
	}

	// Invalid URLs fail cleanly.
	for _, bad := range []string{"://not-a-url", "ftp://10.0.0.1:8080", "http://"} {
		if _, err := pool.GetClientByURL(bad); err == nil {
			t.Errorf("expected error for invalid proxy URL %q", bad)
		}
	}

	// Package-level ClientForProxyURL reuses transport.
	p1, err := broker.ClientForProxyURL("http://10.0.0.9:3128")
	if err != nil {
		t.Fatalf("ClientForProxyURL error: %v", err)
	}
	p2, err := broker.ClientForProxyURL("http://10.0.0.9:3128")
	if err != nil {
		t.Fatalf("ClientForProxyURL second call error: %v", err)
	}
	if p1.Transport != p2.Transport {
		t.Errorf("expected ClientForProxyURL to reuse transport")
	}
}

func TestTransportPool_ConcurrentDirectAndByURL(t *testing.T) {
	pool := broker.NewTransportPool()
	const workers = 32
	directPtrs := make([]http.RoundTripper, workers)
	proxyPtrs := make([]http.RoundTripper, workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			directPtrs[idx] = pool.GetDirectClient().Transport
			c, err := pool.GetClientByURL("http://10.0.0.5:8080")
			if err != nil {
				t.Errorf("GetClientByURL failed: %v", err)
				return
			}
			proxyPtrs[idx] = c.Transport
		}(i)
	}
	wg.Wait()

	for i := 1; i < workers; i++ {
		if directPtrs[i] != directPtrs[0] {
			t.Fatalf("direct transport mismatch at %d", i)
		}
		if proxyPtrs[i] != proxyPtrs[0] {
			t.Fatalf("proxy transport mismatch at %d", i)
		}
	}
}
