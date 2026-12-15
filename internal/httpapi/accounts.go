package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"envoytrade/internal/angelone"
	"envoytrade/internal/crypto"
	"envoytrade/internal/dhan"
	"envoytrade/internal/domain"
	"envoytrade/internal/kotak"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// AccountsStore is what the Accounts page needs: the CopyToggle/Stop
// Copy field (enabled), the master Stop/Start field (active), full
// account listing/creation/deletion, and the follow-link terms edit
// (cloneFactor, maxQtyPerOrder, status).
type AccountsStore interface {
	SetFollowLinkEnabled(ctx context.Context, followerID uuid.UUID, enabled bool) error
	SetAccountActive(ctx context.Context, id uuid.UUID, active bool) error
	SetAccountAccessToken(ctx context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error
	Accounts(ctx context.Context, ids []uuid.UUID) ([]domain.Account, error)
	AccountRole(ctx context.Context, id uuid.UUID) (string, error)
	CreateAccount(ctx context.Context, id uuid.UUID, name, role, broker, brokerUserID, apiKey, apiSecret, ipAddress string) error
	CreateAccountWithCredentials(ctx context.Context, id uuid.UUID, name, role, broker, brokerUserID, apiKey, apiSecret, ipAddress, encPassword, encTotpSecret string) (uuid.UUID, error)
	SetAccountName(ctx context.Context, id uuid.UUID, name string) error
	SetAccountIPAddress(ctx context.Context, id uuid.UUID, ip string) error
	SetAccountAPIKey(ctx context.Context, id uuid.UUID, apiKey string) error
	SetAccountAPISecret(ctx context.Context, id uuid.UUID, apiSecret string) error
	SetAccountEncryptedCredentials(ctx context.Context, id uuid.UUID, encPassword, encTotpSecret string) error
	CreateFollowLink(ctx context.Context, link domain.FollowLink) error
	UpdateFollowLinkTerms(ctx context.Context, followerID uuid.UUID, cloneFactor decimal.Decimal, maxQtyPerOrder *int) error
	SetAccountStatus(ctx context.Context, id uuid.UUID, status domain.AccountStatus) error
	GroupDetail(ctx context.Context, id uuid.UUID) (domain.GroupDetail, error)
	DeleteAccount(ctx context.Context, id uuid.UUID) error
	DeleteFollowLink(ctx context.Context, followerID uuid.UUID) error
	ProxyIPByAddress(ctx context.Context, ipAddress string) (domain.ProxyIP, error)
	CheckAccountQuota(ctx context.Context, userID uuid.UUID, broker string) error
	SwitchAccountRole(ctx context.Context, params domain.SwitchAccountRoleParams) (domain.SwitchAccountRoleResult, error)
}

type accountResponse struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Role            string  `json:"role"`
	Broker          string  `json:"broker"`
	BrokerAccountID string  `json:"brokerAccountId"`
	ApiKey          *string `json:"apiKey,omitempty"`
	ApiSecret       *string `json:"apiSecret,omitempty"`
	IP              *string `json:"ip"`
	GroupID         *string `json:"groupId"`
	GroupName       *string `json:"groupName"`
	MasterID        *string `json:"masterId"`
	CloneFactor     *string `json:"cloneFactor"`
	MaxQtyPerOrder  *int    `json:"maxQtyPerOrder"`
	Enabled         bool    `json:"enabled"`
	Active          bool    `json:"active"`
	Status          string  `json:"status"`
	AuthStatus      *string `json:"authStatus,omitempty"`
	AuthError       *string `json:"authError,omitempty"`
}

func toAccountResponse(a domain.Account) accountResponse {
	resp := accountResponse{
		ID:              a.ID.String(),
		Name:            a.Name,
		Role:            a.Role,
		Broker:          a.Broker,
		BrokerAccountID: a.BrokerAccountID,
		MaxQtyPerOrder:  a.MaxQtyPerOrder,
		Enabled:         a.Enabled,
		Active:          a.Active,
		Status:          a.Status,
		GroupName:       a.GroupName,
	}
	if a.AuthStatus != "" {
		st := a.AuthStatus
		resp.AuthStatus = &st
	}
	if a.AuthError != "" {
		ae := domain.SanitizeAuthError(a.AuthError)
		resp.AuthError = &ae
	}
	if a.ApiKey != "" {
		k := a.ApiKey
		resp.ApiKey = &k
	}
	if a.ApiSecret != "" {
		s := a.ApiSecret
		resp.ApiSecret = &s
	}
	if a.IPAddress != "" {
		ip := a.IPAddress
		resp.IP = &ip
	}
	if a.GroupID != nil {
		s := a.GroupID.String()
		resp.GroupID = &s
	}
	if a.MasterID != nil {
		s := a.MasterID.String()
		resp.MasterID = &s
	}
	if a.CloneFactor != nil {
		s := a.CloneFactor.String()
		resp.CloneFactor = &s
	}
	return resp
}

