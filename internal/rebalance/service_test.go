package rebalance_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"
	"envoytrade/internal/kite/fake"
	"envoytrade/internal/rebalance"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type fakeRebalanceStore struct {
	roles          map[uuid.UUID]string
	groupDetail    map[uuid.UUID]domain.GroupDetail
	lotSizes       map[string]int // "EXCHANGE:SYMBOL" -> lotSize
	accounts       map[uuid.UUID]domain.Account
	insertedOrders []domain.FollowerOrder
	insertErr      error
	placedOrders   map[int64]string
	failedOrders   map[int64]string
	imbalances     map[uuid.UUID]bool
	lotSizeCalls   int64
}

func (s *fakeRebalanceStore) SetGroupImbalance(ctx context.Context, groupID uuid.UUID, hasImbalance bool) error {
	if s.imbalances == nil {
		s.imbalances = make(map[uuid.UUID]bool)
	}
	s.imbalances[groupID] = hasImbalance
	return nil
}

func (s *fakeRebalanceStore) InsertFollowerOrder(ctx context.Context, o domain.FollowerOrder) (int64, error) {
	if s.insertErr != nil {
		return 0, s.insertErr
	}
	s.insertedOrders = append(s.insertedOrders, o)
	return int64(len(s.insertedOrders)), nil
}

func (s *fakeRebalanceStore) UpdateFollowerOrderPlaced(ctx context.Context, id int64, brokerOrderID string, placedQty int) error {
	if s.placedOrders == nil {
		s.placedOrders = make(map[int64]string)
	}
	s.placedOrders[id] = brokerOrderID
	return nil
}

func (s *fakeRebalanceStore) UpdateFollowerOrderFailed(ctx context.Context, id int64, terminalStatus string, errMsg string) error {
	if s.failedOrders == nil {
		s.failedOrders = make(map[int64]string)
	}
	s.failedOrders[id] = errMsg
	return nil
}

func (s *fakeRebalanceStore) AccountRole(ctx context.Context, id uuid.UUID) (string, error) {
	if r, ok := s.roles[id]; ok {
		return r, nil
	}
	return "", domain.ErrNotFound
}

func (s *fakeRebalanceStore) GroupDetail(ctx context.Context, groupID uuid.UUID) (domain.GroupDetail, error) {
	if d, ok := s.groupDetail[groupID]; ok {
		return d, nil
	}
	return domain.GroupDetail{}, domain.ErrNotFound
}

func (s *fakeRebalanceStore) InstrumentLotSize(ctx context.Context, exchange, symbol string) (int, error) {
	atomic.AddInt64(&s.lotSizeCalls, 1)
	key := exchange + ":" + symbol
	if ls, ok := s.lotSizes[key]; ok {
		return ls, nil
	}
	return 0, domain.ErrNotFound
}

func (s *fakeRebalanceStore) AppendOrderEvent(ctx context.Context, ev domain.OrderEvent) error {
	return nil
}

func (s *fakeRebalanceStore) Accounts(ctx context.Context, ids []uuid.UUID) ([]domain.Account, error) {
	var res []domain.Account
	for _, id := range ids {
		if a, ok := s.accounts[id]; ok {
			res = append(res, a)
		}
	}
	return res, nil
}

type failingOrderBroker struct {
	*fake.Broker
	orderErr error
}

func (f *failingOrderBroker) PlaceOrder(ctx context.Context, variety string, params broker.OrderParams) (broker.OrderResponse, error) {
	if f.orderErr != nil {
		return broker.OrderResponse{}, f.orderErr
	}
	return f.Broker.PlaceOrder(ctx, variety, params)
}

type fakeResolver struct {
	brokers map[uuid.UUID]broker.Broker
}

func (r *fakeResolver) ResolveBroker(ctx context.Context, accountID uuid.UUID) (broker.Broker, error) {
	if b, ok := r.brokers[accountID]; ok {
		return b, nil
	}
	return nil, errors.New("broker not found")
}



func TestComputeGroupDiff_SingleDriftingFollower(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{
						AccountID:       f1ID,
						Name:            "Follower 1",
						BrokerAccountID: "BRK_F1",
						Enabled:         true,
					},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:          f1ID,
				Name:        "Follower 1",
				CloneFactor: &cloneFactor,
				Enabled:     true,
				MasterID:    &masterID,
			},
		},
		lotSizes: map[string]int{
			"NFO:NIFTY26OCTFUT": 75,
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}
	bF1 := &fake.Broker{
		Positions: []broker.Position{}, // 0 qty -> missed signal
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
			f1ID:     bF1,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}

	if diff.FollowersEvaluated != 1 {
		t.Errorf("expected 1 follower evaluated, got %d", diff.FollowersEvaluated)
	}
	if diff.FollowersWithDrift != 1 {
		t.Errorf("expected 1 follower with drift, got %d", diff.FollowersWithDrift)
	}
	if len(diff.Drifts) != 1 {
		t.Fatalf("expected 1 drift record, got %d", len(diff.Drifts))
	}

	fDrift := diff.Drifts[0]
	if fDrift.AccountID != f1ID {
		t.Errorf("drift account ID = %s, want %s", fDrift.AccountID, f1ID)
	}
	if len(fDrift.Symbols) != 1 {
		t.Fatalf("expected 1 symbol drift, got %d", len(fDrift.Symbols))
	}

	sDrift := fDrift.Symbols[0]
	if sDrift.Tradingsymbol != "NIFTY26OCTFUT" {
		t.Errorf("tradingsymbol = %s, want NIFTY26OCTFUT", sDrift.Tradingsymbol)
	}
	if sDrift.MasterQty != 75 || sDrift.TargetQty != 75 || sDrift.FollowerQty != 0 || sDrift.DriftQty != 75 {
		t.Errorf("unexpected drift calculation: %+v", sDrift)
	}
	if sDrift.Action != "BUY" {
		t.Errorf("action = %s, want BUY", sDrift.Action)
	}
}

