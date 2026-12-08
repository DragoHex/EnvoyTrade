package callback

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"envoytrade/internal/angelone"
	"envoytrade/internal/domain"
	"envoytrade/internal/queue"

	"github.com/DragoHex/goangelone"
	"github.com/DragoHex/goangelone/models"
	"github.com/google/uuid"
)

// AccountLookup resolves the account a postback belongs to.
type AccountLookup interface {
	AccountByBrokerUserID(ctx context.Context, brokerUserID string) (id uuid.UUID, role string, apiSecret string, err error)
}

// SymbolResolver maps Angel One's (exchange, symbolToken) to canonical (exchange, tradingsymbol).
type SymbolResolver interface {
	ResolveToSymbol(exchangeSegment, securityID string) (exchange string, tradingsymbol string, err error)
}

// Handler is an http.Handler for Angel One SmartAPI postback webhooks.
type Handler struct {
	Accounts        AccountLookup
	MasterFills     queue.Publisher[domain.MasterFill]
	FollowerUpdates queue.Publisher[domain.OrderUpdate]
	Resolver        SymbolResolver
	Logger          *slog.Logger
}

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := goangelone.ParsePostbackRequest(r)
	if err != nil {
		h.log().Warn("angelone postback: malformed json body", "error", err)
		http.Error(w, "malformed body", http.StatusBadRequest)
		return
	}

	effStatus := strings.TrimSpace(p.OrderStatus)
	if effStatus == "" {
		effStatus = strings.TrimSpace(p.Status)
	}
	if !goangelone.IsTerminalStatus(effStatus) {
		h.log().Debug("angelone postback: non-terminal status ignored", "order_id", p.OrderID, "status", effStatus)
		w.WriteHeader(http.StatusOK)
		return
	}
	normStatus := models.NormalizeOrderStatus(effStatus)

	exchange := angelone.NormalizeExchange(p.Exchange)
	symbol := strings.TrimSpace(p.TradingSymbol)
	if h.Resolver != nil && strings.TrimSpace(p.SymbolToken) != "" {
		seg := strings.TrimSpace(p.Exchange)
		if seg == "" {
			seg = exchange
		}
		if ex, sym, err := h.Resolver.ResolveToSymbol(seg, p.SymbolToken); err == nil {
			exchange = ex
			symbol = sym
		}
	}

	raw, _ := json.Marshal(p)

	ts := domain.NowIST()
	for _, cand := range []string{p.ExchOrderUpdate, p.UpdateTime, p.FillTime} {
		s := strings.TrimSpace(cand)
		if s == "" {
			continue
		}
		if parsed := domain.ParseIST(s); !parsed.IsZero() {
			ts = parsed
			break
		}
		var bt models.BrokerTime
		if err := bt.UnmarshalJSON([]byte(`"` + s + `"`)); err == nil && !bt.IsZero() {
			ts = bt.In(domain.IST)
			break
		}
	}

	avgPrice := p.AveragePrice
	if avgPrice.IsZero() && !p.Price.IsZero() {
		avgPrice = p.Price
	}

	txType := "BUY"
	if strings.EqualFold(strings.TrimSpace(p.TransactionType), "SELL") || strings.EqualFold(strings.TrimSpace(p.TransactionType), "S") {
		txType = "SELL"
	}

	orderType := "MARKET"
	switch strings.ToUpper(strings.TrimSpace(p.OrderType)) {
	case "LIMIT", "L":
		orderType = "LIMIT"
	case "STOPLOSS_LIMIT", "SL":
		orderType = "SL"
	case "STOPLOSS_MARKET", "SL-M", "SLM":
		orderType = "SL-M"
	}

	product := angelone.NormalizeProduct(p.ProductType)

	// SmartAPI PostbackPayload omits clientcode/checksum. Resolve via ?client_code= / X-ClientCode when provided,
	// or route follower updates directly by BrokerOrderID when using a shared app webhook URL.
	clientCode := strings.TrimSpace(r.URL.Query().Get("client_code"))
	if clientCode == "" {
		clientCode = strings.TrimSpace(r.Header.Get("X-ClientCode"))
	}

	var accountID uuid.UUID
	var role string
	if clientCode != "" && h.Accounts != nil {
		ctx := r.Context()
		var lookupErr error
		if bal, ok := h.Accounts.(interface {
			AccountByBrokerAndUserID(ctx context.Context, brokerName, brokerUserID string) (uuid.UUID, string, string, error)
		}); ok {
			accountID, role, _, lookupErr = bal.AccountByBrokerAndUserID(ctx, "angelone", clientCode)
			if errors.Is(lookupErr, domain.ErrNotFound) {
				accountID, role, _, lookupErr = h.Accounts.AccountByBrokerUserID(ctx, clientCode)
			}
		} else {
			accountID, role, _, lookupErr = h.Accounts.AccountByBrokerUserID(ctx, clientCode)
		}
		if lookupErr != nil {
			h.log().Warn("angelone postback: unknown client_code, dropping", "client_code", clientCode, "error", lookupErr)
			w.WriteHeader(http.StatusOK)
			return
		}
	} else if strings.TrimSpace(p.OrderID) != "" {
		role = "follower"
	} else {
		w.WriteHeader(http.StatusOK)
		return
	}

	switch role {
	case "master":
		if h.MasterFills != nil {
			fill := domain.MasterFill{
				MasterID:        accountID,
				BrokerOrderID:   p.OrderID,
				Exchange:        exchange,
				Tradingsymbol:   symbol,
				TransactionType: txType,
				Product:         product,
				OrderType:       orderType,
				FilledQuantity:  int(p.FilledShares),
				Price:           p.Price,
				TriggerPrice:    p.TriggerPrice,
				AveragePrice:    avgPrice,
				Status:          normStatus,
				OrderTimestamp:  ts,
				RawPayload:      raw,
				Tag:             p.OrderTag,
			}
			if err := h.MasterFills.Publish(r.Context(), fill); err != nil {
				h.log().Error("angelone postback: failed to publish master fill", "order_id", p.OrderID, "error", err)
			}
		}
	case "follower":
		if h.FollowerUpdates != nil {
			upd := domain.OrderUpdate{
				FollowerID:      accountID,
				BrokerOrderID:   p.OrderID,
				Tradingsymbol:   symbol,
				Exchange:        exchange,
				Product:         product,
				TransactionType: txType,
				OrderType:       orderType,
				Quantity:        int(p.Quantity),
				Status:          normStatus,
				FilledQuantity:  int(p.FilledShares),
				AveragePrice:    avgPrice,
				OrderTimestamp:  ts,
				Tag:             p.OrderTag,
				RawPayload:      raw,
			}
			if err := h.FollowerUpdates.Publish(r.Context(), upd); err != nil {
				h.log().Error("angelone postback: failed to publish follower update", "order_id", p.OrderID, "error", err)
			}
		}
	}

	w.WriteHeader(http.StatusOK)
}