// getAccounts lists every account, for the Accounts page's flat list. An
// optional ?ids=uuid,uuid filters to a specific set — how the
// group-management page hydrates full fields for a group's members
// (whose IDs it already has from GET /groups/{masterId}).
func (h *handlers) getAccounts(w http.ResponseWriter, r *http.Request) {
	var ids []uuid.UUID
	if raw := r.URL.Query().Get("ids"); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			id, err := uuid.Parse(strings.TrimSpace(s))
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid id in ids filter")
				return
			}
			ids = append(ids, id)
		}
	}

	accounts, err := h.store.Accounts(r.Context(), ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list accounts")
		return
	}
	resp := make([]accountResponse, len(accounts))
	for i, a := range accounts {
		resp[i] = toAccountResponse(a)
	}
	writeJSON(w, http.StatusOK, resp)
}

func validateIP(raw *string, role string) (string, error) {
	val := ""
	if raw != nil {
		val = strings.TrimSpace(*raw)
	}
	if role == "follower" {
		if val == "" {
			return "", errors.New("ip is required for follower accounts")
		}
	}
	if val == "" {
		return "", nil
	}
	addr, err := netip.ParseAddr(val)
	if err != nil || (!addr.Is4() && !addr.Is6()) {
		return "", errors.New("invalid IP address: must be a valid IPv4 or IPv6 address")
	}
	return val, nil
}

type postAccountRequest struct {
	Name            string  `json:"name"`
	Role            string  `json:"role"`
	Broker          string  `json:"broker"`
	BrokerAccountID string  `json:"brokerAccountId"`
	ApiKey          string  `json:"apiKey"`
	ApiSecret       string  `json:"apiSecret"`
	AccessToken     *string `json:"accessToken"`
	Password        *string `json:"password"`
	TotpSecret      *string `json:"totpSecret"`
	IP              *string `json:"ip"`
	IPAddress       *string `json:"ipAddress"`
	CloneFactor     any     `json:"cloneFactor"`
	CapitalRatio    any     `json:"capitalRatio"`
	MaxQtyPerOrder  any     `json:"maxQtyPerOrder"`
	GroupID         *string `json:"groupId"`
	MasterID        *string `json:"masterId"`
}