func TestComputeGroupDiff_RoguePositionTargetZero(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:          f1ID,
				Name:        "Follower 1",
				CloneFactor: &cloneFactor,
				Enabled:     true,
				MasterID:    &masterID,
			},
		},
		lotSizes: map[string]int{
			"NSE:RELIANCE": 1,
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{}, // Master has 0 positions
	}
	bF1 := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 50},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
			f1ID:     bF1,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}

	if diff.FollowersWithDrift != 1 || len(diff.Drifts[0].Symbols) != 1 {
		t.Fatalf("expected 1 drift with 1 symbol, got %+v", diff)
	}

	sym := diff.Drifts[0].Symbols[0]
	if sym.MasterQty != 0 || sym.TargetQty != 0 || sym.FollowerQty != 50 || sym.DriftQty != -50 {
		t.Errorf("unexpected rogue drift: %+v", sym)
	}
	if sym.Action != "SELL" {
		t.Errorf("action = %s, want SELL", sym.Action)
	}
}

func TestRebalanceGroup_PlacesOrdersAndCancelsPending(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:          f1ID,
				Role:        "follower",
				Name:        "Follower 1",
				CloneFactor: &cloneFactor,
				Enabled:     true,
				MasterID:    &masterID,
			},
		},
		lotSizes: map[string]int{
			"NFO:NIFTY26OCTFUT": 75,
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}
	bF1 := &fake.Broker{
		OrderID: "ORD_REBAL_1",
		OpenOrders: []broker.Order{
			{OrderID: "PENDING_LIMIT_1", Tradingsymbol: "NIFTY26OCTFUT", Status: "OPEN"},
		},
		Positions: []broker.Position{}, // 0 qty -> needs +75 BUY
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
			f1ID:     bF1,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	res, err := svc.RebalanceGroup(context.Background(), gID, []uuid.UUID{f1ID})
	if err != nil {
		t.Fatalf("RebalanceGroup failed: %v", err)
	}

	if res.Status != "completed" {
		t.Errorf("status = %s, want completed", res.Status)
	}
	if res.OrdersPlaced != 1 {
		t.Errorf("ordersPlaced = %d, want 1", res.OrdersPlaced)
	}
	if res.CancelledOrders != 1 {
		t.Errorf("cancelledOrders = %d, want 1", res.CancelledOrders)
	}
	if len(bF1.Calls) != 1 {
		t.Fatalf("expected 1 call on follower, got %d", len(bF1.Calls))
	}
	call := bF1.Calls[0]
	if call.TransactionType != "BUY" || call.Quantity != 75 || call.Tradingsymbol != "NIFTY26OCTFUT" {
		t.Errorf("unexpected rebalance order: %+v", call)
	}
	if len(bMaster.Calls) != 0 {
		t.Errorf("master account should never place orders during rebalance, got %d calls", len(bMaster.Calls))
	}
}

