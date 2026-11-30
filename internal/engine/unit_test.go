package engine_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/domain"
	"envoytrade/internal/engine"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type mockEngineStore struct {
	mu                         sync.Mutex
	masterActive               bool
	masterActiveErr            error
	followLinks                []domain.FollowLink
	followLinksErr             error
	lotSizes                   map[string]int
	instrumentLookupCalls      int
	lastLookupExchange         string
	lastLookupSymbol           string
	insertedOrders             []domain.FollowerOrder
	failedOrders               map[int64]string
	nextOrderID                int64
	setMasterFillDispatchState []domain.DispatchState
}

func newMockEngineStore() *mockEngineStore {
	return &mockEngineStore{
		masterActive: true,
		lotSizes:     make(map[string]int),
		failedOrders: make(map[int64]string),
	}
}

func (m *mockEngineStore) MasterActive(ctx context.Context, masterID uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.masterActive, m.masterActiveErr
}

func (m *mockEngineStore) EnabledFollowLinks(ctx context.Context, masterID uuid.UUID) ([]domain.FollowLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.followLinks, m.followLinksErr
}

func (m *mockEngineStore) InstrumentLotSize(ctx context.Context, exchange, tradingsymbol string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.instrumentLookupCalls++
	m.lastLookupExchange = exchange
	m.lastLookupSymbol = tradingsymbol

	key := exchange + ":" + tradingsymbol
	if size, ok := m.lotSizes[key]; ok {
		return size, nil
	}
	return 0, domain.ErrNotFound
}

func (m *mockEngineStore) InsertFollowerOrder(ctx context.Context, o domain.FollowerOrder) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextOrderID++
	o.ID = m.nextOrderID
	m.insertedOrders = append(m.insertedOrders, o)
	return o.ID, nil
}

func (m *mockEngineStore) InsertFollowerOrdersBatch(ctx context.Context, orders []domain.FollowerOrder) (map[string]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := make(map[string]int64, len(orders))
	for _, o := range orders {
		isDup := false
		for _, prev := range m.insertedOrders {
			if prev.IdempotencyTag == o.IdempotencyTag {
				isDup = true
				break
			}
		}
		if isDup {
			continue
		}
		m.nextOrderID++
		o.ID = m.nextOrderID
		m.insertedOrders = append(m.insertedOrders, o)
		res[o.IdempotencyTag] = o.ID
	}
	return res, nil
}

func (m *mockEngineStore) SetMasterFillDispatchState(ctx context.Context, id int64, state domain.DispatchState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setMasterFillDispatchState = append(m.setMasterFillDispatchState, state)
	return nil
}

func (m *mockEngineStore) UpdateFollowerOrderFailed(ctx context.Context, id int64, terminalStatus string, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failedOrders[id] = terminalStatus + ": " + errMsg
	return nil
}

type mockDispatcher struct {
	mu           sync.Mutex
	dispatched   []domain.Job
	refusedUsers map[uuid.UUID]bool
}

func newMockDispatcher() *mockDispatcher {
	return &mockDispatcher{
		refusedUsers: make(map[uuid.UUID]bool),
	}
}

func (d *mockDispatcher) Dispatch(followerID uuid.UUID, job domain.Job) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refusedUsers[followerID] {
		return false
	}
	d.dispatched = append(d.dispatched, job)
	return true
}

func TestEngine_OneToOneFastPath_DoesNotCallInstrumentLookup(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	followerID := uuid.New()

	// 1:1 follower link
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:      followerID,
			MasterID:        masterID,
			CloneFactor:    decimal.NewFromInt(1),
			MaxQtyPerOrder:  0,
			Enabled:         true,
		},
	}

	fill := domain.MasterFill{
		ID:              100,
		MasterID:        masterID,
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL26OCT11000CE",
		FilledQuantity:  2,
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	err := eng.HandleMasterFill(context.Background(), fill)
	if err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	// 1. Assert InstrumentLotSize was NEVER called (fast-path)
	if store.instrumentLookupCalls != 0 {
		t.Errorf("expected 0 instrument lookup calls for 1:1 follower, got %d", store.instrumentLookupCalls)
	}

	// 2. Assert follower order was inserted with exact master quantity and ReasonOK
	if len(store.insertedOrders) != 1 {
		t.Fatalf("expected 1 follower order inserted, got %d", len(store.insertedOrders))
	}
	fo := store.insertedOrders[0]
	if fo.IntendedQty != 2 {
		t.Errorf("expected IntendedQty = 2, got %d", fo.IntendedQty)
	}
	if fo.SizingReason != domain.ReasonOK {
		t.Errorf("expected SizingReason = ReasonOK, got %v", fo.SizingReason)
	}

	// 3. Assert job was dispatched to worker
	if len(disp.dispatched) != 1 {
		t.Fatalf("expected 1 job dispatched, got %d", len(disp.dispatched))
	}
	job := disp.dispatched[0]
	if job.Quantity != 2 {
		t.Errorf("expected job.Quantity = 2, got %d", job.Quantity)
	}
	if job.Tradingsymbol != "CRUDEOIL26OCT11000CE" {
		t.Errorf("expected job symbol = CRUDEOIL26OCT11000CE, got %s", job.Tradingsymbol)
	}
}

