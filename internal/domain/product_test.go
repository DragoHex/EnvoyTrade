package domain

import "testing"

func TestNormalizeProduct(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "canonical MIS", in: "MIS", want: "MIS"},
		{name: "dhan/angelone INTRADAY", in: "INTRADAY", want: "MIS"},
		{name: "lowercase intra with spaces", in: "  intra ", want: "MIS"},
		{name: "canonical NRML", in: "NRML", want: "NRML"},
		{name: "dhan MARGIN", in: "MARGIN", want: "NRML"},
		{name: "angelone CARRYFORWARD", in: "carryforward", want: "NRML"},
		{name: "NORMAL", in: " normal ", want: "NRML"},
		{name: "canonical CNC", in: "CNC", want: "CNC"},
		{name: "angelone DELIVERY", in: "delivery", want: "CNC"},
		{name: "MTF passthrough", in: "mtf", want: "MTF"},
		{name: "CO passthrough", in: "co", want: "CO"},
		{name: "BO passthrough", in: "bo", want: "BO"},
		{name: "BFO passthrough", in: "bfo", want: "BFO"},
		{name: "empty string", in: "", want: ""},
		{name: "whitespace only", in: "   ", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeProduct(tc.in); got != tc.want {
				t.Errorf("NormalizeProduct(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
