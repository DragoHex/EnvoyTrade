package domain

import "strings"

// NormalizeProduct converts broker-native product codes (Dhan MARGIN/INTRADAY,
// Angel One CARRYFORWARD/DELIVERY, etc.) into EnvoyTrade's canonical MIS/NRML/CNC
// enum. Unknown non-empty codes are returned trimmed and uppercased.
func NormalizeProduct(product string) string {
	norm := strings.ToUpper(strings.TrimSpace(product))
	switch norm {
	case "MIS", "INTRADAY", "INTRA":
		return "MIS"
	case "NRML", "MARGIN", "NORMAL", "CARRYFORWARD":
		return "NRML"
	case "CNC", "DELIVERY":
		return "CNC"
	default:
		return norm
	}
}