func TestEngine_OneToOneFastPath_WithMaxQtyCap(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	followerID := uuid.New()

	// 1:1 follower with cap of 50
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:     followerID,
			MasterID:       masterID,
			CloneFactor:   decimal.NewFromInt(1),
			MaxQtyPerOrder: 50,
			Enabled:        true,
		},
	}

	fill := domain.MasterFill{
		ID:              101,
		MasterID:        masterID,
		Exchange:        "NSE",
		Tradingsymbol:   "RELIANCE",
		FilledQuantity:  100, // exceeds cap of 50
		TransactionType: "BUY",
		Product:         "CNC",
		OrderType:       "MARKET",
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	err := eng.HandleMasterFill(context.Background(), fill)
	if err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	// Should not query instrument master
	if store.instrumentLookupCalls != 0 {
		t.Errorf("expected 0 instrument lookup calls, got %d", store.instrumentLookupCalls)
	}

	if len(store.insertedOrders) != 1 {
		t.Fatalf("expected 1 follower order inserted, got %d", len(store.insertedOrders))
	}
	fo := store.insertedOrders[0]
	if fo.IntendedQty != 50 {
		t.Errorf("expected capped IntendedQty = 50, got %d", fo.IntendedQty)
	}
	if fo.SizingReason != domain.ReasonCapped {
		t.Errorf("expected SizingReason = ReasonCapped, got %v", fo.SizingReason)
	}
}

func TestEngine_NonOneToOne_CallsInstrumentLookupAndSizes(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	followerID := uuid.New()

	// 0.5 ratio follower link (needs lot sizing)
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:     followerID,
			MasterID:       masterID,
			CloneFactor:   decimal.NewFromFloat(0.5),
			MaxQtyPerOrder: 0,
			Enabled:        true,
		},
	}
	// Seed instrument in mock store with lot size = 25
	store.lotSizes["NFO:NIFTY26OCT25000CE"] = 25

	fill := domain.MasterFill{
		ID:              102,
		MasterID:        masterID,
		Exchange:        "NFO",
		Tradingsymbol:   "NIFTY26OCT25000CE",
		FilledQuantity:  50, // 2 lots
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	err := eng.HandleMasterFill(context.Background(), fill)
	if err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	// Instrument lookup MUST be called for ratio != 1
	if store.instrumentLookupCalls != 1 {
		t.Errorf("expected 1 instrument lookup call for ratio 0.5, got %d", store.instrumentLookupCalls)
	}

	if len(store.insertedOrders) != 1 {
		t.Fatalf("expected 1 follower order, got %d", len(store.insertedOrders))
	}
	fo := store.insertedOrders[0]
	// 50 * 0.5 = 25 (1 lot of 25)
	if fo.IntendedQty != 25 {
		t.Errorf("expected IntendedQty = 25, got %d", fo.IntendedQty)
	}
	if fo.LotSize != 25 {
		t.Errorf("expected LotSize = 25, got %d", fo.LotSize)
	}
	if fo.SizingReason != domain.ReasonOK {
		t.Errorf("expected SizingReason = ReasonOK, got %v", fo.SizingReason)
	}
}

