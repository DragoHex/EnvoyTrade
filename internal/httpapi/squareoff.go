package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"envoytrade/internal/domain"

	"github.com/google/uuid"
)

// SquareOffService declares what the square-off and position-exit endpoints need.
type SquareOffService interface {
	SquareOffGroup(ctx context.Context, groupID uuid.UUID, symbols []string) (domain.SquareOffResult, error)
	SquareOffAccount(ctx context.Context, accountID uuid.UUID, symbols []string) (domain.SquareOffResult, error)
	ExitPosition(ctx context.Context, accountID uuid.UUID, req domain.ExitPositionRequest) (domain.SquareOffResult, error)
}

func writeSquareOffError(w http.ResponseWriter, notFoundMsg string, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, notFoundMsg)
	case errors.Is(err, domain.ErrInvalidInput),
		errors.Is(err, domain.ErrAccountDisabled),
		errors.Is(err, domain.ErrUnproxiedNotAllowed),
		errors.Is(err, domain.ErrIPRequired):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrAuthExpired):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, domain.ErrBrokerUnreachable):
		writeError(w, http.StatusBadGateway, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *handlers) postGroupSquareOff(w http.ResponseWriter, r *http.Request) {
	if h.squareOffSvc == nil {
		writeError(w, http.StatusNotImplemented, "square off service not configured")
		return
	}

	groupID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid group id")
		return
	}

	var req domain.SquareOffRequest
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "malformed JSON body")
			return
		}
	}

	result, err := h.squareOffSvc.SquareOffGroup(r.Context(), groupID, req.Symbols)
	if err != nil {
		writeSquareOffError(w, "group not found", err)
		return
	}

	writeJSON(w, http.StatusOK, result)
}

func (h *handlers) postAccountSquareOff(w http.ResponseWriter, r *http.Request) {
	if h.squareOffSvc == nil {
		writeError(w, http.StatusNotImplemented, "square off service not configured")
		return
	}

	accountID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid account id")
		return
	}

	var req domain.SquareOffRequest
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "malformed JSON body")
			return
		}
	}

	result, err := h.squareOffSvc.SquareOffAccount(r.Context(), accountID, req.Symbols)
	if err != nil {
		writeSquareOffError(w, "account not found", err)
		return
	}

	writeJSON(w, http.StatusOK, result)
}

func (h *handlers) postAccountExitPosition(w http.ResponseWriter, r *http.Request) {
	if h.squareOffSvc == nil {
		writeError(w, http.StatusNotImplemented, "square off service not configured")
		return
	}

	accountID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid account id")
		return
	}

	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "request body is required")
		return
	}
	var req domain.ExitPositionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "malformed JSON body")
		return
	}

	result, err := h.squareOffSvc.ExitPosition(r.Context(), accountID, req)
	if err != nil {
		writeSquareOffError(w, "account not found", err)
		return
	}

	writeJSON(w, http.StatusOK, result)
}
