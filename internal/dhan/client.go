package dhan

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"envoytrade/internal/broker"

	"github.com/DragoHex/godhan"
)

// DefaultHTTPTransport returns a production-tuned *http.Transport with ForceAttemptHTTP2: true.
// ForceAttemptHTTP2 ensures that Go's transport properly activates HTTP/2 ALPN handling
// and transparently frames requests/responses when routed through HTTPS forward proxies.
func DefaultHTTPTransport() *http.Transport {
	return &http.Transport{
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   50,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ForceAttemptHTTP2:     true,
	}
}

// DefaultHTTPClient returns a pooled direct HTTP client backed by broker.DefaultTransportPool (15s timeout).
func DefaultHTTPClient() *http.Client {
	return broker.DirectClient()
}

// BuildClientOptions constructs godhan functional options with a pooled, ForceAttemptHTTP2-enabled
// HTTP client for both direct and proxied egress so connections are reused across polls and orders.
func BuildClientOptions(proxyCfg *ProxyConfig, extraOpts ...godhan.Option) ([]godhan.Option, error) {
	var opts []godhan.Option
	if proxyCfg != nil && strings.TrimSpace(proxyCfg.Host) != "" {
		scheme := strings.TrimSpace(proxyCfg.Scheme)
		if scheme == "" {
			scheme = "https"
		}
		hostPort := strings.TrimSpace(proxyCfg.Host)
		if proxyCfg.Port > 0 {
			hostPort = fmt.Sprintf("%s:%d", hostPort, proxyCfg.Port)
		}
		u := &url.URL{
			Scheme: scheme,
			Host:   hostPort,
		}
		if proxyCfg.ClientID != "" || proxyCfg.ClientSecret != "" {
			u.User = url.UserPassword(proxyCfg.ClientID, proxyCfg.ClientSecret)
		}
		pooled, err := broker.ClientForProxyURL(u.String())
		if err != nil {
			return nil, fmt.Errorf("build dhan proxy client: %w", err)
		}
		opts = append(opts, godhan.WithHTTPClient(pooled))
	} else {
		opts = append(opts, godhan.WithHTTPClient(DefaultHTTPClient()))
	}
	opts = append(opts, extraOpts...)
	return opts, nil
}