// postAccount creates a master or follower account, for the Accounts
// page's "Add Account" drawer.
func (h *handlers) postAccount(w http.ResponseWriter, r *http.Request) {
	var req postAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "malformed JSON body")
		return
	}
	broker := strings.ToLower(strings.TrimSpace(req.Broker))
	if broker == "kotak" {
		broker = "kotakneo"
	}
	if broker == "angel" || broker == "angel-one" || broker == "angel_one" || broker == "angel one" ||
		broker == "angelbroking" || broker == "angel-broking" || broker == "angel_broking" || broker == "angel broking" {
		broker = "angelone"
	}
	if broker != "kite" && broker != "testbroker" && broker != "dhan" && broker != "kotakneo" && broker != "angelone" {
		writeError(w, http.StatusBadRequest, `broker must be "kite", "dhan", "kotakneo", "angelone", or "testbroker"`)
		return
	}
	req.Broker = broker
	if req.Role != "master" && req.Role != "follower" {
		writeError(w, http.StatusBadRequest, `role must be "master" or "follower"`)
		return
	}
	if req.BrokerAccountID == "" {
		writeError(w, http.StatusBadRequest, "brokerAccountId is required")
		return
	}
	req.BrokerAccountID = strings.TrimSpace(req.BrokerAccountID)
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		req.Name = req.BrokerAccountID
	}
	req.ApiKey = strings.TrimSpace(req.ApiKey)
	req.ApiSecret = strings.TrimSpace(req.ApiSecret)

	if broker == "kotakneo" {
		normMobile, err := kotak.NormalizeMobileNumber(req.ApiKey)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid Kotak Neo mobile number: "+err.Error())
			return
		}
		req.ApiKey = normMobile
	}
	if broker == "angelone" {
		normCode, err := angelone.NormalizeClientCode(req.BrokerAccountID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid Angel One client code: "+err.Error())
			return
		}
		req.BrokerAccountID = normCode
		if req.ApiKey == "" {
			writeError(w, http.StatusBadRequest, "apiKey (SmartAPI API Key) is required for angelone")
			return
		}
	}

	if u, ok := domain.UserFromContext(r.Context()); ok && u != nil {
		if err := h.store.CheckAccountQuota(r.Context(), u.ID, broker); err != nil {
			if errors.Is(err, domain.ErrAccountQuotaExceeded) || errors.Is(err, domain.ErrBrokerAccountQuotaExceeded) {
				writeError(w, http.StatusForbidden, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to check account quota: "+err.Error())
			return
		}
	}

	var rawIP *string
	if req.IP != nil {
		rawIP = req.IP
	} else if req.IPAddress != nil {
		rawIP = req.IPAddress
	}
	validIP, err := validateIP(rawIP, req.Role)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if validIP != "" {
		proxyIP, err := h.store.ProxyIPByAddress(r.Context(), validIP)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				writeError(w, http.StatusBadRequest, "IP address is not registered in proxy pool")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to check proxy IP")
			return
		}
		if !proxyIP.MatchesBroker(broker) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("proxy IP %s is whitelisted for %s, not %s", validIP, proxyIP.WhitelistedBrokers, broker))
			return
		}
	}

	var cloneFactor decimal.Decimal = decimal.NewFromInt(1)
	var parsedMaxQty *int
	var masterID uuid.UUID
	var groupID uuid.UUID
	var groupName string
	var attachGroup bool
	if req.Role == "follower" {
		cf, hasCF, err := parseFlexibleDecimal(req.CloneFactor)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cloneFactor: "+err.Error())
			return
		}
		if !hasCF {
			var hasCR bool
			cf, hasCR, err = parseFlexibleDecimal(req.CapitalRatio)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid capitalRatio: "+err.Error())
				return
			}
			if !hasCR {
				cf = decimal.NewFromInt(1)
			}
		}
		if cf.Sign() <= 0 {
			writeError(w, http.StatusBadRequest, "invalid cloneFactor: must be greater than 0")
			return
		}
		cloneFactor = cf

		pQty, err := parseFlexibleInt(req.MaxQtyPerOrder)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid maxQtyPerOrder: "+err.Error())
			return
		}
		if pQty != nil && *pQty < 0 {
			writeError(w, http.StatusBadRequest, "invalid maxQtyPerOrder: cannot be negative")
			return
		}
		parsedMaxQty = pQty
		if req.GroupID != nil && strings.TrimSpace(*req.GroupID) != "" {
			parsedGroup, err := uuid.Parse(strings.TrimSpace(*req.GroupID))
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid groupId")
				return
			}
			gDetail, err := h.store.GroupDetail(r.Context(), parsedGroup)
			if err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					writeError(w, http.StatusBadRequest, "group not found")
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to resolve group")
				return
			}
			groupID = gDetail.GroupID
			masterID = gDetail.MasterID
			groupName = gDetail.GroupName
			attachGroup = true
		} else if req.MasterID != nil && strings.TrimSpace(*req.MasterID) != "" {
			parsedMaster, err := uuid.Parse(strings.TrimSpace(*req.MasterID))
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid masterId")
				return
			}
			gDetail, err := h.store.GroupDetail(r.Context(), parsedMaster)
			if err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					writeError(w, http.StatusBadRequest, "selected master has no group; create a group first")
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to resolve master group")
				return
			}
			groupID = gDetail.GroupID
			masterID = gDetail.MasterID
			groupName = gDetail.GroupName
			attachGroup = true
		}
	}

	id := uuid.New()
	var encPass, encTotp string
	if req.Password != nil && strings.TrimSpace(*req.Password) != "" {
		enc, err := crypto.Encrypt(strings.TrimSpace(*req.Password))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encrypt password")
			return
		}
		encPass = enc
	}
	if req.TotpSecret != nil && strings.TrimSpace(*req.TotpSecret) != "" {
		enc, err := crypto.Encrypt(strings.TrimSpace(*req.TotpSecret))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encrypt totp secret")
			return
		}
		encTotp = enc
	}

	var dhanExpiresAt *time.Time
	if broker == "dhan" && req.AccessToken != nil && strings.TrimSpace(*req.AccessToken) != "" {
		claims, err := dhan.ParseDhanJWT(*req.AccessToken)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid Dhan access token: "+err.Error())
			return
		}
		if claims.DhanClientID != req.BrokerAccountID {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("access token belongs to Dhan client ID %s, but account is configured for %s", claims.DhanClientID, req.BrokerAccountID))
			return
		}
		if !claims.ExpiresAt.IsZero() && claims.ExpiresAt.Before(time.Now()) {
			writeError(w, http.StatusBadRequest, "access token is already expired")
			return
		}
		if !claims.ExpiresAt.IsZero() {
			dhanExpiresAt = &claims.ExpiresAt
		}
	}

	resolvedID, err := h.store.CreateAccountWithCredentials(r.Context(), id, req.Name, req.Role, req.Broker, req.BrokerAccountID, req.ApiKey, req.ApiSecret, validIP, encPass, encTotp)
	if errors.Is(err, domain.ErrIPAlreadyAssigned) {
		writeError(w, http.StatusConflict, "IP address "+validIP+" is already assigned to another account")
		return
	}
	if errors.Is(err, domain.ErrDuplicate) {
		writeError(w, http.StatusConflict, "an account with this brokerAccountId already exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create account")
		return
	}
	id = resolvedID

	initialStatus := "ok"
	if req.AccessToken != nil && strings.TrimSpace(*req.AccessToken) != "" {
		var expiresAt *time.Time
		authStatus := "authenticated"
		if broker == "dhan" {
			expiresAt = dhanExpiresAt
			if expiresAt == nil {
				exp := time.Now().UTC().Add(24 * time.Hour)
				expiresAt = &exp
			}
			authStatus = "pending"
			initialStatus = "pending"
		}
		if err := h.store.SetAccountAccessToken(r.Context(), id, strings.TrimSpace(*req.AccessToken), expiresAt, authStatus, ""); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to set access token")
			return
		}
	} else if encPass != "" && encTotp != "" {
		initialStatus = "pending"
		_ = h.store.SetAccountAccessToken(r.Context(), id, "", nil, "pending", "")
	} else if broker == "testbroker" {
		initialStatus = "pending"
		_ = h.store.SetAccountAccessToken(r.Context(), id, "", nil, "pending", "")
	}

	if h.syncer != nil && ((encPass != "" && encTotp != "") || (broker == "dhan" && req.AccessToken != nil && strings.TrimSpace(*req.AccessToken) != "") || broker == "testbroker") {
		go func() {
			_ = h.syncer.SyncAccountPortfolio(context.Background(), id)
		}()
	}

	resp := accountResponse{
		ID:              id.String(),
		Name:            req.Name,
		Role:            req.Role,
		Broker:          req.Broker,
		BrokerAccountID: req.BrokerAccountID,
		Enabled:         true,
		Active:          true,
		Status:          initialStatus,
	}
	if req.ApiKey != "" {
		resp.ApiKey = &req.ApiKey
	}
	if req.ApiSecret != "" {
		resp.ApiSecret = &req.ApiSecret
	}
	if validIP != "" {
		resp.IP = &validIP
	}
	if req.Role == "follower" {
		if attachGroup {
			maxQty := 0
			if parsedMaxQty != nil {
				maxQty = *parsedMaxQty
			}
			link := domain.FollowLink{
				FollowerID:     id,
				GroupID:        groupID,
				MasterID:       masterID,
				CloneFactor:    cloneFactor,
				MaxQtyPerOrder: maxQty,
				Enabled:        true,
			}
			if err := h.store.CreateFollowLink(r.Context(), link); err != nil {
				writeError(w, http.StatusInternalServerError, "account created but failed to attach to group")
				return
			}
			if masterID != uuid.Nil {
				masterIDStr := masterID.String()
				resp.MasterID = &masterIDStr
			}
			if groupID != uuid.Nil {
				groupIDStr := groupID.String()
				resp.GroupID = &groupIDStr
			}
			if groupName != "" {
				resp.GroupName = &groupName
			}
			cloneFactorStr := cloneFactor.String()
			resp.CloneFactor = &cloneFactorStr
			resp.MaxQtyPerOrder = parsedMaxQty
		}
		if h.followerRegistrar != nil {
			h.registerFollower(r.Context(), id)
		}
	}
	writeJSON(w, http.StatusCreated, resp)
}

