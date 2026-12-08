package angelone

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"envoytrade/internal/domain"

	"github.com/DragoHex/goangelone"
)

var (
	// ErrInvalidInput indicates validation failure on Angel One input arguments.
	ErrInvalidInput = errors.New("angelone: invalid input")
)

// TranslateError maps goangelone SDK and transport errors to EnvoyTrade domain sentinels.
// Transient network/gateway failures map to domain.ErrBrokerUnreachable; auth failures map
// to domain.ErrAuthExpired; RMS/margin/validation errors remain terminal without "timeout" text.
func TranslateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrUnproxiedNotAllowed) ||
		errors.Is(err, domain.ErrAuthExpired) ||
		errors.Is(err, domain.ErrBrokerUnreachable) ||
		errors.Is(err, domain.ErrNotFound) {
		return err
	}

	if errors.Is(err, goangelone.ErrAuthExpired) {
		return fmt.Errorf("%w: %w", domain.ErrAuthExpired, err)
	}
	if errors.Is(err, goangelone.ErrNotFound) {
		return fmt.Errorf("%w: %w", domain.ErrNotFound, err)
	}
	if errors.Is(err, goangelone.ErrInsufficientFunds) ||
		errors.Is(err, goangelone.ErrInvalidInput) ||
		errors.Is(err, goangelone.ErrPermissionDenied) ||
		errors.Is(err, goangelone.ErrIPNotWhitelisted) ||
		errors.Is(err, goangelone.ErrOrderNotModifiable) {
		return err
	}
	if errors.Is(err, goangelone.ErrBrokerUnavailable) || errors.Is(err, goangelone.ErrRateLimited) {
		return fmt.Errorf("%w: %w", domain.ErrBrokerUnreachable, err)
	}

	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", domain.ErrBrokerUnreachable, err)
	}

	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized") ||
		strings.Contains(msg, "token expired") || strings.Contains(msg, "invalid token") ||
		strings.Contains(msg, "invalid jwt") || strings.Contains(msg, "session expired") {
		return fmt.Errorf("%w: %w", domain.ErrAuthExpired, err)
	}
	if strings.Contains(msg, "proxy") || strings.Contains(msg, "tunnel") ||
		strings.Contains(msg, "connection refused") || strings.Contains(msg, "502") ||
		strings.Contains(msg, "503") || strings.Contains(msg, "504") ||
		strings.Contains(msg, "unreachable") || strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "timed out") || strings.Contains(msg, "eof") {
		return fmt.Errorf("%w: %w", domain.ErrBrokerUnreachable, err)
	}

	return err
}

// IsAuthError reports whether err represents an expired or invalid authentication session.
func IsAuthError(err error) bool {
	return errors.Is(err, domain.ErrAuthExpired) || errors.Is(err, goangelone.ErrAuthExpired)
}

// IsTransientError reports whether err represents a temporary gateway, proxy, or network outage.
func IsTransientError(err error) bool {
	return errors.Is(err, domain.ErrBrokerUnreachable) ||
		errors.Is(err, goangelone.ErrBrokerUnavailable) ||
		errors.Is(err, goangelone.ErrRateLimited)
}

// IsTerminalRejection reports whether err is a permanent broker/RMS/input rejection that must not be retried.
func IsTerminalRejection(err error) bool {
	return errors.Is(err, goangelone.ErrInsufficientFunds) ||
		errors.Is(err, goangelone.ErrInvalidInput) ||
		errors.Is(err, goangelone.ErrPermissionDenied) ||
		errors.Is(err, goangelone.ErrIPNotWhitelisted) ||
		errors.Is(err, goangelone.ErrOrderNotModifiable) ||
		errors.Is(err, ErrInvalidInput) ||
		errors.Is(err, domain.ErrUnproxiedNotAllowed)
}
