# Clean-Room Reference Code Templates

Production-grade, vendor-neutral Go implementations of core broker SDK components, reflecting architectural patterns for both static and dynamic brokers.

---

## 1. HTTP Transport Pipeline & Gateway Seam (`transport.go`)

Supports dynamic gateway re-binding, keep-alive pooling, custom headers, standard JSON, form-encoding, and wrapped payloads (`jData`):

```go
package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// HTTPClient defines the transport interface seam for testability and proxy injection.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Transport executes HTTP requests, manages connection pooling, and handles dynamic gateways.
type Transport struct {
	client     HTTPClient
	baseURI    string
	timeout    time.Duration
	userAgent  string
	authHeader string
	customHeaders map[string]string
	mu         sync.RWMutex
}

func NewDefaultTransport(baseURI string) *Transport {
	return &Transport{
		baseURI:   strings.TrimRight(baseURI, "/"),
		timeout:   10 * time.Second,
		userAgent: "BrokerGoSDK/1.0",
		customHeaders: make(map[string]string),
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

// SetBaseURI updates the active target gateway base URL dynamically.
func (t *Transport) SetBaseURI(uri string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.baseURI = strings.TrimRight(uri, "/")
}

// SetHeader configures a persistent header across subsequent requests.
func (t *Transport) SetHeader(key, val string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.customHeaders[key] = val
}

// ExecuteJData encodes a struct into a form-encoded jData URL parameter.
func (t *Transport) ExecuteJData(ctx context.Context, method, endpoint string, payload interface{}, out interface{}) error {
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal jData payload: %w", err)
	}
	form := url.Values{}
	form.Set("jData", string(jsonBytes))
	return t.ExecuteForm(ctx, method, endpoint, form, out)
}

// ExecuteForm dispatches standard application/x-www-form-urlencoded requests.
func (t *Transport) ExecuteForm(ctx context.Context, method, endpoint string, form url.Values, out interface{}) error {
	body := bytes.NewReader([]byte(form.Encode()))
	headers := http.Header{"Content-Type": []string{"application/x-www-form-urlencoded"}}
	return t.executeRaw(ctx, method, endpoint, body, headers, out)
}

// ExecuteJSON dispatches standard application/json requests.
func (t *Transport) ExecuteJSON(ctx context.Context, method, endpoint string, body interface{}, headers http.Header, out interface{}) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal json body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	if headers == nil {
		headers = http.Header{}
	}
	headers.Set("Content-Type", "application/json")
	return t.executeRaw(ctx, method, endpoint, bodyReader, headers, out)
}

func (t *Transport) executeRaw(ctx context.Context, method, endpoint string, body io.Reader, headers http.Header, out interface{}) error {
	t.mu.RLock()
	base := t.baseURI
	auth := t.authHeader
	customs := make(map[string]string, len(t.customHeaders))
	for k, v := range t.customHeaders {
		customs[k] = v
	}
	t.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, method, base+endpoint, body)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("User-Agent", t.userAgent)
	req.Header.Set("Accept", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for k, v := range customs {
		req.Header.Set(k, v)
	}
	for k, v := range headers {
		req.Header[k] = v
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBrokerUnavailable, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response body: %w", err)
	}

	// Resilient error detection (catches broker errors returned inside HTTP 200)
	if resp.StatusCode >= http.StatusBadRequest || strings.Contains(string(respBytes), `"stat":"Not_Ok"`) {
		return parseAPIError(resp.StatusCode, respBytes)
	}

	if out != nil {
		return json.Unmarshal(respBytes, out)
	}
	return nil
}
```

---

## 2. Flexible Timestamp Deserializer (`time.go`)

Handles diverse non-standard datetime layouts:

