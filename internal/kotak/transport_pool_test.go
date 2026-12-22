package kotak

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestPooledKotakHTTPClient_ReusesTransportAndRejectsInvalidProxy(t *testing.T) {
	// Direct (empty proxyURL) must reuse a single *http.Transport across calls.
	d1, err := pooledKotakHTTPClient("")
	if err != nil {
		t.Fatalf("pooledKotakHTTPClient(\"\") error: %v", err)
	}
	d2, err := pooledKotakHTTPClient("  ")
	if err != nil {
		t.Fatalf("pooledKotakHTTPClient(whitespace) error: %v", err)
	}
	if d1.Transport.(*http.Transport) != d2.Transport.(*http.Transport) {
		t.Errorf("expected direct Kotak clients to share transport pointer")
	}

	// Proxied calls for the same proxy URL must reuse a single *http.Transport.
	p1, err := pooledKotakHTTPClient("http://user:pass@10.20.1.1:8080")
	if err != nil {
		t.Fatalf("pooledKotakHTTPClient(proxy) error: %v", err)
	}
	p2, err := pooledKotakHTTPClient("http://user:pass@10.20.1.1:8080")
	if err != nil {
		t.Fatalf("pooledKotakHTTPClient(proxy) second call error: %v", err)
	}
	if p1.Transport.(*http.Transport) != p2.Transport.(*http.Transport) {
		t.Errorf("expected proxied Kotak clients to share transport pointer")
	}
	if p1.Transport == d1.Transport {
		t.Errorf("proxied and direct transports must remain distinct")
	}

	// Malformed proxy URL must return an error.
	if _, err := pooledKotakHTTPClient("://bad-proxy"); err == nil {
		t.Errorf("expected error for malformed proxy URL")
	}
}

func TestHeadlessLogin_InvalidProxyReturnsError(t *testing.T) {
	_, err := HeadlessLogin(context.Background(), HeadlessLoginCredentials{
		ConsumerKey: "ck-1",
		Mobile:      "9876543210",
		UCC:         "UCC1",
		MPIN:        "123456",
		TOTPSecret:  "JBSWY3DPEHPK3PXP",
		ProxyURL:    "://bad-proxy",
	})
	if err == nil || !strings.Contains(err.Error(), "build kotak http client") {
		t.Fatalf("HeadlessLogin with invalid proxy error = %v, want build kotak http client error", err)
	}
}