func TestEngine_LimitOrder_CarriesMasterLimitPrice(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	followerID := uuid.New()

	store.followLinks = []domain.FollowLink{
		{
			FollowerID:   followerID,
			MasterID:     masterID,
			CloneFactor: decimal.NewFromInt(1),
			Enabled:      true,
		},
	}

	fill := domain.MasterFill{
		ID:              201,
		MasterID:        masterID,
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL26OCT11000CE",
		FilledQuantity:  1,
		TransactionType: "SELL",
		Product:         "NRML",
		OrderType:       "LIMIT",
		Price:           decimal.NewFromFloat(26.5),
		AveragePrice:    decimal.NewFromFloat(27.5),
		TriggerPrice:    decimal.NewFromFloat(25.0),
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	if len(disp.dispatched) != 1 {
		t.Fatalf("expected 1 job dispatched, got %d", len(disp.dispatched))
	}
	job := disp.dispatched[0]
	if job.Price != 26.5 {
		t.Errorf("expected job.Price = 26.5, got %v", job.Price)
	}
	if job.TriggerPrice != 25.0 {
		t.Errorf("expected job.TriggerPrice = 25.0, got %v", job.TriggerPrice)
	}
}

func TestEngine_LimitOrder_ResolvesPriceFromAveragePriceWhenZero(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	followerID := uuid.New()

	store.followLinks = []domain.FollowLink{
		{
			FollowerID:   followerID,
			MasterID:     masterID,
			CloneFactor: decimal.NewFromInt(1),
			Enabled:      true,
		},
	}

	// Price is 0, but AveragePrice is 27.5
	fill := domain.MasterFill{
		ID:              202,
		MasterID:        masterID,
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL26OCT11000CE",
		FilledQuantity:  1,
		TransactionType: "SELL",
		Product:         "NRML",
		OrderType:       "LIMIT",
		Price:           decimal.Zero,
		AveragePrice:    decimal.NewFromFloat(27.5),
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	if len(disp.dispatched) != 1 {
		t.Fatalf("expected 1 job dispatched, got %d", len(disp.dispatched))
	}
	job := disp.dispatched[0]
	if job.Price != 27.5 {
		t.Errorf("expected job.Price = 27.5 (fell back to AveragePrice), got %v", job.Price)
	}
}

func TestEngine_LimitOrder_ResolvesPriceFromRawPayloadWhenZero(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	followerID := uuid.New()

	store.followLinks = []domain.FollowLink{
		{
			FollowerID:   followerID,
			MasterID:     masterID,
			CloneFactor: decimal.NewFromInt(1),
			Enabled:      true,
		},
	}

	// fill.Price is 0, AveragePrice is 0, but RawPayload has price: 26.5
	fill := domain.MasterFill{
		ID:              203,
		MasterID:        masterID,
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL26OCT11000CE",
		FilledQuantity:  1,
		TransactionType: "SELL",
		Product:         "NRML",
		OrderType:       "LIMIT",
		Price:           decimal.Zero,
		AveragePrice:    decimal.Zero,
		RawPayload:      []byte(`{"price":26.5,"trigger_price":24.5}`),
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	if len(disp.dispatched) != 1 {
		t.Fatalf("expected 1 job dispatched, got %d", len(disp.dispatched))
	}
	job := disp.dispatched[0]
	if job.Price != 26.5 {
		t.Errorf("expected job.Price = 26.5 from RawPayload, got %v", job.Price)
	}
	if job.TriggerPrice != 24.5 {
		t.Errorf("expected job.TriggerPrice = 24.5 from RawPayload, got %v", job.TriggerPrice)
	}
}

func TestHandleMasterFill_BatchDispatchAllFollowers(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	f1 := uuid.New()
	f2 := uuid.New()
	f3 := uuid.New()

	store.lotSizes["NSE:RELIANCE"] = 1
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:     f1,
			MasterID:       masterID,
			CloneFactor:    decimal.NewFromInt(1),
			MaxQtyPerOrder: 0,
			Enabled:        true,
		},
		{
			FollowerID:     f2,
			MasterID:       masterID,
			CloneFactor:    decimal.NewFromFloat(2.0),
			MaxQtyPerOrder: 0,
			Enabled:        true,
		},
		{
			FollowerID:     f3,
			MasterID:       masterID,
			CloneFactor:    decimal.NewFromFloat(0.5),
			MaxQtyPerOrder: 40,
			Enabled:        true,
		},
	}

	fill := domain.MasterFill{
		ID:              501,
		MasterID:        masterID,
		Exchange:        "NSE",
		Tradingsymbol:   "RELIANCE",
		FilledQuantity:  100,
		TransactionType: "BUY",
		Product:         "CNC",
		OrderType:       "LIMIT",
		Price:           decimal.NewFromInt(2500),
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	if len(disp.dispatched) != 3 {
		t.Fatalf("expected 3 jobs dispatched, got %d", len(disp.dispatched))
	}

	jobMap := make(map[uuid.UUID]domain.Job)
	for _, j := range disp.dispatched {
		jobMap[j.FollowerID] = j
	}

	if jobMap[f1].Quantity != 100 {
		t.Errorf("f1 qty = %d, want 100", jobMap[f1].Quantity)
	}
	if jobMap[f2].Quantity != 200 {
		t.Errorf("f2 qty = %d, want 200", jobMap[f2].Quantity)
	}
	if jobMap[f3].Quantity != 40 {
		t.Errorf("f3 qty = %d, want 40 (capped from 50)", jobMap[f3].Quantity)
	}
}

func TestEngine_LotSizeCacheHitAndClear(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	masterID := uuid.New()
	f1 := uuid.New()
	store.lotSizes["NFO:NIFTY26OCTFUT"] = 75
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:     f1,
			MasterID:       masterID,
			CloneFactor:    decimal.NewFromFloat(2.0),
			MaxQtyPerOrder: 0,
			Enabled:        true,
		},
	}

	fill1 := domain.MasterFill{
		ID:              601,
		MasterID:        masterID,
		Exchange:        "NFO",
		Tradingsymbol:   "NIFTY26OCTFUT",
		FilledQuantity:  75,
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	// First fill: should query store.InstrumentLotSize once
	if err := eng.HandleMasterFill(context.Background(), fill1); err != nil {
		t.Fatalf("fill1 failed: %v", err)
	}
	if store.instrumentLookupCalls != 1 {
		t.Fatalf("expected 1 instrument lookup call, got %d", store.instrumentLookupCalls)
	}

	// Second fill with same symbol: should hit cache, instrumentLookupCalls remains 1!
	fill2 := fill1
	fill2.ID = 602
	if err := eng.HandleMasterFill(context.Background(), fill2); err != nil {
		t.Fatalf("fill2 failed: %v", err)
	}
	if store.instrumentLookupCalls != 1 {
		t.Errorf("expected instrumentLookupCalls to remain 1 (cache hit), got %d", store.instrumentLookupCalls)
	}

	// Clear cache: next fill should query store again (instrumentLookupCalls becomes 2)
	eng.ClearLotSizeCache()
	fill3 := fill1
	fill3.ID = 603
	if err := eng.HandleMasterFill(context.Background(), fill3); err != nil {
		t.Fatalf("fill3 failed: %v", err)
	}
	if store.instrumentLookupCalls != 2 {
		t.Errorf("expected instrumentLookupCalls to be 2 after cache clear, got %d", store.instrumentLookupCalls)
	}
}

func TestEngine_KillSwitch(t *testing.T) {
	store := newMockEngineStore()
	masterID := uuid.New()
	followerID := uuid.New()
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:     followerID,
			MasterID:       masterID,
			CloneFactor:    decimal.NewFromInt(1),
			MaxQtyPerOrder: 0,
			Enabled:        true,
		},
	}
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	// Initially not engaged
	if eng.IsKillSwitchEngaged() {
		t.Fatal("expected kill switch to be initially disengaged")
	}
	st := eng.KillSwitchStatus()
	if st.Engaged {
		t.Fatal("expected kill switch status to be false")
	}

	// Engage kill switch
	eng.SetKillSwitch(true, "Emergency circuit breaker triggered", "admin@envoytrade.com")
	if !eng.IsKillSwitchEngaged() {
		t.Fatal("expected kill switch to be engaged")
	}
	st = eng.KillSwitchStatus()
	if !st.Engaged || st.Reason != "Emergency circuit breaker triggered" || st.EngagedBy != "admin@envoytrade.com" {
		t.Fatalf("unexpected kill switch status: %+v", st)
	}

	fill1 := domain.MasterFill{
		ID:              101,
		MasterID:        masterID,
		BrokerOrderID:   "BO-KILL-1",
		Tradingsymbol:   "RELIANCE",
		Exchange:        "NSE",
		TransactionType: "BUY",
		FilledQuantity:  10,
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	// Should drop fan-out without dispatching to followers
	if err := eng.HandleMasterFill(context.Background(), fill1); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}
	if len(disp.dispatched) != 0 {
		t.Fatalf("expected 0 dispatched jobs when kill switch engaged, got %d", len(disp.dispatched))
	}
	if len(store.setMasterFillDispatchState) != 1 || store.setMasterFillDispatchState[0] != domain.DispatchDispatched {
		t.Fatalf("expected master fill 101 to be marked dispatched, got %+v", store.setMasterFillDispatchState)
	}

	// Disengage kill switch
	eng.SetKillSwitch(false, "", "admin@envoytrade.com")
	if eng.IsKillSwitchEngaged() {
		t.Fatal("expected kill switch to be disengaged")
	}

	fill2 := domain.MasterFill{
		ID:              102,
		MasterID:        masterID,
		BrokerOrderID:   "BO-KILL-2",
		Tradingsymbol:   "RELIANCE",
		Exchange:        "NSE",
		TransactionType: "BUY",
		FilledQuantity:  10,
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}
	if err := eng.HandleMasterFill(context.Background(), fill2); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}
	if len(disp.dispatched) != 1 {
		t.Fatalf("expected 1 dispatched job after kill switch disengaged, got %d", len(disp.dispatched))
	}
}