func TestRebalanceAccount_SingleFollower(t *testing.T) {
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(0.5)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			f1ID: "follower",
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:          f1ID,
				Role:        "follower",
				Name:        "Follower 1",
				CloneFactor: &cloneFactor,
				Enabled:     true,
				MasterID:    &masterID,
			},
		},
		lotSizes: map[string]int{
			"NFO:NIFTY26OCTFUT": 50,
		},
	}

	// Master has 100 qty. Follower clone factor = 0.5 -> Target = 50.
	// Follower current qty = 0 -> Needs BUY 50.
	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 100},
		},
	}
	bF1 := &fake.Broker{
		OrderID:   "ORD_REBAL_F1",
		Positions: []broker.Position{},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
			f1ID:     bF1,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	diff, err := svc.ComputeAccountDiff(context.Background(), f1ID)
	if err != nil {
		t.Fatalf("ComputeAccountDiff failed: %v", err)
	}
	if len(diff.Symbols) != 1 || diff.Symbols[0].TargetQty != 50 || diff.Symbols[0].DriftQty != 50 {
		t.Errorf("unexpected diff: %+v", diff)
	}

	res, err := svc.RebalanceAccount(context.Background(), f1ID)
	if err != nil {
		t.Fatalf("RebalanceAccount failed: %v", err)
	}
	if res.Status != "completed" || res.OrdersPlaced != 1 {
		t.Errorf("unexpected result: %+v", res)
	}
	if len(bF1.Calls) != 1 || bF1.Calls[0].Quantity != 50 || bF1.Calls[0].TransactionType != "BUY" {
		t.Errorf("unexpected order placed: %+v", bF1.Calls)
	}

	if len(store.insertedOrders) != 1 {
		t.Fatalf("expected 1 inserted follower order, got %d", len(store.insertedOrders))
	}
	insOrder := store.insertedOrders[0]
	if insOrder.Origin != "rebalance" {
		t.Errorf("origin = %s, want rebalance", insOrder.Origin)
	}
	if insOrder.Tradingsymbol != "NIFTY26OCTFUT" || insOrder.IntendedQty != 50 || insOrder.TransactionType != "BUY" {
		t.Errorf("unexpected inserted order: %+v", insOrder)
	}
	if store.placedOrders[1] != "ORD_REBAL_F1" {
		t.Errorf("placedOrders[1] = %s, want ORD_REBAL_F1", store.placedOrders[1])
	}
}

func TestRebalanceGroup_CleanEquilibrium(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:          f1ID,
				Role:        "follower",
				Name:        "Follower 1",
				CloneFactor: &cloneFactor,
				Enabled:     true,
				MasterID:    &masterID,
			},
		},
		lotSizes: map[string]int{
			"NFO:NIFTY26OCTFUT": 75,
		},
	}

	// Both master and follower have identical 75 positions
	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}
	bF1 := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
			f1ID:     bF1,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	if diff.FollowersWithDrift != 0 || len(diff.Drifts) != 0 {
		t.Errorf("expected 0 drift in equilibrium, got %+v", diff)
	}

	res, err := svc.RebalanceGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup failed: %v", err)
	}
	if res.Status != "completed" || res.OrdersPlaced != 0 {
		t.Errorf("unexpected result for clean equilibrium: %+v", res)
	}
	if len(bF1.Calls) != 0 {
		t.Errorf("expected 0 orders placed, got %d", len(bF1.Calls))
	}
}

func TestRebalanceGroup_PartialBrokerFailure(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:          f1ID,
				Role:        "follower",
				Name:        "Follower 1",
				CloneFactor: &cloneFactor,
				Enabled:     true,
				MasterID:    &masterID,
			},
		},
		lotSizes: map[string]int{
			"NFO:NIFTY26OCTFUT": 75,
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}
	bF1 := &failingOrderBroker{
		Broker: &fake.Broker{
			Positions: []broker.Position{}, // 0 qty -> needs BUY 75
		},
		orderErr: errors.New("insufficient funds / margin error"),
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
			f1ID:     bF1,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	res, err := svc.RebalanceGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup returned error: %v", err)
	}
	if res.Status != "partial" {
		t.Errorf("status = %s, want partial", res.Status)
	}
	if len(res.Errors) != 1 {
		t.Errorf("expected 1 error recorded, got %d: %+v", len(res.Errors), res.Errors)
	}
}

type authFailingBroker struct {
	*fake.Broker
	failFirst bool
	hasFailed bool
}

type fakeSyncer struct {
	syncFn func(ctx context.Context, id uuid.UUID) error
}

func (s *fakeSyncer) SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error {
	if s.syncFn != nil {
		return s.syncFn(ctx, accountID)
	}
	return nil
}

func (b *authFailingBroker) GetPositions(ctx context.Context) ([]broker.Position, error) {
	if b.failFirst && !b.hasFailed {
		b.hasFailed = true
		return nil, errors.New("kite get positions: Incorrect `api_key` or `access_token`.")
	}
	return b.Broker.GetPositions(ctx)
}

func TestComputeGroupDiff_MasterAuthError_SyncsAndRecovers(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{
						AccountID:       f1ID,
						Name:            "Follower 1",
						BrokerAccountID: "BRK_F1",
						Enabled:         true,
					},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:              f1ID,
				Name:            "Follower 1",
				BrokerAccountID: "BRK_F1",
				Role:            "follower",
				MasterID:        &masterID,
				Enabled:         true,
				CloneFactor:     &cloneFactor,
			},
		},
		lotSizes: map[string]int{
			"NFO:NIFTY26OCTFUT": 75,
		},
	}

	bMaster := &authFailingBroker{
		Broker: &fake.Broker{
			Positions: []broker.Position{
				{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
			},
		},
		failFirst: true,
	}
	bF1 := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
			f1ID:     bF1,
		},
	}

	syncedMaster := false
	syncer := &fakeSyncer{
		syncFn: func(ctx context.Context, id uuid.UUID) error {
			if id == masterID {
				syncedMaster = true
			}
			return nil
		},
	}

	svc := rebalance.NewService(store, resolver, syncer, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff should recover after auth error, got: %v", err)
	}
	if !syncedMaster {
		t.Fatalf("expected syncer to be called for master")
	}
	if diff.FollowersEvaluated != 1 {
		t.Errorf("FollowersEvaluated = %d, want 1", diff.FollowersEvaluated)
	}
}

