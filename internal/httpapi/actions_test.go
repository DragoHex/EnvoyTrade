package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"envoytrade/internal/domain"
	"envoytrade/internal/httpapi"

	"github.com/google/uuid"
)

func TestPostAction_Rebalance_CallsEngineWithLatestMasterFill(t *testing.T) {
	master := uuid.New()
	follower := uuid.New()
	fill := domain.MasterFill{ID: 42, MasterID: master, BrokerOrderID: "1"}
	store := &stubStore{resolveMasterID: master, latestFill: fill}
	engine := &stubActionEngine{}
	r := httpapi.NewRouter(store, engine)

	body, _ := json.Marshal(map[string]string{"type": "rebalance"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+follower.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if len(engine.calls) != 1 || engine.calls[0].ID != fill.ID {
		t.Fatalf("engine calls = %+v, want one call with fill %+v", engine.calls, fill)
	}

	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["type"] != "rebalance" || got["status"] != "accepted" {
		t.Errorf("body = %+v, want {type:rebalance status:accepted}", got)
	}
}

func TestPostAction_SyncPositions_Returns202(t *testing.T) {
	accID := uuid.New()
	store := &stubStore{}
	engine := &stubActionEngine{}
	r := httpapi.NewRouter(store, engine)

	body, _ := json.Marshal(map[string]string{"type": "sync_positions"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+accID.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}

	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["type"] != "sync_positions" || got["status"] != "accepted" {
		t.Errorf("body = %+v, want {type:sync_positions status:accepted}", got)
	}
}

func TestPostAction_Rebalance_FromMasterRowRebalancesGroup(t *testing.T) {
	master := uuid.New()
	fill := domain.MasterFill{ID: 42, MasterID: master, BrokerOrderID: "1"}
	store := &stubStore{resolveMasterID: master, latestFill: fill}
	engine := &stubActionEngine{}
	r := httpapi.NewRouter(store, engine)

	body, _ := json.Marshal(map[string]string{"type": "rebalance"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+master.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if len(engine.calls) != 1 || engine.calls[0].ID != fill.ID {
		t.Fatalf("engine calls = %+v, want one call with fill %+v", engine.calls, fill)
	}
}

func TestPostAction_Rebalance_NoFollowLinkReturns404(t *testing.T) {
	store := &stubStore{resolveMasterIDErr: domain.ErrNotFound}
	r := httpapi.NewRouter(store, &stubActionEngine{})

	body, _ := json.Marshal(map[string]string{"type": "rebalance"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+uuid.New().String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", w.Code, w.Body.String())
	}
}

func TestPostAction_Rebalance_NoMasterFillYetReturns404(t *testing.T) {
	store := &stubStore{resolveMasterID: uuid.New(), latestFillErr: domain.ErrNotFound}
	r := httpapi.NewRouter(store, &stubActionEngine{})

	body, _ := json.Marshal(map[string]string{"type": "rebalance"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+uuid.New().String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", w.Code, w.Body.String())
	}
}

func TestPostAction_SquareOff_Returns501(t *testing.T) {
	store := &stubStore{}
	r := httpapi.NewRouter(store, &stubActionEngine{})

	body, _ := json.Marshal(map[string]string{"type": "square_off"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+uuid.New().String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body=%s", w.Code, w.Body.String())
	}
}

func TestPostAction_ExitOpenOrders_Returns501(t *testing.T) {
	store := &stubStore{}
	r := httpapi.NewRouter(store, &stubActionEngine{})

	body, _ := json.Marshal(map[string]string{"type": "exit_open_orders"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+uuid.New().String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body=%s", w.Code, w.Body.String())
	}
}

func TestPostAction_UnknownType_Returns400(t *testing.T) {
	store := &stubStore{}
	r := httpapi.NewRouter(store, &stubActionEngine{})

	body, _ := json.Marshal(map[string]string{"type": "cancel_everything"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+uuid.New().String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestPostAction_InvalidUUID_Returns400(t *testing.T) {
	store := &stubStore{}
	r := httpapi.NewRouter(store, &stubActionEngine{})

	body, _ := json.Marshal(map[string]string{"type": "rebalance"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/not-a-uuid/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

type mockSyncer struct {
	calledWith uuid.UUID
	err        error
}

func (m *mockSyncer) SyncAccountPortfolio(_ context.Context, id uuid.UUID) error {
	m.calledWith = id
	return m.err
}

func TestPostAction_SyncPositions_CallsSyncer(t *testing.T) {
	accID := uuid.New()
	store := &stubStore{}
	syncer := &mockSyncer{}
	r := httpapi.NewRouter(store, &stubActionEngine{}, httpapi.WithPortfolioSyncer(syncer))

	body, _ := json.Marshal(map[string]string{"type": "sync_positions"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+accID.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if syncer.calledWith != accID {
		t.Errorf("syncer.calledWith = %v, want %v", syncer.calledWith, accID)
	}
}

func TestPostAction_SyncPositions_SyncerError_Returns500(t *testing.T) {
	accID := uuid.New()
	store := &stubStore{}
	syncer := &mockSyncer{err: errors.New("auth failed")}
	r := httpapi.NewRouter(store, &stubActionEngine{}, httpapi.WithPortfolioSyncer(syncer))

	body, _ := json.Marshal(map[string]string{"type": "sync_positions"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+accID.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}
}

type mockSyncNowSyncer struct {
	debouncedID uuid.UUID
	syncNowID   uuid.UUID
	err         error
}

func (m *mockSyncNowSyncer) SyncAccountPortfolio(_ context.Context, id uuid.UUID) error {
	m.debouncedID = id
	return m.err
}

func (m *mockSyncNowSyncer) SyncNow(_ context.Context, id uuid.UUID) error {
	m.syncNowID = id
	return m.err
}

func TestPostAction_SyncPositions_FollowerCallsSyncNowAndRegistersWorker(t *testing.T) {
	followerID := uuid.New()
	store := &stubStore{
		accountRoles: map[uuid.UUID]string{followerID: "follower"},
	}
	syncer := &mockSyncNowSyncer{}
	registrar := &stubFollowerRegistrar{}
	r := httpapi.NewRouter(
		store,
		&stubActionEngine{},
		httpapi.WithPortfolioSyncer(syncer),
		httpapi.WithFollowerRegistrar(registrar),
	)

	body, _ := json.Marshal(map[string]string{"type": "sync_positions"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+followerID.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if len(registrar.registered) != 1 || registrar.registered[0] != followerID {
		t.Fatalf("registered = %v, want [%v]", registrar.registered, followerID)
	}
	if syncer.syncNowID != followerID {
		t.Errorf("SyncNow called with %v, want %v", syncer.syncNowID, followerID)
	}
	if syncer.debouncedID != uuid.Nil {
		t.Errorf("debounced SyncAccountPortfolio should not be called when SyncNow is available (called with %v)", syncer.debouncedID)
	}
}

func TestPostAction_SyncPositions_SyncNowError_Returns500(t *testing.T) {
	followerID := uuid.New()
	store := &stubStore{
		accountRoles: map[uuid.UUID]string{followerID: "follower"},
	}
	syncer := &mockSyncNowSyncer{err: errors.New("kite auth expired")}
	registrar := &stubFollowerRegistrar{}
	r := httpapi.NewRouter(
		store,
		&stubActionEngine{},
		httpapi.WithPortfolioSyncer(syncer),
		httpapi.WithFollowerRegistrar(registrar),
	)

	body, _ := json.Marshal(map[string]string{"type": "sync_positions"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+followerID.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}
	if syncer.syncNowID != followerID {
		t.Errorf("SyncNow called with %v, want %v", syncer.syncNowID, followerID)
	}
}

func TestPostAction_SyncPositions_MasterDoesNotRegisterFollower(t *testing.T) {
	masterID := uuid.New()
	store := &stubStore{
		accountRoles: map[uuid.UUID]string{masterID: "master"},
	}
	syncer := &mockSyncNowSyncer{}
	registrar := &stubFollowerRegistrar{}
	r := httpapi.NewRouter(
		store,
		&stubActionEngine{},
		httpapi.WithPortfolioSyncer(syncer),
		httpapi.WithFollowerRegistrar(registrar),
	)

	body, _ := json.Marshal(map[string]string{"type": "sync_positions"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+masterID.String()+"/actions", bytes.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if len(registrar.registered) != 0 {
		t.Errorf("registered = %v, want empty for master account", registrar.registered)
	}
	if syncer.syncNowID != masterID {
		t.Errorf("SyncNow called with %v, want %v", syncer.syncNowID, masterID)
	}
}