type fakeExecutionRecorder struct {
	mu     sync.Mutex
	events []domain.ExecutionEvent
}

func (f *fakeExecutionRecorder) Record(event domain.ExecutionEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func TestHandleMasterFill_RecordsExecutionEvent(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	rec := &fakeExecutionRecorder{}
	eng.ExecutionRecorder = rec

	masterID := uuid.New()
	follower1 := uuid.New()
	follower2 := uuid.New()

	store.followLinks = []domain.FollowLink{
		{
			MasterID:    masterID,
			FollowerID:  follower1,
			CloneFactor: decimal.NewFromInt(1),
			Enabled:     true,
		},
		{
			MasterID:    masterID,
			FollowerID:  follower2,
			CloneFactor: decimal.NewFromFloat(0.1), // 10 qty * 0.1 = 1, but lot size is 50 -> 0 qty (skipped)
			Enabled:     true,
		},
	}
	store.lotSizes["NSE:NIFTY"] = 50

	fill := domain.MasterFill{
		ID:              999,
		MasterID:        masterID,
		BrokerOrderID:   "BO-999",
		Tradingsymbol:   "NIFTY",
		Exchange:        "NSE",
		TransactionType: "BUY",
		OrderType:       "MARKET",
		Price:           decimal.NewFromInt(0),
		AveragePrice:    decimal.NewFromFloat(22500.50),
		FilledQuantity:  10,
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.events) != 1 {
		t.Fatalf("expected 1 recorded event, got %d", len(rec.events))
	}

	ev := rec.events[0]
	if ev.Tradingsymbol != "NIFTY" || ev.Exchange != "NSE" || ev.TransactionType != "BUY" {
		t.Errorf("unexpected event symbol/exchange: %+v", ev)
	}
	if ev.MasterQty != 10 {
		t.Errorf("expected masterQty 10, got %d", ev.MasterQty)
	}
	if ev.Price != 22500.50 {
		t.Errorf("expected price 22500.50, got %f", ev.Price)
	}
	if ev.FollowersCount != 1 {
		t.Errorf("expected followersCount 1, got %d", ev.FollowersCount)
	}
	if ev.SkippedCount != 1 {
		t.Errorf("expected skippedCount 1, got %d", ev.SkippedCount)
	}
	if ev.LatencyMs < 0 {
		t.Errorf("expected latencyMs >= 0, got %d", ev.LatencyMs)
	}
}

func TestHandleMasterFill_SkipsFollowerInPendingOrErrorStatus(t *testing.T) {
	masterID := uuid.New()
	followerErrorID := uuid.New()
	followerPendingID := uuid.New()

	store := newMockEngineStore()
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:     followerErrorID,
			MasterID:       masterID,
			CloneFactor:    decimal.NewFromInt(1),
			Enabled:        true,
			Status:         "error",
			AuthStatus:     "error",
		},
		{
			FollowerID:     followerPendingID,
			MasterID:       masterID,
			CloneFactor:    decimal.NewFromInt(1),
			Enabled:        true,
			Status:         "pending",
			AuthStatus:     "pending",
		},
	}

	dispatcher := &mockDispatcher{}
	eng := engine.New(store, dispatcher)

	fill := domain.MasterFill{
		ID:              123,
		MasterID:        masterID,
		BrokerOrderID:   "BO123",
		Tradingsymbol:   "RELIANCE",
		Exchange:        "NSE",
		TransactionType: "BUY",
		OrderType:       "MARKET",
		Price:           decimal.NewFromInt(2500),
		FilledQuantity:  50,
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill failed: %v", err)
	}

	// Neither follower should be dispatched
	if len(dispatcher.dispatched) != 0 {
		t.Fatalf("expected 0 dispatched jobs, got %d", len(dispatcher.dispatched))
	}

	// Verify both follower orders were inserted as skipped
	if len(store.insertedOrders) != 2 {
		t.Fatalf("expected 2 inserted follower orders, got %d", len(store.insertedOrders))
	}

	for _, o := range store.insertedOrders {
		if o.FollowerID == followerErrorID {
			if o.IntendedQty != 0 {
				t.Errorf("follower in error: intended qty = %d, want 0", o.IntendedQty)
			}
			if o.SizingReason != domain.ReasonFollowerInError {
				t.Errorf("follower in error: sizing reason = %v, want %v", o.SizingReason, domain.ReasonFollowerInError)
			}
		} else if o.FollowerID == followerPendingID {
			if o.IntendedQty != 0 {
				t.Errorf("follower in pending: intended qty = %d, want 0", o.IntendedQty)
			}
			if o.SizingReason != domain.ReasonFollowerPending {
				t.Errorf("follower in pending: sizing reason = %v, want %v", o.SizingReason, domain.ReasonFollowerPending)
			}
		}
	}
}