func TestComputeGroupDiff_MasterBrokerUnreachable(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	store := &fakeRebalanceStore{
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
	}

	bMaster := &fake.Broker{
		Err: errors.New("dial tcp: connection refused"),
	}
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)
	_, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, domain.ErrBrokerUnreachable) {
		t.Fatalf("expected domain.ErrBrokerUnreachable, got: %v", err)
	}
}

func TestComputeGroupDiff_MasterAuthExpired(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	store := &fakeRebalanceStore{
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
	}

	bMaster := &fake.Broker{
		Err: errors.New("TokenException: Token is invalid"),
	}
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)
	_, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, domain.ErrAuthExpired) {
		t.Fatalf("expected domain.ErrAuthExpired, got: %v", err)
	}
}

func TestComputeGroupDiff_FollowerBrokerUnreachable(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	store := &fakeRebalanceStore{
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:       f1ID,
				Role:     "follower",
				Name:     "Follower 1",
				Enabled:  true,
				MasterID: &masterID,
			},
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{},
	}
	bFollower := &fake.Broker{
		Err: errors.New("context deadline exceeded: timeout"),
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:  bMaster,
			f1ID:      bFollower,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)
	_, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, domain.ErrBrokerUnreachable) {
		t.Fatalf("expected domain.ErrBrokerUnreachable, got: %v", err)
	}
}

func TestRebalanceGroup_DisallowsRebalanceWhenBrokerUnreachable(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	store := &fakeRebalanceStore{
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Follower 1", Enabled: true},
				},
			},
		},
	}

	bMaster := &fake.Broker{
		Err: errors.New("503 Service Unavailable"),
	}
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: bMaster,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)
	res, err := svc.RebalanceGroup(context.Background(), gID, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, domain.ErrBrokerUnreachable) {
		t.Fatalf("expected domain.ErrBrokerUnreachable, got: %v", err)
	}
	if res.OrdersPlaced > 0 || len(res.Orders) > 0 {
		t.Fatalf("expected zero orders placed on failed live check, got %d", res.OrdersPlaced)
	}
}

func TestComputeGroupDiff_IncludesDisabledFollower(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "Disabled Follower", BrokerAccountID: "FOL_DIS", Enabled: false},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {
				ID:              f1ID,
				Name:            "Disabled Follower",
				BrokerAccountID: "FOL_DIS",
				Role:            "follower",
				MasterID:        &masterID,
				Enabled:         false,
				CloneFactor:     &cloneFactor,
			},
		},
		lotSizes: map[string]int{
			"NSE:INFY": 1,
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "INFY", Product: "CNC", Quantity: 100},
		},
	}
	bFollower := &fake.Broker{
		Positions: []broker.Position{}, // 0 quantity -> drift = +100
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:  bMaster,
			f1ID:      bFollower,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)
	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff unexpected err: %v", err)
	}

	if diff.FollowersWithDrift != 1 {
		t.Fatalf("expected 1 follower with drift, got %d", diff.FollowersWithDrift)
	}
	if len(diff.Drifts) != 1 {
		t.Fatalf("expected 1 drift row, got %d", len(diff.Drifts))
	}
	if diff.Drifts[0].Enabled != false {
		t.Errorf("expected drift row to preserve Enabled = false, got %v", diff.Drifts[0].Enabled)
	}
}

func TestRebalanceGroup_SkipsDisabledFollowers(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	fEnabledID := uuid.New()
	fDisabledID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID:    "master",
			fEnabledID:  "follower",
			fDisabledID: "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: fEnabledID, Name: "Enabled Follower", BrokerAccountID: "FOL_EN", Enabled: true},
					{AccountID: fDisabledID, Name: "Disabled Follower", BrokerAccountID: "FOL_DIS", Enabled: false},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			fEnabledID: {
				ID:              fEnabledID,
				Name:            "Enabled Follower",
				BrokerAccountID: "FOL_EN",
				Role:            "follower",
				MasterID:        &masterID,
				Enabled:         true,
				CloneFactor:     &cloneFactor,
			},
			fDisabledID: {
				ID:              fDisabledID,
				Name:            "Disabled Follower",
				BrokerAccountID: "FOL_DIS",
				Role:            "follower",
				MasterID:        &masterID,
				Enabled:         false,
				CloneFactor:     &cloneFactor,
			},
		},
		lotSizes: map[string]int{
			"NSE:RELIANCE": 1,
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 50},
		},
	}
	bEnabled := &fake.Broker{
		Positions: []broker.Position{}, // drift = +50
	}
	bDisabled := &fake.Broker{
		Positions: []broker.Position{}, // drift = +50
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:    bMaster,
			fEnabledID:  bEnabled,
			fDisabledID: bDisabled,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	// Case 1: Rebalance all (follower_ids is nil)
	res, err := svc.RebalanceGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup unexpected err: %v", err)
	}

	if res.FollowersAffected != 1 {
		t.Errorf("FollowersAffected = %d, want 1", res.FollowersAffected)
	}
	if len(bEnabled.Calls) != 1 {
		t.Errorf("expected 1 order on enabled follower, got %d", len(bEnabled.Calls))
	}
	if len(bDisabled.Calls) != 0 {
		t.Errorf("expected 0 orders on disabled follower, got %d", len(bDisabled.Calls))
	}

	// Reset calls
	bEnabled.Calls = nil
	bDisabled.Calls = nil

	// Case 2: Explicitly requested disabled follower ID
	res2, err := svc.RebalanceGroup(context.Background(), gID, []uuid.UUID{fDisabledID})
	if err != nil {
		t.Fatalf("RebalanceGroup with disabled follower unexpected err: %v", err)
	}
	if res2.FollowersAffected != 0 {
		t.Errorf("FollowersAffected = %d, want 0 when only disabled follower was requested", res2.FollowersAffected)
	}
	if len(bDisabled.Calls) != 0 {
		t.Errorf("expected 0 orders on disabled follower even when explicitly requested, got %d", len(bDisabled.Calls))
	}
}