```go
package models

import (
	"fmt"
	"strings"
	"time"
)

type BrokerTime struct {
	time.Time
}

var acceptedFormats = []string{
	"2006/01/02 15:04:05",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

func (bt *BrokerTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), "\"")
	if s == "" || s == "null" {
		bt.Time = time.Time{}
		return nil
	}

	for _, format := range acceptedFormats {
		if t, err := time.Parse(format, s); err == nil {
			bt.Time = t
			return nil
		}
	}

	return fmt.Errorf("unable to parse datetime %q into BrokerTime", s)
}
```

---

## 3. Binary Batch De-framing & Divider Scaling (`parser.go`)

For brokers utilizing compact little-endian or big-endian binary frames:

```go
package feed

import (
	"encoding/binary"
	"fmt"
	"sync"

	"github.com/shopspring/decimal"
)

type Parser struct {
	dividers map[string]float64
	mu       sync.RWMutex
}

func NewParser() *Parser {
	return &Parser{dividers: make(map[string]float64)}
}

func (p *Parser) SetDivider(segment string, divider float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dividers[segment] = divider
}

func (p *Parser) GetDivider(segment string) float64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	d, ok := p.dividers[segment]
	if !ok || d <= 0 {
		return 100.0 // Default safe scaling fallback
	}
	return d
}

// ParseBatch de-frames multi-packet binary buffers safely without buffer overflow.
func (p *Parser) ParseBatch(buf []byte, segment string) ([]Tick, error) {
	var ticks []Tick
	offset := 0

	for offset < len(buf) {
		if len(buf)-offset < 4 {
			return nil, fmt.Errorf("truncated packet header at offset %d", offset)
		}

		pktLen := int(binary.LittleEndian.Uint16(buf[offset : offset+2]))
		if offset+4+pktLen > len(buf) {
			return nil, fmt.Errorf("packet length exceeds buffer boundary")
		}

		payload := buf[offset+4 : offset+4+pktLen]
		offset += 4 + pktLen

		if len(payload) >= 8 {
			token := binary.LittleEndian.Uint32(payload[0:4])
			rawPrice := int32(binary.LittleEndian.Uint32(payload[4:8]))
			price := decimal.NewFromFloat(float64(rawPrice) / p.GetDivider(segment))

			ticks = append(ticks, Tick{
				InstrumentToken: token,
				LastPrice:       price,
			})
		}
	}

	return ticks, nil
}
```

---

## 4. Modern Error Taxonomy with Sentinel Wrapping (`errors.go`)

```go
package broker

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var (
	ErrAuthExpired        = errors.New("authentication expired or invalid credentials")
	ErrInsufficientFunds  = errors.New("insufficient balance")
	ErrOrderNotModifiable = errors.New("order cannot be modified as it is already executed or cancelled")
	ErrNotFound           = errors.New("resource not found")
	ErrInvalidInput       = errors.New("invalid request parameters")
	ErrBrokerUnavailable  = errors.New("broker gateway unreachable")
)

type APIError struct {
	StatusCode int    `json:"stCode"`
	Status     string `json:"stat"`
	Message    string `json:"emsg"`
	Err        error  `json:"-"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("broker api error [%d]: %s", e.StatusCode, e.Message)
}

func (e *APIError) Unwrap() error {
	return e.Err
}

func parseAPIError(httpStatus int, body []byte) error {
	var env struct {
		Stat   string `json:"stat"`
		StCode int    `json:"stCode"`
		EMsg   string `json:"emsg"`
	}

	if err := json.Unmarshal(body, &env); err == nil && (env.Stat == "Not_Ok" || env.StCode > 0) {
		var sentinel error
		switch env.StCode {
		case 1004:
			sentinel = ErrInsufficientFunds
		case 1006:
			sentinel = ErrOrderNotModifiable
		case 401:
			sentinel = ErrAuthExpired
		default:
			sentinel = ErrInvalidInput
		}

		return &APIError{
			StatusCode: env.StCode,
			Status:     env.Stat,
			Message:    env.EMsg,
			Err:        sentinel,
		}
	}

	return &APIError{
		StatusCode: httpStatus,
		Message:    strings.TrimSpace(string(body)),
		Err:        ErrBrokerUnavailable,
	}
}
```
