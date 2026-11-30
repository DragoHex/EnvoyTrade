// Package domain holds pure types and rules for the copy-trade fan-out
// mechanism. Zero external dependencies beyond decimal — no store, no
// broker, no queue.
package domain

import "github.com/shopspring/decimal"

// SizingReason explains why SizeOrder returned the quantity it did. A
// follower that is skipped or capped must be visible, never silent, so
// every non-error outcome carries a reason worth recording alongside the
// follower_order row.
type SizingReason int

const (
	// ReasonOK: the computed quantity is exactly what was intended,
	// possibly after flooring to a lot multiple.
	ReasonOK SizingReason = iota
	// ReasonBelowOneLot: the ratio produced less than one full lot.
	// The follower is skipped for this signal, not upsized.
	ReasonBelowOneLot
	// ReasonCapped: the computed quantity exceeded max_qty_per_order
	// and was reduced to the largest lot multiple within the cap.
	ReasonCapped
	// ReasonBadInstrument: lot size is not a usable positive value.
	ReasonBadInstrument
	// ReasonInvalidRatio: clone_factor is not a usable positive value.
	ReasonInvalidRatio
	// ReasonFollowerInError: follower account is in error status and skipped.
	ReasonFollowerInError
	// ReasonFollowerPending: follower account is in pending/syncing status and skipped.
	ReasonFollowerPending
)

// String returns the string representation of a SizingReason.
func (r SizingReason) String() string {
	switch r {
	case ReasonOK:
		return "ok"
	case ReasonBelowOneLot:
		return "below_one_lot"
	case ReasonCapped:
		return "capped"
	case ReasonBadInstrument:
		return "bad_instrument"
	case ReasonInvalidRatio:
		return "invalid_ratio"
	case ReasonFollowerInError:
		return "follower_in_error"
	case ReasonFollowerPending:
		return "follower_pending"
	default:
		return "unknown"
	}
}

// SizeOrder computes the quantity a follower should place for a given
// master fill quantity, follower clone factor, instrument lot size, and
// optional per-link cap. It never exceeds the master's intent: the result
// is always floored to a lot multiple, never rounded up.
//
// This is the highest-risk function in the system — a bug here places
// real money in the market — so it is pure, deterministic, and uses
// decimal arithmetic throughout to avoid float64 drift.
func SizeOrder(masterQty int, ratio decimal.Decimal, lotSize int, maxQty int) (int, SizingReason) {
	if lotSize <= 0 {
		return 0, ReasonBadInstrument
	}
	if ratio.Sign() <= 0 {
		return 0, ReasonInvalidRatio
	}

	lot := decimal.NewFromInt(int64(lotSize))
	raw := decimal.NewFromInt(int64(masterQty)).Mul(ratio)
	lots := raw.Div(lot).Floor().IntPart()
	qty := int(lots) * lotSize

	if maxQty > 0 && qty > maxQty {
		capped := maxQty - maxQty%lotSize
		if capped == 0 {
			return 0, ReasonBelowOneLot
		}
		return capped, ReasonCapped
	}

	if qty == 0 {
		return 0, ReasonBelowOneLot
	}
	return qty, ReasonOK
}

// SnapToTick rounds a positive price to the nearest multiple of tickSize using
// decimal arithmetic. Non-positive prices or tick sizes are returned unchanged,
// and positive sub-half-tick prices are clamped to tickSize so they never collapse to zero.
func SnapToTick(price, tickSize decimal.Decimal) decimal.Decimal {
	if price.Sign() <= 0 || tickSize.Sign() <= 0 {
		return price
	}
	snapped := price.Div(tickSize).Round(0).Mul(tickSize)
	if snapped.Sign() <= 0 {
		return tickSize
	}
	return snapped
}