func TestRebalanceAccount_DisabledFollowerRejected(t *testing.T) {
	masterID := uuid.New()
	fDisabledID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID:    "master",
			fDisabledID: "follower",
		},
		accounts: map[uuid.UUID]domain.Account{
			fDisabledID: {
				ID:              fDisabledID,
				Name:            "Disabled Follower",
				BrokerAccountID: "FOL_DIS",
				Role:            "follower",
				MasterID:        &masterID,
				Enabled:         false,
				CloneFactor:     &cloneFactor,
			},
		},
		lotSizes: map[string]int{
			"NSE:RELIANCE": 1,
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 50},
		},
	}
	bDisabled := &fake.Broker{
		Positions: []broker.Position{},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID:    bMaster,
			fDisabledID: bDisabled,
		},
	}

	svc := rebalance.NewService(store, resolver, nil, nil)

	_, err := svc.RebalanceAccount(context.Background(), fDisabledID)
	if err == nil {
		t.Fatal("expected error for disabled follower rebalance, got nil")
	}
	if !errors.Is(err, domain.ErrAccountDisabled) {
		t.Errorf("expected ErrAccountDisabled, got: %v", err)
	}
	if len(bDisabled.Calls) != 0 {
		t.Errorf("expected 0 orders on disabled follower, got %d", len(bDisabled.Calls))
	}
}

func TestComputeGroupDiff_UpdatesGroupImbalance_TrueWhenDriftExists(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", f1ID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "F1", BrokerAccountID: "BRK_F1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {ID: f1ID, CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:TCS": 1},
	}
	bMaster := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10}},
	}
	bF1 := &fake.Broker{Positions: []broker.Position{}} // drift exists!
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, f1ID: bF1},
	}
	svc := rebalance.NewService(store, resolver, nil, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	if len(diff.Drifts) != 1 {
		t.Fatalf("expected 1 drift, got %d", len(diff.Drifts))
	}
	if !store.imbalances[gID] {
		t.Errorf("expected store.imbalances[%s] to be true, got false", gID)
	}
}

func TestComputeGroupDiff_UpdatesGroupImbalance_FalseWhenNoDrift(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", f1ID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "F1", BrokerAccountID: "BRK_F1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {ID: f1ID, CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:TCS": 1},
	}
	bMaster := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10}},
	}
	bF1 := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10}},
	} // balanced!
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, f1ID: bF1},
	}
	svc := rebalance.NewService(store, resolver, nil, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	if len(diff.Drifts) != 0 {
		t.Fatalf("expected 0 drifts, got %d", len(diff.Drifts))
	}
	if store.imbalances[gID] {
		t.Errorf("expected store.imbalances[%s] to be false, got true", gID)
	}
}

func TestRebalanceGroup_ClearsGroupImbalance_WhenSuccess(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", f1ID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "F1", BrokerAccountID: "BRK_F1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {ID: f1ID, Role: "follower", CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:TCS": 1},
	}
	bMaster := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10}},
	}
	bF1 := &fake.Broker{Positions: []broker.Position{}} // initially drift exists
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, f1ID: bF1},
	}
	svc := rebalance.NewService(store, resolver, nil, nil)

	// First verify diff marks imbalance = true
	_, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	if !store.imbalances[gID] {
		t.Fatalf("expected imbalance to be true before rebalance")
	}

	// Now rebalance group
	res, err := svc.RebalanceGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup failed: %v", err)
	}
	if res.Status != "completed" || len(res.Errors) > 0 {
		t.Fatalf("expected completed status with 0 errors, got status=%s errors=%v", res.Status, res.Errors)
	}
	if store.imbalances[gID] {
		t.Errorf("expected store.imbalances[%s] to be false after successful rebalance, got true", gID)
	}
}