type mockLotSizeResolver struct {
	lot int
	err error
}

func (m *mockLotSizeResolver) ResolveLotSize(ctx context.Context, exchange, tradingsymbol string) (int, error) {
	return m.lot, m.err
}

func TestEngine_LotSizeResolverNotFound_IsolatesToReasonBadInstrumentAndDispatchesOneToOne(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	resolver := &mockLotSizeResolver{
		lot: 0,
		err: domain.ErrNotFound,
	}
	eng.SetLotSizeResolver(resolver)

	masterID := uuid.New()
	followerOneToOneID := uuid.New()
	followerScaledID := uuid.New()

	store.followLinks = []domain.FollowLink{
		{
			FollowerID:     followerOneToOneID,
			MasterID:       masterID,
			CloneFactor:   decimal.NewFromFloat(1.0),
			MaxQtyPerOrder: 0,
			Enabled:        true,
			Status:         "active",
			AuthStatus:     "authenticated",
		},
		{
			FollowerID:     followerScaledID,
			MasterID:       masterID,
			CloneFactor:   decimal.NewFromFloat(3.0),
			MaxQtyPerOrder: 0,
			Enabled:        true,
			Status:         "active",
			AuthStatus:     "authenticated",
		},
	}

	fill := domain.MasterFill{
		ID:              999,
		MasterID:        masterID,
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOILM17NOV267950PE",
		FilledQuantity:  10,
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	err := eng.HandleMasterFill(context.Background(), fill)
	if err != nil {
		t.Fatalf("HandleMasterFill should not fail when lot size is not found; expected graceful isolation, got: %v", err)
	}

	// 1:1 follower must be dispatched!
	if len(disp.dispatched) != 1 {
		t.Fatalf("expected 1 dispatched order (for 1:1 follower), got %d", len(disp.dispatched))
	}
	if disp.dispatched[0].Quantity != 10 {
		t.Errorf("expected dispatched qty = 10, got %d", disp.dispatched[0].Quantity)
	}

	// Both follower orders must be recorded in DB
	if len(store.insertedOrders) != 2 {
		t.Fatalf("expected 2 inserted follower orders in DB, got %d", len(store.insertedOrders))
	}

	for _, o := range store.insertedOrders {
		if o.FollowerID == followerOneToOneID {
			if o.IntendedQty != 10 || o.SizingReason != domain.ReasonOK {
				t.Errorf("1:1 follower: got qty=%d, reason=%v; want qty=10, reason=%v", o.IntendedQty, o.SizingReason, domain.ReasonOK)
			}
		} else if o.FollowerID == followerScaledID {
			if o.IntendedQty != 0 || o.SizingReason != domain.ReasonBadInstrument {
				t.Errorf("scaled follower: got qty=%d, reason=%v; want qty=0, reason=%v", o.IntendedQty, o.SizingReason, domain.ReasonBadInstrument)
			}
		}
	}

	// Master fill must be marked dispatched
	if len(store.setMasterFillDispatchState) != 1 || store.setMasterFillDispatchState[0] != domain.DispatchDispatched {
		t.Errorf("expected master fill to be marked dispatched, got %v", store.setMasterFillDispatchState)
	}
}

func TestEngine_LotSizeResolverTransientError_ReturnsError(t *testing.T) {
	store := newMockEngineStore()
	disp := newMockDispatcher()
	eng := engine.New(store, disp)

	resolver := &mockLotSizeResolver{
		lot: 0,
		err: context.DeadlineExceeded,
	}
	eng.SetLotSizeResolver(resolver)

	masterID := uuid.New()
	store.followLinks = []domain.FollowLink{
		{
			FollowerID:   uuid.New(),
			MasterID:     masterID,
			CloneFactor: decimal.NewFromFloat(2.0),
			Enabled:      true,
			Status:       "active",
			AuthStatus:   "authenticated",
		},
	}

	fill := domain.MasterFill{
		ID:              1000,
		MasterID:        masterID,
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL26NOV",
		FilledQuantity:  10,
		TransactionType: "BUY",
		Product:         "NRML",
		OrderType:       "MARKET",
		Status:          "COMPLETE",
		OrderTimestamp:  time.Now(),
	}

	err := eng.HandleMasterFill(context.Background(), fill)
	if err == nil {
		t.Fatalf("expected transient error to be returned, got nil")
	}
}

type mockTickSizeResolver struct {
	mu    sync.Mutex
	ticks map[string]decimal.Decimal
	err   error
	calls int
}

func (m *mockTickSizeResolver) ResolveTickSize(ctx context.Context, exchange, tradingsymbol string) (decimal.Decimal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.err != nil {
		return decimal.Zero, m.err
	}
	if t, ok := m.ticks[exchange+":"+tradingsymbol]; ok {
		return t, nil
	}
	return decimal.Zero, domain.ErrNotFound
}

type mockExecutionRecorder struct {
	events []domain.ExecutionEvent
}

func (m *mockExecutionRecorder) Record(ev domain.ExecutionEvent) {
	m.events = append(m.events, ev)
}

func TestEngine_LimitOrder_TickSnapping(t *testing.T) {
	setupEngine := func(resolver engine.TickSizeResolver, cloneFactor decimal.Decimal) (*engine.Engine, *mockDispatcher, *mockExecutionRecorder) {
		store := newMockEngineStore()
		store.lotSizes["BFO:SENSEX26N1282100PE"] = 20
		store.lotSizes["MCX:CRUDEOILM17NOV268050CE"] = 1
		disp := newMockDispatcher()
		rec := &mockExecutionRecorder{}
		eng := engine.New(store, disp)
		eng.ExecutionRecorder = rec
		if resolver != nil {
			eng.SetTickSizeResolver(resolver)
		}
		masterID := uuid.New()
		store.followLinks = []domain.FollowLink{
			{
				FollowerID:  uuid.New(),
				MasterID:    masterID,
				CloneFactor: cloneFactor,
				Enabled:     true,
				Status:      "active",
				AuthStatus:  "authenticated",
			},
		}
		return eng, disp, rec
	}

	t.Run("snaps Kotak AveragePrice fallback down to 0.05 tick with clone_factor=1 and records snapped telemetry", func(t *testing.T) {
		res := &mockTickSizeResolver{ticks: map[string]decimal.Decimal{"BFO:SENSEX26N1282100PE": decimal.NewFromFloat(0.05)}}
		eng, disp, rec := setupEngine(res, decimal.NewFromInt(1))

		fill := domain.MasterFill{
			ID:              17149,
			MasterID:        uuid.New(),
			Exchange:        "BFO",
			Tradingsymbol:   "SENSEX26N1282100PE",
			FilledQuantity:  100,
			TransactionType: "BUY",
			Product:         "NRML",
			OrderType:       "LIMIT",
			Price:           decimal.Zero,
			AveragePrice:    decimal.NewFromFloat(196.66),
			Status:          "COMPLETE",
			OrderTimestamp:  time.Now(),
		}
		if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
			t.Fatalf("HandleMasterFill: %v", err)
		}
		if len(disp.dispatched) != 1 || disp.dispatched[0].Price != 196.65 {
			t.Fatalf("dispatched price = %v, want 196.65", disp.dispatched)
		}
		if len(rec.events) != 1 || rec.events[0].Price != 196.65 {
			t.Fatalf("ExecutionEvent.Price = %v, want 196.65", rec.events)
		}
	})

	t.Run("snaps Kotak AveragePrice fallback up to 0.05 tick with scaled clone_factor=2", func(t *testing.T) {
		res := &mockTickSizeResolver{ticks: map[string]decimal.Decimal{"MCX:CRUDEOILM17NOV268050CE": decimal.NewFromFloat(0.05)}}
		eng, disp, _ := setupEngine(res, decimal.NewFromInt(2))

		fill := domain.MasterFill{
			ID:              17228,
			MasterID:        uuid.New(),
			Exchange:        "MCX",
			Tradingsymbol:   "CRUDEOILM17NOV268050CE",
			FilledQuantity:  7,
			TransactionType: "SELL",
			Product:         "NRML",
			OrderType:       "LIMIT",
			Price:           decimal.Zero,
			AveragePrice:    decimal.NewFromFloat(200.14),
			Status:          "COMPLETE",
			OrderTimestamp:  time.Now(),
		}
		if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
			t.Fatalf("HandleMasterFill: %v", err)
		}
		if len(disp.dispatched) != 1 || disp.dispatched[0].Price != 200.15 || disp.dispatched[0].Quantity != 14 {
			t.Fatalf("got job = %+v, want Price=200.15 Qty=14", disp.dispatched)
		}
	})

	t.Run("explicit master Price is never altered (zero regression for Kite/Dhan)", func(t *testing.T) {
		res := &mockTickSizeResolver{ticks: map[string]decimal.Decimal{"NSE:IDEA": decimal.NewFromFloat(0.05)}}
		eng, disp, _ := setupEngine(res, decimal.NewFromInt(1))

		fill := domain.MasterFill{
			ID:              2001,
			MasterID:        uuid.New(),
			Exchange:        "NSE",
			Tradingsymbol:   "IDEA",
			FilledQuantity:  10,
			TransactionType: "BUY",
			Product:         "CNC",
			OrderType:       "LIMIT",
			Price:           decimal.NewFromFloat(12.34),
			AveragePrice:    decimal.NewFromFloat(12.34),
			Status:          "COMPLETE",
			OrderTimestamp:  time.Now(),
		}
		if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
			t.Fatalf("HandleMasterFill: %v", err)
		}
		if len(disp.dispatched) != 1 || disp.dispatched[0].Price != 12.34 {
			t.Fatalf("dispatched price = %v, want 12.34 unchanged", disp.dispatched)
		}
		if res.calls != 0 {
			t.Errorf("expected 0 tick resolver calls when explicit Price is set, got %d", res.calls)
		}
	})

	t.Run("MARKET order leaves Price=0 untouched", func(t *testing.T) {
		res := &mockTickSizeResolver{ticks: map[string]decimal.Decimal{"BFO:SENSEX26N1282100PE": decimal.NewFromFloat(0.05)}}
		eng, disp, _ := setupEngine(res, decimal.NewFromInt(1))

		fill := domain.MasterFill{
			ID:              2002,
			MasterID:        uuid.New(),
			Exchange:        "BFO",
			Tradingsymbol:   "SENSEX26N1282100PE",
			FilledQuantity:  20,
			TransactionType: "BUY",
			Product:         "NRML",
			OrderType:       "MARKET",
			Price:           decimal.Zero,
			AveragePrice:    decimal.NewFromFloat(196.66),
			Status:          "COMPLETE",
			OrderTimestamp:  time.Now(),
		}
		if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
			t.Fatalf("HandleMasterFill: %v", err)
		}
		if len(disp.dispatched) != 1 || disp.dispatched[0].Price != 0 {
			t.Fatalf("MARKET order price = %v, want 0", disp.dispatched)
		}
	})

	t.Run("missing tick_size or resolver error gracefully falls back without dropping trade", func(t *testing.T) {
		res := &mockTickSizeResolver{err: context.DeadlineExceeded}
		eng, disp, _ := setupEngine(res, decimal.NewFromInt(1))

		fill := domain.MasterFill{
			ID:              2003,
			MasterID:        uuid.New(),
			Exchange:        "NSE",
			Tradingsymbol:   "RELIANCE",
			FilledQuantity:  10,
			TransactionType: "BUY",
			Product:         "CNC",
			OrderType:       "LIMIT",
			Price:           decimal.Zero,
			AveragePrice:    decimal.NewFromFloat(196.66),
			Status:          "COMPLETE",
			OrderTimestamp:  time.Now(),
		}
		if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
			t.Fatalf("HandleMasterFill: %v", err)
		}
		if len(disp.dispatched) != 1 || disp.dispatched[0].Price != 196.66 {
			t.Fatalf("fallback price = %v, want 196.66", disp.dispatched)
		}
	})
}