type patchAccountRequest struct {
	Name           *string `json:"name"`
	Enabled        *bool   `json:"enabled"`
	Active         *bool   `json:"active"`
	CloneFactor    any     `json:"cloneFactor"`
	CapitalRatio   any     `json:"capitalRatio"`
	MaxQtyPerOrder any     `json:"maxQtyPerOrder"`
	Status         *string `json:"status"`
	IP             *string `json:"ip"`
	IPAddress      *string `json:"ipAddress"`
	ApiKey         *string `json:"apiKey"`
	ApiSecret      *string `json:"apiSecret"`
	AccessToken    *string `json:"accessToken"`
	Password       *string `json:"password"`
	TotpSecret     *string `json:"totpSecret"`
	GroupID        *string `json:"groupId"`
}

// writePatchStoreError writes the appropriate error response for a store
// error from a PATCH/DELETE mutation and reports whether it did so.
func writePatchStoreError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "account not found")
	default:
		writeError(w, http.StatusInternalServerError, "failed to update account")
	}
	return true
}

func (h *handlers) patchAccount(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid account id")
		return
	}

	var req patchAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "malformed JSON body")
		return
	}

	updated := false
	needsFollowerRegister := false
	resp := map[string]any{}

	if req.Name != nil {
		if writePatchStoreError(w, h.store.SetAccountName(r.Context(), id, *req.Name)) {
			return
		}
		resp["name"] = *req.Name
		updated = true
	}
	if req.Active != nil {
		if writePatchStoreError(w, h.store.SetAccountActive(r.Context(), id, *req.Active)) {
			return
		}
		role, _ := h.store.AccountRole(r.Context(), id)
		if h.tickerMgr != nil && role == "master" {
			if *req.Active {
				_ = h.tickerMgr.StartMaster(r.Context(), id)
			} else {
				_ = h.tickerMgr.StopMaster(id)
			}
		}
		resp["active"] = *req.Active
		if !*req.Active {
			needsFollowerRegister = false
			if role == "follower" {
				if writePatchStoreError(w, h.store.SetFollowLinkEnabled(r.Context(), id, false)) {
					return
				}
				resp["enabled"] = false
				if h.followerRegistrar != nil {
					h.followerRegistrar.UnregisterFollower(id)
				}
			}
			if h.brokerEvicter != nil {
				h.brokerEvicter.Evict(id)
			}
		} else {
			if role == "follower" {
				needsFollowerRegister = true
			}
		}
		updated = true
	}
	if req.Enabled != nil {
		if writePatchStoreError(w, h.store.SetFollowLinkEnabled(r.Context(), id, *req.Enabled)) {
			return
		}
		resp["enabled"] = *req.Enabled
		if *req.Enabled {
			if writePatchStoreError(w, h.store.SetAccountActive(r.Context(), id, true)) {
				return
			}
			resp["active"] = true
			needsFollowerRegister = true
		} else {
			needsFollowerRegister = false
			if h.followerRegistrar != nil {
				h.followerRegistrar.UnregisterFollower(id)
			}
		}
		if h.rebalanceSvc != nil {
			if masterID, err := h.store.ResolveMasterID(r.Context(), id); err == nil {
				go func(mID uuid.UUID) {
					_, _ = h.rebalanceSvc.ComputeGroupDiff(context.Background(), mID)
				}(masterID)
			}
		}
		updated = true
	}
	if req.GroupID != nil {
		role, err := h.store.AccountRole(r.Context(), id)
		if errors.Is(err, domain.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to check account role")
			return
		}
		if role != "follower" {
			writeError(w, http.StatusBadRequest, "group can only be set on follower accounts")
			return
		}

		rawGroupID := strings.TrimSpace(*req.GroupID)
		if rawGroupID == "" {
			// Detach from current group if any
			if err := h.store.DeleteFollowLink(r.Context(), id); err != nil && !errors.Is(err, domain.ErrNotFound) {
				writeError(w, http.StatusInternalServerError, "failed to detach from group")
				return
			}
			if h.followerRegistrar != nil {
				h.followerRegistrar.UnregisterFollower(id)
			}
			resp["groupId"] = nil
			resp["masterId"] = nil
			resp["groupName"] = nil
			updated = true
		} else {
			parsedGroupID, err := uuid.Parse(rawGroupID)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid groupId")
				return
			}
			gDetail, err := h.store.GroupDetail(r.Context(), parsedGroupID)
			if err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					writeError(w, http.StatusBadRequest, "group not found")
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to resolve group")
				return
			}

			// Delete existing link if present, then insert new link
			_ = h.store.DeleteFollowLink(r.Context(), id)
			cf := decimal.NewFromInt(1)
			if parsedCF, hasCF, err := parseFlexibleDecimal(req.CloneFactor); err == nil && hasCF && parsedCF.Sign() > 0 {
				cf = parsedCF
			}
			maxQty := 0
			var parsedMaxQty *int
			if pQty, err := parseFlexibleInt(req.MaxQtyPerOrder); err == nil && pQty != nil && *pQty >= 0 {
				maxQty = *pQty
				parsedMaxQty = pQty
			}
			err = h.store.CreateFollowLink(r.Context(), domain.FollowLink{
				FollowerID:     id,
				GroupID:        gDetail.GroupID,
				MasterID:       gDetail.MasterID,
				CloneFactor:    cf,
				MaxQtyPerOrder: maxQty,
				Enabled:        true,
			})
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to attach account to group")
				return
			}
			needsFollowerRegister = true
			resp["groupId"] = gDetail.GroupID.String()
			resp["groupName"] = gDetail.GroupName
			resp["masterId"] = gDetail.MasterID.String()
			resp["cloneFactor"] = cf.String()
			resp["maxQtyPerOrder"] = parsedMaxQty
			updated = true
		}
	}
	if req.CloneFactor != nil || req.CapitalRatio != nil || req.MaxQtyPerOrder != nil {
		if req.GroupID == nil { // only apply if not already handled by GroupID above
			linkResp, ok := h.applyFollowLinkTerms(w, r, id, req)
			if !ok {
				return
			}
			for k, v := range linkResp {
				resp[k] = v
			}
			updated = true
		}
	}
	if req.Status != nil {
		status, err := domain.ParseAccountStatus(*req.Status)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if writePatchStoreError(w, h.store.SetAccountStatus(r.Context(), id, status)) {
			return
		}
		resp["status"] = status.ToAPI()
		updated = true
	}
	if req.IP != nil || req.IPAddress != nil {
		rawIP := req.IP
		if rawIP == nil {
			rawIP = req.IPAddress
		}
		role, err := h.store.AccountRole(r.Context(), id)
		if errors.Is(err, domain.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to get account role")
			return
		}
		validIP, err := validateIP(rawIP, role)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if validIP != "" {
			proxyIP, err := h.store.ProxyIPByAddress(r.Context(), validIP)
			if err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					writeError(w, http.StatusBadRequest, "IP address is not registered in proxy pool")
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to check proxy IP")
				return
			}
			accs, err := h.store.Accounts(r.Context(), []uuid.UUID{id})
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to check account broker")
				return
			}
			if len(accs) > 0 && accs[0].Broker != "" {
				if !proxyIP.MatchesBroker(accs[0].Broker) {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("proxy IP %s is whitelisted for %s, not %s", validIP, proxyIP.WhitelistedBrokers, accs[0].Broker))
					return
				}
			}
		}
		setErr := h.store.SetAccountIPAddress(r.Context(), id, validIP)
		if errors.Is(setErr, domain.ErrIPAlreadyAssigned) {
			writeError(w, http.StatusConflict, "IP address "+validIP+" is already assigned to another account")
			return
		}
		if writePatchStoreError(w, setErr) {
			return
		}
		resp["ip"] = validIP
		updated = true
	}
	if req.ApiKey != nil {
		trimmedKey := strings.TrimSpace(*req.ApiKey)
		if writePatchStoreError(w, h.store.SetAccountAPIKey(r.Context(), id, trimmedKey)) {
			return
		}
		resp["apiKey"] = trimmedKey
		updated = true
	}
	if req.ApiSecret != nil {
		trimmedSec := strings.TrimSpace(*req.ApiSecret)
		if writePatchStoreError(w, h.store.SetAccountAPISecret(r.Context(), id, trimmedSec)) {
			return
		}
		resp["apiSecret"] = trimmedSec
		updated = true
	}
	if req.Password != nil || req.TotpSecret != nil {
		var encPass, encTotp string
		if req.Password != nil && strings.TrimSpace(*req.Password) != "" {
			enc, err := crypto.Encrypt(strings.TrimSpace(*req.Password))
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to encrypt password")
				return
			}
			encPass = enc
		}
		if req.TotpSecret != nil && strings.TrimSpace(*req.TotpSecret) != "" {
			enc, err := crypto.Encrypt(strings.TrimSpace(*req.TotpSecret))
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to encrypt totp secret")
				return
			}
			encTotp = enc
		}
		if writePatchStoreError(w, h.store.SetAccountEncryptedCredentials(r.Context(), id, encPass, encTotp)) {
			return
		}
		resp["credentials"] = "updated"
		updated = true
	}
	if req.AccessToken != nil {
		var expiresAt *time.Time
		authStatus := "authenticated"
		tokenStr := strings.TrimSpace(*req.AccessToken)
		accs, err := h.store.Accounts(r.Context(), []uuid.UUID{id})
		isDhan := err == nil && len(accs) > 0 && strings.ToLower(accs[0].Broker) == "dhan"
		if isDhan && tokenStr != "" {
			claims, err := dhan.ParseDhanJWT(tokenStr)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid Dhan access token: "+err.Error())
				return
			}
			if claims.DhanClientID != accs[0].BrokerAccountID {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("access token belongs to Dhan client ID %s, but account is configured for %s", claims.DhanClientID, accs[0].BrokerAccountID))
				return
			}
			if !claims.ExpiresAt.IsZero() && claims.ExpiresAt.Before(time.Now()) {
				writeError(w, http.StatusBadRequest, "access token is already expired")
				return
			}
			if !claims.ExpiresAt.IsZero() {
				expiresAt = &claims.ExpiresAt
			}
			authStatus = "pending"
		} else if isDhan {
			exp := domain.NowIST().Add(24 * time.Hour)
			expiresAt = &exp
			authStatus = "pending"
		}
		if writePatchStoreError(w, h.store.SetAccountAccessToken(r.Context(), id, tokenStr, expiresAt, authStatus, "")) {
			return
		}
		resp["accessToken"] = "updated"
		if authStatus == "pending" {
			resp["status"] = "pending"
		}
		updated = true
	}

	deactivatedOrDisabled := (req.Active != nil && !*req.Active) || (req.Enabled != nil && !*req.Enabled)
	if req.IP != nil || req.IPAddress != nil || req.ApiKey != nil || req.ApiSecret != nil || req.Password != nil || req.TotpSecret != nil || req.AccessToken != nil {
		if h.brokerEvicter != nil {
			h.brokerEvicter.Evict(id)
		}
		if !deactivatedOrDisabled {
			if role, err := h.store.AccountRole(r.Context(), id); err == nil && role == "follower" {
				needsFollowerRegister = true
			}
		}
		if h.syncer != nil {
			go func() {
				_ = h.syncer.SyncAccountPortfolio(context.Background(), id)
			}()
		}
	}

	if needsFollowerRegister && !deactivatedOrDisabled {
		h.registerFollower(r.Context(), id)
	}

	if !updated {
		writeError(w, http.StatusBadRequest, "\"name\", \"enabled\", \"active\", \"cloneFactor\", \"maxQtyPerOrder\", \"status\", \"ip\", \"apiKey\", \"apiSecret\", \"accessToken\", \"password\", or \"totpSecret\" is required")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// applyFollowLinkTerms handles the cloneFactor/maxQtyPerOrder half of
// PATCH /accounts/{id} — the Accounts page's edit form. It fetches the
// account's current follow-link fields first so a partial body (just
// one of the two) doesn't clobber the other.
func (h *handlers) applyFollowLinkTerms(w http.ResponseWriter, r *http.Request, id uuid.UUID, req patchAccountRequest) (map[string]any, bool) {
	accounts, err := h.store.Accounts(r.Context(), []uuid.UUID{id})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update account")
		return nil, false
	}
	if len(accounts) == 0 {
		writeError(w, http.StatusNotFound, "account not found")
		return nil, false
	}
	current := accounts[0]
	if current.Role == "master" {
		writeError(w, http.StatusBadRequest, "cloneFactor/maxQtyPerOrder only apply to follower accounts")
		return nil, false
	}

	cloneFactor := current.CloneFactor
	cfInput := req.CloneFactor
	if cfInput == nil {
		cfInput = req.CapitalRatio
	}
	if cfInput != nil {
		parsed, hasVal, err := parseFlexibleDecimal(cfInput)
		if err != nil || (hasVal && parsed.Sign() <= 0) {
			writeError(w, http.StatusBadRequest, "invalid cloneFactor")
			return nil, false
		}
		if hasVal {
			cloneFactor = &parsed
		}
	}
	if cloneFactor == nil {
		writeError(w, http.StatusBadRequest, "account has no cloneFactor to update")
		return nil, false
	}
	maxQtyPerOrder := current.MaxQtyPerOrder
	var parsedMaxQty *int
	if req.MaxQtyPerOrder != nil {
		pQty, err := parseFlexibleInt(req.MaxQtyPerOrder)
		if err != nil || (pQty != nil && *pQty < 0) {
			writeError(w, http.StatusBadRequest, "invalid maxQtyPerOrder")
			return nil, false
		}
		maxQtyPerOrder = pQty
		parsedMaxQty = pQty
	}

	if writePatchStoreError(w, h.store.UpdateFollowLinkTerms(r.Context(), id, *cloneFactor, maxQtyPerOrder)) {
		return nil, false
	}

	resp := map[string]any{}
	if cfInput != nil && cloneFactor != nil {
		resp["cloneFactor"] = cloneFactor.String()
	}
	if req.MaxQtyPerOrder != nil {
		resp["maxQtyPerOrder"] = parsedMaxQty
	}
	return resp, true
}