func TestComputeGroupDiff_NoImbalance_WhenAllDriftingFollowersDisabled(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	fDisabledID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", fDisabledID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: fDisabledID, Name: "Disabled Follower", BrokerAccountID: "BRK_DIS", Enabled: false},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			fDisabledID: {ID: fDisabledID, Role: "follower", CloneFactor: &cloneFactor, Enabled: false, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:TCS": 1},
	}
	bMaster := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10}},
	}
	bDisabled := &fake.Broker{Positions: []broker.Position{}} // drift exists relative to master, but follower is disabled!
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, fDisabledID: bDisabled},
	}
	svc := rebalance.NewService(store, resolver, nil, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	// Diff record still exists for audit
	if len(diff.Drifts) != 1 {
		t.Fatalf("expected 1 drift in result, got %d", len(diff.Drifts))
	}
	// But because follower is disabled, active group imbalance in store must be false!
	if store.imbalances[gID] {
		t.Errorf("expected store.imbalances[%s] to be false for disabled follower drift, got true", gID)
	}
}

func TestComputeGroupDiff_ActiveImbalance_WhenDisabledAccountBecomesEnabled(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	fID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", fID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: fID, Name: "Follower 1", BrokerAccountID: "BRK_F1", Enabled: false},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", CloneFactor: &cloneFactor, Enabled: false, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:TCS": 1},
	}
	bMaster := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10}},
	}
	bFollower := &fake.Broker{Positions: []broker.Position{}}
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, fID: bFollower},
	}
	svc := rebalance.NewService(store, resolver, nil, nil)

	// Step 1: When disabled, no active imbalance
	_, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	if store.imbalances[gID] {
		t.Errorf("expected imbalance false while disabled")
	}

	// Step 2: Account is enabled
	store.groupDetail[gID] = domain.GroupDetail{
		GroupID:  gID,
		MasterID: masterID,
		Followers: []domain.GroupFollower{
			{AccountID: fID, Name: "Follower 1", BrokerAccountID: "BRK_F1", Enabled: true},
		},
	}
	store.accounts[fID] = domain.Account{
		ID:          fID,
		Role:        "follower",
		CloneFactor: &cloneFactor,
		Enabled:     true,
		MasterID:    &masterID,
	}

	// Step 3: Recompute diff -> must now be active imbalance!
	_, err = svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	if !store.imbalances[gID] {
		t.Errorf("expected store.imbalances[%s] to be true once follower was enabled", gID)
	}
}

func TestRebalanceGroup_PreservesImbalance_WhenSelectiveRebalanceLeavesRemainingDrifts(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()
	f2ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{
			masterID: "master",
			f1ID:     "follower",
			f2ID:     "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "F1", BrokerAccountID: "BRK_F1", Enabled: true},
					{AccountID: f2ID, Name: "F2", BrokerAccountID: "BRK_F2", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {ID: f1ID, Role: "follower", CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
			f2ID: {ID: f2ID, Role: "follower", CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
		},
		lotSizes: map[string]int{
			"NSE:TCS":  1,
			"NSE:INFY": 1,
		},
	}

	// Master has 10 TCS and 10 INFY
	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10},
			{Exchange: "NSE", Tradingsymbol: "INFY", Product: "CNC", Quantity: 10},
		},
	}
	// F1 has 0 TCS (drift 10)
	bF1 := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "INFY", Product: "CNC", Quantity: 10},
		},
	}
	// F2 has 0 INFY (drift 10)
	bF2 := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, f1ID: bF1, f2ID: bF2},
	}
	svc := rebalance.NewService(store, resolver, nil, nil)

	// Compute initial diff -> both F1 and F2 drift, so imbalance is true
	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff failed: %v", err)
	}
	if len(diff.Drifts) != 2 {
		t.Fatalf("expected 2 drifts, got %d", len(diff.Drifts))
	}
	if !store.imbalances[gID] {
		t.Fatalf("expected imbalance to be true initially")
	}

	// Selective rebalance ONLY F1
	res, err := svc.RebalanceGroup(context.Background(), gID, []uuid.UUID{f1ID})
	if err != nil {
		t.Fatalf("selective RebalanceGroup failed: %v", err)
	}
	if res.Status != "completed" || len(res.Errors) > 0 {
		t.Fatalf("expected completed with 0 errors for F1 rebalance, got status=%s errors=%v", res.Status, res.Errors)
	}

	// CRITICAL ASSERTION: store.imbalances must STILL be true because F2 still has drift!
	if !store.imbalances[gID] {
		t.Errorf("FAULTY CODE DETECTED: store.imbalances[%s] was falsely cleared to false even though F2 still has unresolved drift!", gID)
	}
}