type workerCheckingDispatcher struct {
	mu           sync.Mutex
	workers      map[uuid.UUID]bool
	queueFull    map[uuid.UUID]bool
	dispatched   []domain.Job
}

func newWorkerCheckingDispatcher() *workerCheckingDispatcher {
	return &workerCheckingDispatcher{
		workers:   make(map[uuid.UUID]bool),
		queueFull: make(map[uuid.UUID]bool),
	}
}

func (d *workerCheckingDispatcher) HasWorker(followerID uuid.UUID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.workers[followerID]
}

func (d *workerCheckingDispatcher) Dispatch(followerID uuid.UUID, job domain.Job) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.workers[followerID] || d.queueFull[followerID] {
		return false
	}
	d.dispatched = append(d.dispatched, job)
	return true
}

type mockAsyncRegistrar struct {
	calls atomic.Int32
	fn    func(ctx context.Context, followerID uuid.UUID) error
}

func (m *mockAsyncRegistrar) RegisterFollower(ctx context.Context, followerID uuid.UUID) error {
	m.calls.Add(1)
	if m.fn != nil {
		return m.fn(ctx, followerID)
	}
	return nil
}

func TestHandleMasterFill_UnregisteredFollower_TriggersAsyncSelfHealWithoutBlocking(t *testing.T) {
	masterID := uuid.New()
	unregFollower := uuid.New()
	healthyFollower := uuid.New()

	store := newMockEngineStore()
	store.followLinks = []domain.FollowLink{
		{FollowerID: unregFollower, MasterID: masterID, CloneFactor: decimal.NewFromInt(1), Enabled: true, Status: "active", AuthStatus: "authenticated"},
		{FollowerID: healthyFollower, MasterID: masterID, CloneFactor: decimal.NewFromInt(1), Enabled: true, Status: "active", AuthStatus: "authenticated"},
	}

	disp := newWorkerCheckingDispatcher()
	disp.workers[healthyFollower] = true

	gate := make(chan struct{})
	regDone := make(chan struct{})
	registrar := &mockAsyncRegistrar{
		fn: func(ctx context.Context, followerID uuid.UUID) error {
			<-gate
			disp.mu.Lock()
			disp.workers[followerID] = true
			disp.mu.Unlock()
			close(regDone)
			return nil
		},
	}

	eng := engine.New(store, disp)
	eng.SetFollowerRegistrar(registrar)

	fill1 := domain.MasterFill{
		ID: 5001, MasterID: masterID, BrokerOrderID: "BO5001",
		Tradingsymbol: "NIFTY26D0125300CE", Exchange: "NFO",
		TransactionType: "BUY", OrderType: "MARKET", FilledQuantity: 65,
		Status: "COMPLETE", OrderTimestamp: time.Now(),
	}

	start := time.Now()
	if err := eng.HandleMasterFill(context.Background(), fill1); err != nil {
		t.Fatalf("HandleMasterFill: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("HandleMasterFill blocked on unregistered follower registration: %v", elapsed)
	}

	// Healthy follower must still have dispatched immediately
	disp.mu.Lock()
	dispatchedCount := len(disp.dispatched)
	disp.mu.Unlock()
	if dispatchedCount != 1 {
		t.Fatalf("dispatchedCount = %d, want 1", dispatchedCount)
	}

	// Unregistered follower order must clearly state worker not registered
	store.mu.Lock()
	var unregErr string
	for _, msg := range store.failedOrders {
		unregErr = msg
	}
	store.mu.Unlock()
	if !strings.Contains(unregErr, "worker not registered") {
		t.Fatalf("failedOrders = %q, want 'worker not registered'", unregErr)
	}

	// Unblock async registration and verify next fill dispatches to both followers
	close(gate)
	select {
	case <-regDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("async registration did not complete")
	}

	fill2 := fill1
	fill2.ID = 5002
	fill2.BrokerOrderID = "BO5002"
	if err := eng.HandleMasterFill(context.Background(), fill2); err != nil {
		t.Fatalf("HandleMasterFill fill2: %v", err)
	}
	disp.mu.Lock()
	dispatchedTotal := len(disp.dispatched)
	disp.mu.Unlock()
	if dispatchedTotal != 3 {
		t.Fatalf("expected 3 total dispatched jobs after self-heal, got %d", dispatchedTotal)
	}
}

func TestHandleMasterFill_RegisteredFollowerQueueFull_DoesNotTriggerSelfHeal(t *testing.T) {
	masterID := uuid.New()
	fullFollower := uuid.New()

	store := newMockEngineStore()
	store.followLinks = []domain.FollowLink{
		{FollowerID: fullFollower, MasterID: masterID, CloneFactor: decimal.NewFromInt(1), Enabled: true, Status: "active", AuthStatus: "authenticated"},
	}

	disp := newWorkerCheckingDispatcher()
	disp.workers[fullFollower] = true
	disp.queueFull[fullFollower] = true

	registrar := &mockAsyncRegistrar{}
	eng := engine.New(store, disp)
	eng.SetFollowerRegistrar(registrar)

	fill := domain.MasterFill{
		ID: 5003, MasterID: masterID, BrokerOrderID: "BO5003",
		Tradingsymbol: "RELIANCE", Exchange: "NSE",
		TransactionType: "BUY", OrderType: "MARKET", FilledQuantity: 10,
		Status: "COMPLETE", OrderTimestamp: time.Now(),
	}
	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill: %v", err)
	}

	time.Sleep(30 * time.Millisecond)
	if registrar.calls.Load() != 0 {
		t.Fatalf("expected 0 RegisterFollower calls when worker exists and channel is full, got %d", registrar.calls.Load())
	}
	store.mu.Lock()
	msg := store.failedOrders[1]
	store.mu.Unlock()
	if !strings.Contains(msg, "worker channel full") {
		t.Fatalf("failed order error = %q, want 'worker channel full'", msg)
	}
}

