package angelone

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"envoytrade/internal/domain"
)

// JWTClaims holds decoded claims from an Angel One SmartAPI JWT access token.
type JWTClaims struct {
	ClientCode string    `json:"clientcode"`
	Username   string    `json:"username"`
	Sub        string    `json:"sub"`
	Exp        int64     `json:"exp"`
	ExpiresAt  time.Time `json:"-"`
}

// EffectiveClientCode returns the client code resolved from clientcode, username, or sub claims.
func (c *JWTClaims) EffectiveClientCode() string {
	for _, v := range []string{c.ClientCode, c.Username, c.Sub} {
		if trimmed := strings.ToUpper(strings.TrimSpace(v)); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ParseAngelJWT decodes the unencrypted payload claims from an Angel One JWT access token.
// Signature verification is performed upstream by Angel One SmartAPI servers.
func ParseAngelJWT(token string) (*JWTClaims, error) {
	token = strings.TrimSpace(token)
	token = strings.TrimPrefix(token, "Bearer ")
	token = strings.TrimSpace(token)

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid jwt: expected 3 dot-separated segments")
	}

	payloadSegment := parts[1]
	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadSegment)
	if err != nil {
		payloadBytes, err = base64.URLEncoding.DecodeString(payloadSegment)
		if err != nil {
			return nil, fmt.Errorf("decode jwt payload: %w", err)
		}
	}

	var claims JWTClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, fmt.Errorf("unmarshal jwt payload: %w", err)
	}
	if claims.Exp > 0 {
		claims.ExpiresAt = time.Unix(claims.Exp, 0).In(domain.IST)
	}
	return &claims, nil
}