func TestRebalanceGroup_PreservesImbalance_WhenTargetFollowerErrors(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()

	cloneFactor := decimal.NewFromFloat(1.0)
	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", f1ID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Name: "F1", BrokerAccountID: "BRK_F1", Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			f1ID: {ID: f1ID, Role: "follower", CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:TCS": 1},
		imbalances: map[uuid.UUID]bool{gID: true},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 10}},
	}
	// F1 broker fails on order placement
	bF1 := &failingOrderBroker{
		Broker:   &fake.Broker{Positions: []broker.Position{}},
		orderErr: errors.New("RMS margin failure"),
	}
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, f1ID: bF1},
	}
	svc := rebalance.NewService(store, resolver, nil, nil)

	res, err := svc.RebalanceGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("RebalanceGroup error: %v", err)
	}
	if res.Status != "partial" || len(res.Errors) == 0 {
		t.Errorf("expected partial status with errors, got status=%s errors=%v", res.Status, res.Errors)
	}
	// Imbalance must remain true because rebalance failed
	if !store.imbalances[gID] {
		t.Errorf("expected store.imbalances[%s] to remain true when order placement fails, got false", gID)
	}
}

func TestRebalanceAccount_MultiSymbol_GeneratesDistinctTags(t *testing.T) {
	masterID := uuid.New()
	fID := uuid.New()
	cloneFactor := decimal.NewFromFloat(1.0)

	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", fID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:RELIANCE": 1, "NFO:NIFTY26OCTFUT": 75},
	}
	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}
	bFollower := &fake.Broker{OrderID: "ORD-1"}
	svc := rebalance.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, fID: bFollower},
	}, nil, nil)

	res, err := svc.RebalanceAccount(context.Background(), fID)
	if err != nil {
		t.Fatalf("RebalanceAccount: %v", err)
	}
	if res.OrdersPlaced != 2 || len(store.insertedOrders) != 2 {
		t.Fatalf("expected 2 orders placed, got %d", res.OrdersPlaced)
	}
	t0, t1 := store.insertedOrders[0].IdempotencyTag, store.insertedOrders[1].IdempotencyTag
	if t0 == t1 {
		t.Fatalf("expected distinct IdempotencyTags for multi-symbol rebalance, both were %q", t0)
	}
	for _, tag := range []string{t0, t1} {
		if len(tag) > 20 {
			t.Errorf("tag %q exceeds 20 chars", tag)
		}
		for _, r := range tag {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
				t.Errorf("tag %q has non-alphanumeric char %q", tag, r)
			}
		}
	}
}

func TestRebalanceAccount_DuplicateTag_SkipsPlaceOrder(t *testing.T) {
	masterID := uuid.New()
	fID := uuid.New()
	cloneFactor := decimal.NewFromFloat(1.0)

	store := &fakeRebalanceStore{
		roles: map[uuid.UUID]string{masterID: "master", fID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", CloneFactor: &cloneFactor, Enabled: true, MasterID: &masterID},
		},
		lotSizes:  map[string]int{"NSE:RELIANCE": 1},
		insertErr: domain.ErrDuplicate,
	}
	bMaster := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}},
	}
	bFollower := &fake.Broker{OrderID: "ORD-DUP"}
	svc := rebalance.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{masterID: bMaster, fID: bFollower},
	}, nil, nil)

	res, err := svc.RebalanceAccount(context.Background(), fID)
	if err != nil {
		t.Fatalf("RebalanceAccount: %v", err)
	}
	if len(bFollower.Calls) != 0 || res.OrdersPlaced != 0 {
		t.Errorf("expected PlaceOrder to be skipped on ErrDuplicate, got %d calls", len(bFollower.Calls))
	}
}

type slowPosBroker struct {
	*fake.Broker
	delay time.Duration
	err   error
	onCtx func(ctx context.Context)
}

func (b *slowPosBroker) GetPositions(ctx context.Context) ([]broker.Position, error) {
	if b.onCtx != nil {
		b.onCtx(ctx)
	}
	if b.delay > 0 {
		select {
		case <-time.After(b.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if b.err != nil {
		return nil, b.err
	}
	return b.Broker.GetPositions(ctx)
}

func TestComputeGroupDiff_FetchesFollowersConcurrently(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	cf := decimal.NewFromFloat(1.0)

	const numFollowers = 5
	followers := make([]domain.GroupFollower, numFollowers)
	accounts := make(map[uuid.UUID]domain.Account, numFollowers)
	brokers := map[uuid.UUID]broker.Broker{
		masterID: &slowPosBroker{
			Broker: &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}},
			delay:  60 * time.Millisecond,
		},
	}

	for i := 0; i < numFollowers; i++ {
		fID := uuid.New()
		followers[i] = domain.GroupFollower{
			AccountID: fID,
			Name:      string(rune('A' + i)),
			Enabled:   true,
		}
		accounts[fID] = domain.Account{ID: fID, Name: followers[i].Name, Role: "follower", CloneFactor: &cf, Enabled: true, MasterID: &gID}
		brokers[fID] = &slowPosBroker{
			Broker: &fake.Broker{},
			delay:  60 * time.Millisecond,
		}
	}

	store := &fakeRebalanceStore{
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {GroupID: gID, MasterID: masterID, Followers: followers},
		},
		accounts: accounts,
		lotSizes: map[string]int{"NSE:RELIANCE": 1},
	}

	svc := rebalance.NewService(store, &fakeResolver{brokers: brokers}, nil, nil)

	start := time.Now()
	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ComputeGroupDiff: %v", err)
	}
	if elapsed >= 180*time.Millisecond {
		t.Fatalf("expected concurrent execution (<180ms), took %v", elapsed)
	}
	if len(diff.Drifts) != numFollowers {
		t.Fatalf("expected %d drifts, got %d", numFollowers, len(diff.Drifts))
	}
	for i, f := range followers {
		if diff.Drifts[i].AccountID != f.AccountID {
			t.Errorf("drift order mismatch at %d: want %v, got %v", i, f.AccountID, diff.Drifts[i].AccountID)
		}
	}
}

