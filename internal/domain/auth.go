package domain

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Platform user roles.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Consent types and current policy versions.
const (
	ConsentTypeTermsAndRisk    = "terms_and_risk"
	CurrentTermsAndRiskVersion = "2026-12-22.v1"
)

// UserConsent represents an immutable, versioned consent acceptance record.
type UserConsent struct {
	ID              int64      `json:"id"`
	UserID          *uuid.UUID `json:"userId,omitempty"`
	SubjectUserID   uuid.UUID  `json:"subjectUserId"`
	EmailSnapshot   string     `json:"emailSnapshot"`
	ConsentType     string     `json:"consentType"`
	DocumentVersion string     `json:"documentVersion"`
	IPAddress       string     `json:"ipAddress"`
	UserAgent       string     `json:"userAgent"`
	Source          string     `json:"source"`
	AcceptedAt      time.Time  `json:"acceptedAt"`
}

// ConsentRecord captures the consent payload to persist for a user.
type ConsentRecord struct {
	ConsentType     string
	DocumentVersion string
	IPAddress       string
	UserAgent       string
	Source          string
}

// Sentinel errors for user quota management.
var (
	ErrAccountQuotaExceeded       = errors.New("domain: account quota exceeded")
	ErrBrokerAccountQuotaExceeded = errors.New("domain: broker account quota exceeded")
)

// User represents an authenticated platform user.
type User struct {
	ID             uuid.UUID
	Email          string
	Username       string
	Name           string
	Phone          string
	Address        string
	GSTNumber      string
	PasswordHash   string
	Role           string
	Active         bool
	MaxIPs         int
	BrokerIPLimits map[string]int
	TotpSecret     *string
	TotpEnabled    bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// UserSummary provides an administrative overview of a platform user with related stats.
type UserSummary struct {
	ID             uuid.UUID      `json:"id"`
	Email          string         `json:"email"`
	Username       string         `json:"username"`
	Name           string         `json:"name"`
	Role           string         `json:"role"`
	Active         bool           `json:"active"`
	MaxIPs         int            `json:"maxIPs"`
	BrokerIPLimits map[string]int `json:"brokerIPLimits,omitempty"`
	Phone          string         `json:"phone,omitempty"`
	AccountCount   int            `json:"accountCount"`
	SessionCount   int            `json:"sessionCount"`
	CreatedAt      time.Time      `json:"createdAt"`
	UpdatedAt      time.Time      `json:"updatedAt"`
}

// Session represents an active session identified by the SHA-256 hash of its token.
type Session struct {
	ID         int64     `json:"id"`
	TokenHash  string    `json:"-"`
	UserID     uuid.UUID `json:"userId"`
	IPAddress  *string   `json:"ipAddress,omitempty"`
	UserAgent  *string   `json:"userAgent,omitempty"`
	ExpiresAt  time.Time `json:"expiresAt"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
}

// SessionWithUser is a combined view of a session and its owning user.
type SessionWithUser struct {
	Session Session
	User    User
}

type userCtxKey struct{}

// ContextWithUser returns a new context carrying the authenticated domain.User.
func ContextWithUser(ctx context.Context, user *User) context.Context {
	return context.WithValue(ctx, userCtxKey{}, user)
}

// UserFromContext extracts the authenticated domain.User from context, if present.
func UserFromContext(ctx context.Context) (*User, bool) {
	u, ok := ctx.Value(userCtxKey{}).(*User)
	return u, ok && u != nil
}

type skipBrokerSyncCtxKey struct{}

// WithSkipBrokerSync marks ctx so broker resolution builds a client from
// current DB state without blocking on synchronous headless login or portfolio sync.
func WithSkipBrokerSync(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipBrokerSyncCtxKey{}, true)
}

// ShouldSkipBrokerSync reports whether synchronous broker sync should be skipped.
func ShouldSkipBrokerSync(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(skipBrokerSyncCtxKey{}).(bool)
	return v
}