func TestHandleMasterFill_UnregisteredFollower_DeduplicatesAndRecoversPanic(t *testing.T) {
	masterID := uuid.New()
	unregFollower := uuid.New()

	store := newMockEngineStore()
	store.followLinks = []domain.FollowLink{
		{FollowerID: unregFollower, MasterID: masterID, CloneFactor: decimal.NewFromInt(1), Enabled: true, Status: "active", AuthStatus: "authenticated"},
	}

	disp := newWorkerCheckingDispatcher()
	gate := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	registrar := &mockAsyncRegistrar{
		fn: func(ctx context.Context, _ uuid.UUID) error {
			once.Do(func() { close(started) })
			<-gate
			panic("boom in async registrar")
		},
	}

	eng := engine.New(store, disp)
	eng.SetFollowerRegistrar(registrar)

	for i := 0; i < 5; i++ {
		fill := domain.MasterFill{
			ID: int64(5100 + i), MasterID: masterID, BrokerOrderID: "BO" + string(rune('A'+i)),
			Tradingsymbol: "RELIANCE", Exchange: "NSE",
			TransactionType: "BUY", OrderType: "MARKET", FilledQuantity: 10,
			Status: "COMPLETE", OrderTimestamp: time.Now(),
		}
		if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
			t.Fatalf("HandleMasterFill %d: %v", i, err)
		}
	}

	<-started
	time.Sleep(20 * time.Millisecond)
	if calls := registrar.calls.Load(); calls != 1 {
		close(gate)
		t.Fatalf("expected concurrent self-heals to deduplicate to 1 call, got %d", calls)
	}
	close(gate)
	time.Sleep(30 * time.Millisecond)

	// After panic recovered & cleared, a new fill can retry registration cleanly
	registrar.fn = func(ctx context.Context, _ uuid.UUID) error { return errors.New("still down") }
	fillNext := domain.MasterFill{
		ID: 5200, MasterID: masterID, BrokerOrderID: "BONEXT",
		Tradingsymbol: "RELIANCE", Exchange: "NSE",
		TransactionType: "BUY", OrderType: "MARKET", FilledQuantity: 10,
		Status: "COMPLETE", OrderTimestamp: time.Now(),
	}
	_ = eng.HandleMasterFill(context.Background(), fillNext)
	time.Sleep(30 * time.Millisecond)
	if calls := registrar.calls.Load(); calls != 2 {
		t.Fatalf("expected retry after panic cleanup, got %d calls", calls)
	}
}