func TestComputeAccountDiff_FetchesConcurrently(t *testing.T) {
	masterID := uuid.New()
	fID := uuid.New()
	cf := decimal.NewFromFloat(1.0)

	store := &fakeRebalanceStore{
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", CloneFactor: &cf, Enabled: true, MasterID: &masterID},
		},
		lotSizes: map[string]int{"NSE:INFY": 1},
	}
	svc := rebalance.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: &slowPosBroker{
				Broker: &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "INFY", Product: "CNC", Quantity: 5}}},
				delay:  60 * time.Millisecond,
			},
			fID: &slowPosBroker{
				Broker: &fake.Broker{},
				delay:  60 * time.Millisecond,
			},
		},
	}, nil, nil)

	start := time.Now()
	drift, err := svc.ComputeAccountDiff(context.Background(), fID)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ComputeAccountDiff: %v", err)
	}
	if elapsed >= 105*time.Millisecond {
		t.Fatalf("expected concurrent master+follower fetch (<105ms), took %v", elapsed)
	}
	if len(drift.Symbols) != 1 || drift.Symbols[0].DriftQty != 5 {
		t.Fatalf("unexpected drift: %+v", drift)
	}
}

func TestComputeGroupDiff_DeduplicatesInstrumentLotSize(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	cf := decimal.NewFromFloat(1.0)

	const numFollowers = 5
	followers := make([]domain.GroupFollower, numFollowers)
	accounts := make(map[uuid.UUID]domain.Account, numFollowers)
	brokers := map[uuid.UUID]broker.Broker{
		masterID: &fake.Broker{Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
			{Exchange: "NSE", Tradingsymbol: "TCS", Product: "CNC", Quantity: 2},
		}},
	}
	for i := 0; i < numFollowers; i++ {
		fID := uuid.New()
		followers[i] = domain.GroupFollower{AccountID: fID, Enabled: true}
		accounts[fID] = domain.Account{ID: fID, Role: "follower", CloneFactor: &cf, Enabled: true, MasterID: &gID}
		brokers[fID] = &fake.Broker{}
	}

	store := &fakeRebalanceStore{
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {GroupID: gID, MasterID: masterID, Followers: followers},
		},
		accounts: accounts,
		lotSizes: map[string]int{"NSE:RELIANCE": 1, "NSE:TCS": 1},
	}

	svc := rebalance.NewService(store, &fakeResolver{brokers: brokers}, nil, nil)
	if _, err := svc.ComputeGroupDiff(context.Background(), gID); err != nil {
		t.Fatalf("ComputeGroupDiff: %v", err)
	}
	if got := atomic.LoadInt64(&store.lotSizeCalls); got != 2 {
		t.Fatalf("expected 2 deduplicated InstrumentLotSize calls, got %d", got)
	}
}

func TestComputeGroupDiff_ZeroFollowers(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()

	store := &fakeRebalanceStore{
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {GroupID: gID, MasterID: masterID, Followers: nil},
		},
	}
	svc := rebalance.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}},
		},
	}, nil, nil)

	diff, err := svc.ComputeGroupDiff(context.Background(), gID)
	if err != nil {
		t.Fatalf("ComputeGroupDiff zero followers: %v", err)
	}
	if diff.FollowersEvaluated != 0 || len(diff.Drifts) != 0 {
		t.Fatalf("expected empty drifts, got %+v", diff)
	}
	if store.imbalances[gID] {
		t.Errorf("expected has_imbalance=false for zero followers")
	}
}

func TestComputeAccountDiff_FollowerAuthExpired_DoesNotMaskWithCanceledMaster(t *testing.T) {
	masterID := uuid.New()
	fID := uuid.New()
	cf := decimal.NewFromFloat(1.0)

	store := &fakeRebalanceStore{
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", CloneFactor: &cf, Enabled: true, MasterID: &masterID},
		},
	}
	svc := rebalance.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]broker.Broker{
			masterID: &slowPosBroker{
				Broker: &fake.Broker{},
				delay:  200 * time.Millisecond,
			},
			fID: &slowPosBroker{
				Broker: &fake.Broker{},
				err:    errors.New("Incorrect `api_key` or `access_token`."),
			},
		},
	}, nil, nil)

	_, err := svc.ComputeAccountDiff(context.Background(), fID)
	if !errors.Is(err, domain.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}
}





