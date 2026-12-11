package kite

import (
	"net/http"
	"testing"

	"envoytrade/internal/broker"
)

func TestKiteProxyAliasAndDirectSyncHTTPClient(t *testing.T) {
	// Kite ProxyConfig/RESTClientFor aliases must share the unified broker pool.
	cfg := ProxyConfig{
		Scheme:       "https",
		Host:         "10.30.1.1",
		Port:         8080,
		ClientID:     "u1",
		ClientSecret: "p1",
	}
	c1, err := RESTClientFor(cfg)
	if err != nil {
		t.Fatalf("RESTClientFor error: %v", err)
	}
	c2, err := broker.RESTClientFor(broker.ProxyConfig(cfg))
	if err != nil {
		t.Fatalf("broker.RESTClientFor error: %v", err)
	}
	if c1.Transport.(*http.Transport) != c2.Transport.(*http.Transport) {
		t.Errorf("expected kite.RESTClientFor and broker.RESTClientFor to share transport pointer")
	}

	// Unproxied sync HTTP client helper must return the shared direct transport.
	d1 := syncHTTPClientFor(nil, "kite")
	d2 := syncHTTPClientFor(nil, "kite")
	if d1 == nil || d2 == nil {
		t.Fatal("expected non-nil direct HTTP client for unproxied kite sync")
	}
	if d1.Transport.(*http.Transport) != d2.Transport.(*http.Transport) {
		t.Errorf("expected unproxied kite sync to reuse direct transport pointer")
	}

	// Proxied sync HTTP client takes precedence over direct client.
	if got := syncHTTPClientFor(c1, "kite"); got != c1 {
		t.Errorf("expected proxied HTTP client to be returned unchanged")
	}
	// testbroker leaves default nil so SetBaseURL local client behavior is preserved.
	if got := syncHTTPClientFor(nil, "testbroker"); got != nil {
		t.Errorf("expected nil HTTP client override for testbroker, got %v", got)
	}
}