// deleteAccount removes an account, for the Accounts page's "Delete"
// action. 409 if the account is still referenced (attached to a group,
// or has fill/order history) — the Accounts page surfaces this as
// "remove from group first" and offers deleteAccountGroup.
func (h *handlers) deleteAccount(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid account id")
		return
	}

	switch err := h.store.DeleteAccount(r.Context(), id); {
	case errors.Is(err, domain.ErrConflict):
		writeError(w, http.StatusConflict, "account is still referenced by a group or order history; remove it from its group first")
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "account not found")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to delete account")
	default:
		if h.brokerEvicter != nil {
			h.brokerEvicter.Evict(id)
		}
		if h.tickerMgr != nil {
			_ = h.tickerMgr.StopMaster(id)
		}
		if h.followerRegistrar != nil {
			h.followerRegistrar.UnregisterFollower(id)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// deleteAccountGroup detaches a follower from its group without
// deleting the account — the Accounts page's and group-management
// page's "Remove from group" action.
func (h *handlers) deleteAccountGroup(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid account id")
		return
	}

	switch err := h.store.DeleteFollowLink(r.Context(), id); {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "account is not attached to a group")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to remove account from group")
	default:
		if h.followerRegistrar != nil {
			h.followerRegistrar.UnregisterFollower(id)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

type switchAccountRoleRequest struct {
	TargetRole string  `json:"targetRole"`
	Role       string  `json:"role"`
	ReleaseIP  bool    `json:"releaseIp"`
	IP         *string `json:"ip"`
}

func (h *handlers) switchAccountRole(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid account id")
		return
	}

	var req switchAccountRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "malformed JSON body")
		return
	}

	targetRole := strings.TrimSpace(req.TargetRole)
	if targetRole == "" {
		targetRole = strings.TrimSpace(req.Role)
	}
	if targetRole != "master" && targetRole != "follower" {
		writeError(w, http.StatusBadRequest, "role must be 'master' or 'follower'")
		return
	}

	accs, err := h.store.Accounts(r.Context(), []uuid.UUID{id})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to check account")
		return
	}
	if len(accs) == 0 {
		writeError(w, http.StatusNotFound, "account not found")
		return
	}
	currentAcc := accs[0]

	var ipToSet string
	if targetRole == "follower" {
		var candidateIP *string
		if req.IP != nil && strings.TrimSpace(*req.IP) != "" {
			candidateIP = req.IP
		} else if currentAcc.IPAddress != "" {
			candidateIP = &currentAcc.IPAddress
		}

		validIP, err := validateIP(candidateIP, "follower")
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		proxyIP, err := h.store.ProxyIPByAddress(r.Context(), validIP)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				writeError(w, http.StatusBadRequest, "IP address is not registered in proxy pool")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to check proxy IP")
			return
		}
		if !proxyIP.MatchesBroker(currentAcc.Broker) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("proxy IP %s is whitelisted for %s, not %s", validIP, proxyIP.WhitelistedBrokers, currentAcc.Broker))
			return
		}
		ipToSet = validIP
	}

	result, err := h.store.SwitchAccountRole(r.Context(), domain.SwitchAccountRoleParams{
		AccountID:  id,
		TargetRole: targetRole,
		ReleaseIP:  req.ReleaseIP,
		IPAddress:  ipToSet,
	})
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		if errors.Is(err, domain.ErrConflict) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to switch account role")
		return
	}

	if targetRole == "master" {
		if h.followerRegistrar != nil {
			h.followerRegistrar.UnregisterFollower(id)
		}
		if result.Active && result.AuthStatus == "authenticated" && h.tickerMgr != nil {
			_ = h.tickerMgr.StartMaster(r.Context(), id)
		}
		if req.ReleaseIP && h.brokerEvicter != nil {
			h.brokerEvicter.Evict(id)
		}
	} else {
		if h.tickerMgr != nil {
			_ = h.tickerMgr.StopMaster(id)
		}
		if result.HadIP != result.NewIP && h.brokerEvicter != nil {
			h.brokerEvicter.Evict(id)
		}
		if result.Active {
			h.registerFollower(r.Context(), id)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"role":   targetRole,
	})
}

// registerFollower ensures a follower worker is registered using a bounded context
// detached from HTTP client cancellation, logging any transient failure rather than
// discarding it or failing a committed DB mutation.
func (h *handlers) registerFollower(parent context.Context, followerID uuid.UUID) {
	if h.followerRegistrar == nil {
		return
	}
	regCtx, cancel := context.WithTimeout(domain.WithSkipBrokerSync(context.WithoutCancel(parent)), 15*time.Second)
	defer cancel()
	if err := h.followerRegistrar.RegisterFollower(regCtx, followerID); err != nil {
		if h.logger != nil {
			h.logger.Warn("follower worker registration failed", "follower_id", followerID, "error", err)
		}
	}
}
