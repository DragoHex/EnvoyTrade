package angelone

import (
	"testing"
	"time"
)

func TestParseAngelJWT(t *testing.T) {
	exp := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC).Unix()
	tok := makeTestJWT(t, "a123456", exp)

	claims, err := ParseAngelJWT("Bearer " + tok)
	if err != nil {
		t.Fatalf("ParseAngelJWT error = %v", err)
	}
	if claims.EffectiveClientCode() != "A123456" {
		t.Errorf("EffectiveClientCode = %q, want A123456", claims.EffectiveClientCode())
	}
	if claims.ExpiresAt.Unix() != exp {
		t.Errorf("ExpiresAt = %d, want %d", claims.ExpiresAt.Unix(), exp)
	}

	if _, err := ParseAngelJWT("not-a-jwt"); err == nil {
		t.Fatal("expected error for malformed jwt")
	}
}
