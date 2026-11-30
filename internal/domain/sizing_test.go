package domain_test

import (
	"strconv"
	"testing"

	"envoytrade/internal/domain"

	"github.com/shopspring/decimal"
)

func ratio(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		panic(err)
	}
	return d
}

func TestSizeOrder(t *testing.T) {
	tests := []struct {
		name       string
		masterQty  int
		ratio      decimal.Decimal
		lotSize    int
		maxQty     int
		wantQty    int
		wantReason domain.SizingReason
	}{
		{
			name:       "exact multiple of lot size",
			masterQty:  100,
			ratio:      ratio("0.5"),
			lotSize:    10,
			maxQty:     0,
			wantQty:    50,
			wantReason: domain.ReasonOK,
		},
		{
			name:       "sub-lot ratio rounds down to zero",
			masterQty:  10,
			ratio:      ratio("0.05"),
			lotSize:    10,
			maxQty:     0,
			wantQty:    0,
			wantReason: domain.ReasonBelowOneLot,
		},
		{
			name:       "huge ratio capped, cap rounds down to lot multiple",
			masterQty:  1000,
			ratio:      ratio("2"),
			lotSize:    10,
			maxQty:     105,
			wantQty:    100,
			wantReason: domain.ReasonCapped,
		},
		{
			name:       "maxQty zero means no cap",
			masterQty:  1000,
			ratio:      ratio("2"),
			lotSize:    10,
			maxQty:     0,
			wantQty:    2000,
			wantReason: domain.ReasonOK,
		},
		{
			name:       "lot size zero is a bad instrument",
			masterQty:  100,
			ratio:      ratio("1"),
			lotSize:    0,
			maxQty:     0,
			wantQty:    0,
			wantReason: domain.ReasonBadInstrument,
		},
		{
			name:       "lot size negative is a bad instrument",
			masterQty:  100,
			ratio:      ratio("1"),
			lotSize:    -10,
			maxQty:     0,
			wantQty:    0,
			wantReason: domain.ReasonBadInstrument,
		},
		{
			name:       "master quantity zero yields below one lot",
			masterQty:  0,
			ratio:      ratio("1"),
			lotSize:    10,
			maxQty:     0,
			wantQty:    0,
			wantReason: domain.ReasonBelowOneLot,
		},
		{
			name:       "ratio zero is invalid, distinct from below-one-lot",
			masterQty:  100,
			ratio:      ratio("0"),
			lotSize:    10,
			maxQty:     0,
			wantQty:    0,
			wantReason: domain.ReasonInvalidRatio,
		},
		{
			name:       "negative ratio is invalid",
			masterQty:  100,
			ratio:      ratio("-0.5"),
			lotSize:    10,
			maxQty:     0,
			wantQty:    0,
			wantReason: domain.ReasonInvalidRatio,
		},
		{
			name:       "floored qty exactly equal to maxQty is OK, not capped",
			masterQty:  100,
			ratio:      ratio("1"),
			lotSize:    10,
			maxQty:     100,
			wantQty:    100,
			wantReason: domain.ReasonOK,
		},
		{
			name:       "maxQty not a multiple of lot size rounds cap down",
			masterQty:  1000,
			ratio:      ratio("1"),
			lotSize:    30,
			maxQty:     100,
			wantQty:    90,
			wantReason: domain.ReasonCapped,
		},
		{
			name:       "large master qty with fractional ratio keeps decimal precision",
			masterQty:  1_000_000,
			ratio:      ratio("0.0000013"),
			lotSize:    1,
			maxQty:     0,
			wantQty:    1,
			wantReason: domain.ReasonOK,
		},
		{
			name:       "cap below one lot after rounding is still below one lot, not capped",
			masterQty:  1000,
			ratio:      ratio("1"),
			lotSize:    10,
			maxQty:     5,
			wantQty:    0,
			wantReason: domain.ReasonBelowOneLot,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotQty, gotReason := domain.SizeOrder(tc.masterQty, tc.ratio, tc.lotSize, tc.maxQty)
			if gotQty != tc.wantQty {
				t.Errorf("qty = %d, want %d", gotQty, tc.wantQty)
			}
			if gotReason != tc.wantReason {
				t.Errorf("reason = %v, want %v", gotReason, tc.wantReason)
			}
		})
	}
}

func TestSizingReason_String(t *testing.T) {
	cases := []struct {
		reason domain.SizingReason
		want   string
	}{
		{domain.ReasonOK, "ok"},
		{domain.ReasonBelowOneLot, "below_one_lot"},
		{domain.ReasonCapped, "capped"},
		{domain.ReasonBadInstrument, "bad_instrument"},
		{domain.ReasonInvalidRatio, "invalid_ratio"},
		{domain.ReasonFollowerInError, "follower_in_error"},
		{domain.ReasonFollowerPending, "follower_pending"},
	}
	for _, tc := range cases {
		if got := tc.reason.String(); got != tc.want {
			t.Errorf("reason.String() = %q, want %q", got, tc.want)
		}
	}
}

func TestSnapToTick(t *testing.T) {
	tests := []struct {
		name     string
		price    string
		tickSize string
		want     string
	}{
		// Positive cases (including real Nov 12 failures)
		{name: "SENSEX avgPrc rounds down to nearest 0.05", price: "196.66", tickSize: "0.05", want: "196.65"},
		{name: "CRUDEOILM avgPrc rounds up to nearest 0.05", price: "200.14", tickSize: "0.05", want: "200.15"},
		{name: "already valid tick is a no-op", price: "196.65", tickSize: "0.05", want: "196.65"},
		{name: "equity 0.01 tick rounds cleanly", price: "100.036", tickSize: "0.01", want: "100.04"},
		{name: "MCX 0.50 tick rounds to nearest half", price: "2450.3", tickSize: "0.50", want: "2450.5"},
		{name: "currency 0.0025 tick rounds cleanly", price: "84.1234", tickSize: "0.0025", want: "84.1225"},
		{name: "half-tick tie rounds away from zero", price: "196.675", tickSize: "0.05", want: "196.70"},
		// Negative and edge cases
		{name: "zero tick size leaves price unchanged", price: "196.66", tickSize: "0", want: "196.66"},
		{name: "negative tick size leaves price unchanged", price: "196.66", tickSize: "-0.05", want: "196.66"},
		{name: "zero price stays zero", price: "0", tickSize: "0.05", want: "0"},
		{name: "negative price stays unchanged", price: "-10.12", tickSize: "0.05", want: "-10.12"},
		{name: "tiny positive sub-half-tick clamps to tickSize instead of zero", price: "0.02", tickSize: "0.05", want: "0.05"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.SnapToTick(ratio(tc.price), ratio(tc.tickSize))
			want := ratio(tc.want)
			if !got.Equal(want) {
				t.Errorf("SnapToTick(%s, %s) = %s, want %s", tc.price, tc.tickSize, got.String(), want.String())
			}
		})
	}

	t.Run("float64 serialization has no IEEE-754 drift", func(t *testing.T) {
		snapped := domain.SnapToTick(ratio("196.66"), ratio("0.05"))
		f, _ := snapped.Float64()
		if got := strconv.FormatFloat(f, 'f', -1, 64); got != "196.65" {
			t.Errorf("formatted float64 = %q, want %q", got, "196.65")
		}
	})
}
