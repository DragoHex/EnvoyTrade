package callback

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"
)

const maxPostbackBodyBytes = 1 << 20 // 1 MiB cap for direct/explicit routes

// flexInt32 unmarshals JSON numbers, string-encoded integers/floats, empty strings, or null.
// Angel One SmartAPI webhooks frequently encode quantity/filledshares as strings.
type flexInt32 int32

func (f *flexInt32) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		s = strings.TrimSpace(strings.Trim(s, `"`))
		if s == "" || s == "null" {
			*f = 0
			return nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 32); err == nil {
		*f = flexInt32(n)
		return nil
	}
	if fv, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(fv) || math.IsInf(fv, 0) || fv < math.MinInt32 || fv > math.MaxInt32 {
			return fmt.Errorf("integer value out of range %q", string(data))
		}
		*f = flexInt32(fv)
		return nil
	}
	return fmt.Errorf("invalid integer value %q", string(data))
}

// flexDecimal unmarshals JSON numbers/strings into decimal.Decimal while treating
// empty strings ("") and null as decimal.Zero.
type flexDecimal struct {
	decimal.Decimal
}

func (f *flexDecimal) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" || s == `""` {
		f.Decimal = decimal.Zero
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		if strings.TrimSpace(strings.Trim(s, `"`)) == "" {
			f.Decimal = decimal.Zero
			return nil
		}
	}
	return f.Decimal.UnmarshalJSON(data)
}

// postbackPayload mirrors SmartAPI PostbackPayload while tolerating string-encoded
// integer/decimal fields, optional clientcode/user-id, orderexecutiontime, and orderData envelopes.
type postbackPayload struct {
	Variety            string      `json:"variety"`
	OrderType          string      `json:"ordertype"`
	ProductType        string      `json:"producttype"`
	Duration           string      `json:"duration"`
	Price              flexDecimal `json:"price"`
	TriggerPrice       flexDecimal `json:"triggerprice"`
	Quantity           flexInt32   `json:"quantity"`
	DisclosedQuantity  flexInt32   `json:"disclosedquantity"`
	SquareOff          flexDecimal `json:"squareoff"`
	StopLoss           flexDecimal `json:"stoploss"`
	TrailingStopLoss   flexDecimal `json:"trailingstoploss"`
	TradingSymbol      string      `json:"tradingsymbol"`
	TransactionType    string      `json:"transactiontype"`
	Exchange           string      `json:"exchange"`
	SymbolToken        string      `json:"symboltoken"`
	InstrumentType     string      `json:"instrumenttype"`
	StrikePrice        flexDecimal `json:"strikeprice"`
	OptionType         string      `json:"optiontype"`
	ExpiryDate         string      `json:"expirydate"`
	LotSize            flexInt32   `json:"lotsize"`
	CancelSize         flexInt32   `json:"cancelsize"`
	AveragePrice       flexDecimal `json:"averageprice"`
	FilledShares       flexInt32   `json:"filledshares"`
	UnfilledShares     flexInt32   `json:"unfilledshares"`
	OrderID            string      `json:"orderid"`
	Text               string      `json:"text"`
	Status             string      `json:"status"`
	OrderStatus        string      `json:"orderstatus"`
	UpdateTime         string      `json:"updatetime"`
	ExchOrderUpdate    string      `json:"exchorderupdatetime"`
	FillID             string      `json:"fillid"`
	FillTime           string      `json:"filltime"`
	OrderExecutionTime string      `json:"orderexecutiontime"`
	ParentOrderID      string      `json:"parentorderid"`
	OrderTag           string      `json:"ordertag"`
	UniqueOrderID      string      `json:"uniqueorderid"`
	ClientCode         string      `json:"clientcode"`
	ClientCodeSnake    string      `json:"client_code"`
	UserID             string      `json:"user-id"`
}

func (p *postbackPayload) effectiveClientCode() string {
	for _, c := range []string{p.ClientCode, p.ClientCodeSnake, p.UserID} {
		if v := strings.TrimSpace(c); v != "" {
			return v
		}
	}
	return ""
}

func parsePostbackRequest(r *http.Request) (*postbackPayload, error) {
	if r == nil || r.Body == nil {
		return nil, fmt.Errorf("nil request or body")
	}
	defer r.Body.Close()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxPostbackBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read postback body: %w", err)
	}
	if len(body) > maxPostbackBodyBytes {
		return nil, fmt.Errorf("postback body exceeds %d bytes", maxPostbackBodyBytes)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("empty postback body")
	}

	var env struct {
		UserID       string          `json:"user-id"`
		OrderStatus  string          `json:"order-status"`
		ErrorMessage string          `json:"error-message"`
		OrderData    json.RawMessage `json:"orderData"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("unmarshal postback json: %w", err)
	}

	target := body
	if trimmed := bytes.TrimSpace(env.OrderData); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		target = trimmed
	}

	var p postbackPayload
	if err := json.Unmarshal(target, &p); err != nil {
		return nil, fmt.Errorf("unmarshal postback payload: %w", err)
	}

	if strings.TrimSpace(p.OrderStatus) == "" && strings.TrimSpace(p.Status) == "" && strings.TrimSpace(env.OrderStatus) != "" {
		p.OrderStatus = strings.TrimSpace(env.OrderStatus)
	}
	if strings.TrimSpace(p.Text) == "" && strings.TrimSpace(env.ErrorMessage) != "" {
		p.Text = strings.TrimSpace(env.ErrorMessage)
	}
	if p.effectiveClientCode() == "" && strings.TrimSpace(env.UserID) != "" {
		p.UserID = strings.TrimSpace(env.UserID)
	}
	return &p, nil
}