func TestHandleMasterFill_DispatcherWithoutHasWorker_PreservesLegacyError(t *testing.T) {
	masterID := uuid.New()
	followerID := uuid.New()

	store := newMockEngineStore()
	store.followLinks = []domain.FollowLink{
		{FollowerID: followerID, MasterID: masterID, CloneFactor: decimal.NewFromInt(1), Enabled: true, Status: "active", AuthStatus: "authenticated"},
	}

	disp := newMockDispatcher()
	disp.refusedUsers[followerID] = true
	registrar := &mockAsyncRegistrar{}
	eng := engine.New(store, disp)
	eng.SetFollowerRegistrar(registrar)

	fill := domain.MasterFill{
		ID: 5300, MasterID: masterID, BrokerOrderID: "BO5300",
		Tradingsymbol: "RELIANCE", Exchange: "NSE",
		TransactionType: "BUY", OrderType: "MARKET", FilledQuantity: 10,
		Status: "COMPLETE", OrderTimestamp: time.Now(),
	}
	if err := eng.HandleMasterFill(context.Background(), fill); err != nil {
		t.Fatalf("HandleMasterFill: %v", err)
	}

	time.Sleep(20 * time.Millisecond)
	if registrar.calls.Load() != 0 {
		t.Fatalf("expected 0 RegisterFollower calls when dispatcher lacks HasWorker, got %d", registrar.calls.Load())
	}
	store.mu.Lock()
	msg := store.failedOrders[1]
	store.mu.Unlock()
	if !strings.Contains(msg, "worker channel full") {
		t.Fatalf("failed order error = %q, want legacy 'worker channel full'", msg)
	}
}



