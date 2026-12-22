//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"testing"
	"time"
)

func TestE2E_AdminDeleteUser(t *testing.T) {
	h := NewHarness(t)
	ctx := context.Background()

	// 1. Admin creates a secondary platform user via POST /api/v1/admin/users.
	suffix := time.Now().UnixNano()
	email := fmt.Sprintf("e2e-del-%d@envoytrade.com", suffix)
	username := fmt.Sprintf("e2edel%d", suffix)
	password := "TestPass123!"

	resp, body, err := h.EnvoyAPI(http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email":    email,
		"username": username,
		"name":     "E2E Delete Target",
		"password": password,
		"role":     "user",
	})
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create target user failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
	}
	var createRes struct {
		UserID string `json:"userId"`
	}
	if err := json.Unmarshal(body, &createRes); err != nil || createRes.UserID == "" {
		t.Fatalf("parse create user response: %v (body=%s)", err, string(body))
	}
	targetUserID := createRes.UserID

	// 2. Log in as the secondary user in an isolated cookie jar.
	jar, _ := cookiejar.New(nil)
	userClient := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	loginPayload, _ := json.Marshal(map[string]string{
		"email":    email,
		"password": password,
	})
	loginResp, err := userClient.Post(h.EnvoyURL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginPayload))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("secondary user login failed: status=%v err=%v", loginResp, err)
	}
	loginResp.Body.Close()

	// Verify secondary user cannot call admin delete endpoint (403 Forbidden).
	delReqAsUser, _ := http.NewRequest(http.MethodDelete, h.EnvoyURL+"/api/v1/admin/users/"+targetUserID, nil)
	delRespAsUser, err := userClient.Do(delReqAsUser)
	if err != nil {
		t.Fatalf("non-admin delete request failed: %v", err)
	}
	delRespAsUser.Body.Close()
	if delRespAsUser.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin delete status = %d, want 403", delRespAsUser.StatusCode)
	}

	// 3. Admin deletes the secondary user via DELETE /api/v1/admin/users/{id}.
	resp, body, err = h.EnvoyAPI(http.MethodDelete, "/api/v1/admin/users/"+targetUserID, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("admin delete user failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
	}

	// 4. Secondary user's session cookie must now be rejected (401 Unauthorized).
	meResp, err := userClient.Get(h.EnvoyURL + "/api/v1/auth/me")
	if err != nil {
		t.Fatalf("me request after deletion failed: %v", err)
	}
	_, _ = io.ReadAll(meResp.Body)
	meResp.Body.Close()
	if meResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted user /auth/me status = %d, want 401", meResp.StatusCode)
	}

	// 5. Verify user row is gone from DB.
	var userCount int
	if err := h.DB.QueryRow(ctx, "SELECT COUNT(*) FROM users WHERE id = $1", targetUserID).Scan(&userCount); err != nil {
		t.Fatalf("query users count: %v", err)
	}
	if userCount != 0 {
		t.Fatalf("users count for %s = %d, want 0", targetUserID, userCount)
	}

	// 6. Verify primary admin session and existing accounts remain healthy (no regression).
	resp, body, err = h.EnvoyAPI(http.MethodGet, "/api/v1/accounts", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("primary accounts check failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
	}
}
