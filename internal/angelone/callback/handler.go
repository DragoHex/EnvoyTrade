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

// OrderAccountLookup resolves account ownership for Angel One postbacks
// when client_code is not provided in the request or payload.
type OrderAccountLookup interface {
	FollowerAccountByOrderOrTag(ctx context.Context, brokerOrderID, tag string) (uuid.UUID, error)
	SingleActiveMasterByBroker(ctx context.Context, brokerName string) (uuid.UUID, error)
}

// Handler is an http.Handler for Angel One SmartAPI postback webhooks.
type Handler struct {
	Accounts        AccountLookup
	MasterFills     queue.Publisher[domain.MasterFill]
	FollowerUpdates queue.Publisher[domain.OrderUpdate]
	Logger          *slog.Logger
}

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := parsePostbackRequest(r)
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

	raw, _ := json.Marshal(p)

	ts := angelone.ParseOrderTimestamp(p.ExchOrderUpdate, p.UpdateTime, p.FillTime, p.OrderExecutionTime)
	if ts.IsZero() {
		ts = domain.NowIST()
	}

	avgPrice := p.AveragePrice.Decimal
	if avgPrice.IsZero() && !p.Price.IsZero() {
		avgPrice = p.Price.Decimal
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

	// SmartAPI PostbackPayload often omits clientcode. Resolve via:
	// 1. ?client_code= / X-ClientCode / payload clientcode|user-id
	// 2. follower_orders lookup by broker_order_id or idempotency_tag
	// 3. single active Angel One master account (when not a follower-prefixed tag)
	clientCode := strings.TrimSpace(r.URL.Query().Get("client_code"))
	if clientCode == "" {
		clientCode = strings.TrimSpace(r.Header.Get("X-ClientCode"))
	}
	if clientCode == "" {
		clientCode = p.effectiveClientCode()
	}

	var accountID uuid.UUID
	var role string
	ctx := r.Context()
	if clientCode != "" && h.Accounts != nil {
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
	} else if strings.TrimSpace(p.OrderID) != "" || strings.TrimSpace(p.OrderTag) != "" {
		if oal, ok := h.Accounts.(OrderAccountLookup); ok {
			fID, fErr := oal.FollowerAccountByOrderOrTag(ctx, strings.TrimSpace(p.OrderID), strings.TrimSpace(p.OrderTag))
			if fErr == nil {
				accountID = fID
				role = "follower"
			} else if !errors.Is(fErr, domain.ErrNotFound) {
				h.log().Error("angelone postback: follower order lookup failed, dropping",
					"order_id", p.OrderID, "tag", p.OrderTag, "error", fErr)
				w.WriteHeader(http.StatusOK)
				return
			} else if !isFollowerOnlyTag(p.OrderTag) {
				if mID, mErr := oal.SingleActiveMasterByBroker(ctx, "angelone"); mErr == nil {
					accountID = mID
					role = "master"
				} else {
					h.log().Warn("angelone postback: unable to resolve account without client_code, dropping",
						"order_id", p.OrderID, "tag", p.OrderTag)
					w.WriteHeader(http.StatusOK)
					return
				}
			} else {
				h.log().Warn("angelone postback: follower-tagged order not found, dropping",
					"order_id", p.OrderID, "tag", p.OrderTag)
				w.WriteHeader(http.StatusOK)
				return
			}
		} else if strings.TrimSpace(p.OrderID) != "" {
			role = "follower"
		} else {
			w.WriteHeader(http.StatusOK)
			return
		}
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
				Price:           p.Price.Decimal,
				TriggerPrice:    p.TriggerPrice.Decimal,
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

func isFollowerOnlyTag(tag string) bool {
	t := strings.ToLower(strings.TrimSpace(tag))
	if t == "" {
		return false
	}
	return strings.HasPrefix(t, domain.SquareOffTagPrefix) || strings.HasPrefix(t, "rb")
}
