package callback

import (
	"encoding/json"
	"time"

	"envoytrade/internal/domain"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	kiteconnect "github.com/zerodha/gokiteconnect/v4"
)

// IsTerminal reports whether a Kite order status is one fan-out and
// status-tracking care about. Delegates to domain.IsTerminal.
func IsTerminal(status string) bool {
	return domain.IsTerminal(status)
}

// ToMasterFill converts a Kite order update into the signal the engine
// fans out. masterID is supplied by the caller (resolved from the
// account the order belongs to), never trusted from the payload.
func ToMasterFill(o kiteconnect.Order, masterID uuid.UUID) domain.MasterFill {
	raw, _ := json.Marshal(o)
	price := o.Price
	if o.OrderType == "LIMIT" && price <= 0 && o.AveragePrice > 0 {
		price = o.AveragePrice
	}
	return domain.MasterFill{
		MasterID:        masterID,
		BrokerOrderID:   o.OrderID,
		Exchange:        o.Exchange,
		Tradingsymbol:   o.TradingSymbol,
		InstrumentToken: int64(o.InstrumentToken),
		TransactionType: o.TransactionType,
		Product:         o.Product,
		OrderType:       o.OrderType,
		FilledQuantity:  int(o.FilledQuantity),
		Price:           decimal.NewFromFloat(price),
		TriggerPrice:    decimal.NewFromFloat(o.TriggerPrice),
		AveragePrice:    decimal.NewFromFloat(o.AveragePrice),
		Status:          o.Status,
		OrderTimestamp:  EffectiveOrderTimestamp(o),
		RawPayload:      raw,
		Tag:             o.Tag,
	}
}

// ToOrderUpdate converts a Kite order update into an OrderUpdate event for a follower.
// It maps the full order parameters, facilitating both in-flight status updates
// and direct/manual order recording.
func ToOrderUpdate(o kiteconnect.Order, followerID uuid.UUID) domain.OrderUpdate {
	raw, _ := json.Marshal(o)
	return domain.OrderUpdate{
		FollowerID:      followerID,
		BrokerOrderID:   o.OrderID,
		Tradingsymbol:   o.TradingSymbol,
		Exchange:        o.Exchange,
		Product:         o.Product,
		TransactionType: o.TransactionType,
		OrderType:       o.OrderType,
		Quantity:        int(o.Quantity),
		Status:          o.Status,
		FilledQuantity:  int(o.FilledQuantity),
		AveragePrice:    decimal.NewFromFloat(o.AveragePrice),
		OrderTimestamp:  EffectiveOrderTimestamp(o),
		Tag:             o.Tag,
		RawPayload:      raw,
	}
}

// EffectiveOrderTimestamp prefers fill/update time over placement time so reconciliation
// polling evaluates when an order executed rather than when a LIMIT order was originally placed.
func EffectiveOrderTimestamp(o kiteconnect.Order) time.Time {
	for _, t := range []time.Time{
		o.ExchangeUpdateTimestamp.Time,
		o.OrderTimestamp.Time,
		o.ExchangeTimestamp.Time,
	} {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}
