package squareoff_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"
	"envoytrade/internal/kite/fake"
	"envoytrade/internal/squareoff"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type fakeSquareOffStore struct {
	mu             sync.Mutex
	roles          map[uuid.UUID]string
	groupDetail    map[uuid.UUID]domain.GroupDetail
	accounts       map[uuid.UUID]domain.Account
	accountsErr    error
	lotSizes       map[string]int
	insertedOrders []domain.FollowerOrder
	insertErr      error
	placedOrders   map[int64]string
	failedOrders   map[int64]string
	imbalances     map[uuid.UUID]bool
}

func (s *fakeSquareOffStore) InsertFollowerOrder(ctx context.Context, o domain.FollowerOrder) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.insertErr != nil {
		return 0, s.insertErr
	}
	s.insertedOrders = append(s.insertedOrders, o)
	return int64(len(s.insertedOrders)), nil
}

func (s *fakeSquareOffStore) UpdateFollowerOrderPlaced(ctx context.Context, id int64, brokerOrderID string, placedQty int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.placedOrders == nil {
		s.placedOrders = make(map[int64]string)
	}
	s.placedOrders[id] = brokerOrderID
	return nil
}

func (s *fakeSquareOffStore) UpdateFollowerOrderFailed(ctx context.Context, id int64, terminalStatus string, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedOrders == nil {
		s.failedOrders = make(map[int64]string)
	}
	s.failedOrders[id] = errMsg
	return nil
}

func (s *fakeSquareOffStore) AccountRole(ctx context.Context, id uuid.UUID) (string, error) {
	if r, ok := s.roles[id]; ok {
		return r, nil
	}
	return "", domain.ErrNotFound
}

func (s *fakeSquareOffStore) GroupDetail(ctx context.Context, groupID uuid.UUID) (domain.GroupDetail, error) {
	if d, ok := s.groupDetail[groupID]; ok {
		return d, nil
	}
	return domain.GroupDetail{}, domain.ErrNotFound
}

func (s *fakeSquareOffStore) AppendOrderEvent(ctx context.Context, ev domain.OrderEvent) error {
	return nil
}

func (s *fakeSquareOffStore) SetGroupImbalance(ctx context.Context, groupID uuid.UUID, hasImbalance bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.imbalances == nil {
		s.imbalances = make(map[uuid.UUID]bool)
	}
	s.imbalances[groupID] = hasImbalance
	return nil
}

func (s *fakeSquareOffStore) Accounts(ctx context.Context, ids []uuid.UUID) ([]domain.Account, error) {
	if s.accountsErr != nil && !(len(ids) == 1 && s.roles[ids[0]] == "master") {
		return nil, s.accountsErr
	}
	var res []domain.Account
	for _, id := range ids {
		if a, ok := s.accounts[id]; ok {
			res = append(res, a)
		} else if r, ok := s.roles[id]; ok {
			res = append(res, domain.Account{ID: id, Role: r, Enabled: true})
		}
	}
	return res, nil
}

func (s *fakeSquareOffStore) InstrumentLotSize(_ context.Context, exchange, symbol string) (int, error) {
	if s.lotSizes != nil {
		if l, ok := s.lotSizes[exchange+":"+symbol]; ok {
			return l, nil
		}
		if l, ok := s.lotSizes[symbol]; ok {
			return l, nil
		}
	}
	return 0, domain.ErrNotFound
}



type fakeResolver struct {
	brokers map[uuid.UUID]*fake.Broker
}

func (r *fakeResolver) ResolveBroker(ctx context.Context, accountID uuid.UUID) (broker.Broker, error) {
	if b, ok := r.brokers[accountID]; ok {
		return b, nil
	}
	return nil, errors.New("broker not found")
}

func TestSquareOffAccount_FollowerLongPosition(t *testing.T) {
	fID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
	}

	b := &fake.Broker{
		OrderID: "ORD_EXIT_1",
		OpenOrders: []broker.Order{
			{OrderID: "LIMIT_PENDING", Tradingsymbol: "NIFTY26OCTFUT", Status: "OPEN"},
		},
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{fID: b},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	res, err := svc.SquareOffAccount(context.Background(), fID, nil)
	if err != nil {
		t.Fatalf("SquareOffAccount failed: %v", err)
	}

	if res.Status != "completed" {
		t.Errorf("status = %s, want completed", res.Status)
	}
	if res.PositionsSquaredOff != 1 {
		t.Errorf("positionsSquaredOff = %d, want 1", res.PositionsSquaredOff)
	}
	if res.CancelledOrders != 1 {
		t.Errorf("cancelledOrders = %d, want 1", res.CancelledOrders)
	}
	if len(b.Calls) != 1 {
		t.Fatalf("expected 1 order call, got %d", len(b.Calls))
	}

	call := b.Calls[0]
	if call.TransactionType != "SELL" || call.Quantity != 75 || call.Tradingsymbol != "NIFTY26OCTFUT" {
		t.Errorf("unexpected counter order: %+v", call)
	}

	if len(store.insertedOrders) != 1 {
		t.Fatalf("expected 1 inserted follower order, got %d", len(store.insertedOrders))
	}
	insOrder := store.insertedOrders[0]
	if insOrder.Origin != "square_off" {
		t.Errorf("origin = %s, want square_off", insOrder.Origin)
	}
	if insOrder.Tradingsymbol != "NIFTY26OCTFUT" || insOrder.IntendedQty != 75 || insOrder.TransactionType != "SELL" {
		t.Errorf("unexpected inserted order: %+v", insOrder)
	}
	if store.placedOrders[1] != "ORD_EXIT_1" {
		t.Errorf("placedOrders[1] = %s, want ORD_EXIT_1", store.placedOrders[1])
	}
}

func TestSquareOffAccount_FollowerShortPosition(t *testing.T) {
	fID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
	}

	b := &fake.Broker{
		OrderID: "ORD_EXIT_2",
		Positions: []broker.Position{
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "CNC", Quantity: -100},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{fID: b},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	res, err := svc.SquareOffAccount(context.Background(), fID, nil)
	if err != nil {
		t.Fatalf("SquareOffAccount failed: %v", err)
	}

	if res.PositionsSquaredOff != 1 {
		t.Errorf("positionsSquaredOff = %d, want 1", res.PositionsSquaredOff)
	}
	if len(b.Calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(b.Calls))
	}
	if b.Calls[0].TransactionType != "BUY" || b.Calls[0].Quantity != 100 {
		t.Errorf("unexpected counter order: %+v", b.Calls[0])
	}
}

func TestSquareOffAccount_SelectiveSymbol(t *testing.T) {
	fID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
	}

	b := &fake.Broker{
		OrderID: "ORD_EXIT_3",
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26P8500", Product: "CNC", Quantity: -100},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{fID: b},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	// Filter strictly for NIFTY
	res, err := svc.SquareOffAccount(context.Background(), fID, []string{"NIFTY26OCTFUT"})
	if err != nil {
		t.Fatalf("SquareOffAccount failed: %v", err)
	}

	if res.PositionsSquaredOff != 1 {
		t.Errorf("positionsSquaredOff = %d, want 1", res.PositionsSquaredOff)
	}
	if len(b.Calls) != 1 || b.Calls[0].Tradingsymbol != "NIFTY26OCTFUT" {
		t.Errorf("expected only NIFTY to be squared off, got %+v", b.Calls)
	}
}

func TestSquareOffAccount_AlreadyZero(t *testing.T) {
	fID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
	}

	b := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Quantity: 0},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{fID: b},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	res, err := svc.SquareOffAccount(context.Background(), fID, nil)
	if err != nil {
		t.Fatalf("SquareOffAccount failed: %v", err)
	}

	if res.Status != "completed" || res.PositionsSquaredOff != 0 {
		t.Errorf("unexpected zero-position result: %+v", res)
	}
	if len(b.Calls) != 0 {
		t.Errorf("expected 0 calls for already flat position, got %d", len(b.Calls))
	}
}

func TestSquareOffGroup_MasterAndFollowersCascaded(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()
	f2ID := uuid.New()

	store := &fakeSquareOffStore{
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
					{AccountID: f1ID, Enabled: true},
					{AccountID: f2ID, Enabled: true},
				},

			},
		},
	}

	bMaster := &fake.Broker{
		OrderID: "M_EXIT",
		Positions: []broker.Position{
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "CNC", Quantity: -100},
		},
	}
	bF1 := &fake.Broker{
		OrderID: "F1_EXIT",
		Positions: []broker.Position{
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "CNC", Quantity: -100},
		},
	}
	bF2 := &fake.Broker{
		OrderID: "F2_EXIT",
		Positions: []broker.Position{
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "CNC", Quantity: -100},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{
			masterID: bMaster,
			f1ID:     bF1,
			f2ID:     bF2,
		},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	res, err := svc.SquareOffGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("SquareOffGroup failed: %v", err)
	}

	if res.Status != "completed" {
		t.Errorf("status = %s, want completed", res.Status)
	}
	if res.FollowersAffected != 2 {
		t.Errorf("followersAffected = %d, want 2", res.FollowersAffected)
	}
	if res.PositionsSquaredOff != 3 {
		t.Errorf("positionsSquaredOff = %d (1 master + 2 followers), want 3", res.PositionsSquaredOff)
	}

	if len(bMaster.Calls) != 1 {
		t.Errorf("expected 1 master call, got %d", len(bMaster.Calls))
	}
	if len(bF1.Calls) != 1 {
		t.Errorf("expected 1 f1 call, got %d", len(bF1.Calls))
	}
	if len(bF2.Calls) != 1 {
		t.Errorf("expected 1 f2 call, got %d", len(bF2.Calls))
	}
}

func TestSquareOffGroup_PartialFailureResilience(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	f1ID := uuid.New()
	f2ID := uuid.New()

	store := &fakeSquareOffStore{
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
					{AccountID: f1ID, Enabled: true},
					{AccountID: f2ID, Enabled: true},
				},

			},
		},
	}

	bMaster := &fake.Broker{
		OrderID: "M_EXIT",
		Positions: []broker.Position{
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "CNC", Quantity: -100},
		},
	}
	// F1 fails due to network error
	bF1 := &fake.Broker{
		Err: errors.New("network timeout to broker"),
		Positions: []broker.Position{
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "CNC", Quantity: -100},
		},
	}
	// F2 succeeds
	bF2 := &fake.Broker{
		OrderID: "F2_EXIT",
		Positions: []broker.Position{
			{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "CNC", Quantity: -100},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{
			masterID: bMaster,
			f1ID:     bF1,
			f2ID:     bF2,
		},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	res, err := svc.SquareOffGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("SquareOffGroup unexpected err: %v", err)
	}

	if res.Status != "partial" {
		t.Errorf("status = %s, want partial", res.Status)
	}
	if len(res.Errors) != 1 {
		t.Errorf("expected 1 error, got %d: %v", len(res.Errors), res.Errors)
	}
	// Master and F2 succeeded
	if res.PositionsSquaredOff != 2 {
		t.Errorf("positionsSquaredOff = %d, want 2", res.PositionsSquaredOff)
	}
	if len(bF2.Calls) != 1 {
		t.Errorf("expected F2 to succeed despite F1 failure")
	}
}

func TestSquareOffGroup_SkipsDisabledFollowers(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	enabledFID := uuid.New()
	disabledFID := uuid.New()

	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{
			masterID:    "master",
			enabledFID:  "follower",
			disabledFID: "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			gID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: enabledFID, Enabled: true, Name: "Enabled Follower"},
					{AccountID: disabledFID, Enabled: false, Name: "Disabled Follower"},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			masterID:    {ID: masterID, Role: "master", Active: true},
			enabledFID:  {ID: enabledFID, Role: "follower", Enabled: true},
			disabledFID: {ID: disabledFID, Role: "follower", Enabled: false},
		},
	}

	bMaster := &fake.Broker{
		OrderID: "M_EXIT",
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	bEnabled := &fake.Broker{
		OrderID: "F_EN_EXIT",
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	bDisabled := &fake.Broker{
		OrderID: "F_DIS_EXIT",
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}

	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{
			masterID:    bMaster,
			enabledFID:  bEnabled,
			disabledFID: bDisabled,
		},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	res, err := svc.SquareOffGroup(context.Background(), gID, nil)
	if err != nil {
		t.Fatalf("SquareOffGroup failed: %v", err)
	}

	if res.Status != "completed" {
		t.Errorf("status = %s, want completed", res.Status)
	}
	// FollowersAffected should only count enabled followers
	if res.FollowersAffected != 1 {
		t.Errorf("FollowersAffected = %d, want 1", res.FollowersAffected)
	}
	// Master and enabled follower squared off
	if res.PositionsSquaredOff != 2 {
		t.Errorf("positionsSquaredOff = %d, want 2", res.PositionsSquaredOff)
	}
	// Enabled follower had 1 order
	if len(bEnabled.Calls) != 1 {
		t.Errorf("expected 1 order on enabled follower, got %d", len(bEnabled.Calls))
	}
	// Disabled follower had ZERO orders
	if len(bDisabled.Calls) != 0 {
		t.Errorf("expected 0 orders on disabled follower, got %d", len(bDisabled.Calls))
	}
}

func TestSquareOffAccount_DisabledFollowerRejected(t *testing.T) {
	disabledFID := uuid.New()

	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{
			disabledFID: "follower",
		},
		accounts: map[uuid.UUID]domain.Account{
			disabledFID: {ID: disabledFID, Role: "follower", Enabled: false},
		},
	}

	b := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{disabledFID: b},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	_, err := svc.SquareOffAccount(context.Background(), disabledFID, nil)
	if err == nil {
		t.Fatal("expected error for disabled follower square off, got nil")
	}
	if !errors.Is(err, domain.ErrAccountDisabled) {
		t.Errorf("expected ErrAccountDisabled, got: %v", err)
	}
	if len(b.Calls) != 0 {
		t.Errorf("expected 0 orders placed, got %d", len(b.Calls))
	}
}

func TestSquareOffGroup_ClearsImbalance_WhenFullGroupSquareOffSucceeds(t *testing.T) {
	masterID := uuid.New()
	followerID := uuid.New()
	groupID := uuid.New()

	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{
			masterID:   "master",
			followerID: "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			groupID: {
				GroupID:  groupID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: followerID, Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			masterID:   {ID: masterID, Role: "master", Enabled: true},
			followerID: {ID: followerID, Role: "follower", Enabled: true},
		},
		imbalances: map[uuid.UUID]bool{
			groupID: true, // starts with imbalance
		},
	}

	bMaster := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	bFollower := &fake.Broker{
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	resolver := &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{
			masterID:   bMaster,
			followerID: bFollower,
		},
	}

	svc := squareoff.NewService(store, resolver, nil, nil)

	res, err := svc.SquareOffGroup(context.Background(), groupID, nil)
	if err != nil {
		t.Fatalf("SquareOffGroup failed: %v", err)
	}
	if res.Status != "completed" {
		t.Errorf("expected completed, got %s", res.Status)
	}
	if store.imbalances[groupID] {
		t.Errorf("expected store.imbalances[%s] to be false after full group square off, got true", groupID)
	}
}

func TestSquareOffAccount_MultiSymbol_GeneratesDistinctTags(t *testing.T) {
	followerID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{followerID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			followerID: {ID: followerID, Role: "follower", Enabled: true},
		},
	}
	bFollower := &fake.Broker{
		OrderID: "ORD-SQ-1",
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: -75},
		},
	}
	svc := squareoff.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{followerID: bFollower},
	}, nil, nil)

	res, err := svc.SquareOffAccount(context.Background(), followerID, nil)
	if err != nil {
		t.Fatalf("SquareOffAccount: %v", err)
	}
	if res.PositionsSquaredOff != 2 || len(store.insertedOrders) != 2 {
		t.Fatalf("expected 2 orders, got %d", res.PositionsSquaredOff)
	}
	t0, t1 := store.insertedOrders[0].IdempotencyTag, store.insertedOrders[1].IdempotencyTag
	if t0 == t1 {
		t.Fatalf("expected distinct IdempotencyTags for multi-symbol square-off, both were %q", t0)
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

func TestSquareOffAccount_DuplicateTag_SkipsPlaceOrder(t *testing.T) {
	followerID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{followerID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			followerID: {ID: followerID, Role: "follower", Enabled: true},
		},
		insertErr: domain.ErrDuplicate,
	}
	bFollower := &fake.Broker{
		OrderID:   "ORD-SQ-DUP",
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}},
	}
	svc := squareoff.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{followerID: bFollower},
	}, nil, nil)

	res, err := svc.SquareOffAccount(context.Background(), followerID, nil)
	if err != nil {
		t.Fatalf("SquareOffAccount: %v", err)
	}
	if len(bFollower.Calls) != 0 || res.PositionsSquaredOff != 0 {
		t.Errorf("expected PlaceOrder to be skipped on ErrDuplicate, got %d calls", len(bFollower.Calls))
	}
}

type fakeSyncer struct {
	mu      sync.Mutex
	synced  []uuid.UUID
	syncErr error
	onSync  func(accountID uuid.UUID)
}

func (s *fakeSyncer) SyncAccountPortfolio(_ context.Context, accountID uuid.UUID) error {
	s.mu.Lock()
	s.synced = append(s.synced, accountID)
	cb := s.onSync
	err := s.syncErr
	s.mu.Unlock()
	if cb != nil {
		cb(accountID)
	}
	return err
}

type fakeResolverFunc func(ctx context.Context, accountID uuid.UUID) (broker.Broker, error)

func (f fakeResolverFunc) ResolveBroker(ctx context.Context, accountID uuid.UUID) (broker.Broker, error) {
	return f(ctx, accountID)
}

type placeErrBroker struct {
	*fake.Broker
	placeErr error
}

func (b *placeErrBroker) PlaceOrder(ctx context.Context, variety string, params broker.OrderParams) (broker.OrderResponse, error) {
	if b.placeErr != nil {
		return broker.OrderResponse{}, b.placeErr
	}
	return b.Broker.PlaceOrder(ctx, variety, params)
}

type multiErrBrokerResolver struct {
	brokers map[uuid.UUID]broker.Broker
	errs    map[uuid.UUID]error
}

func (r *multiErrBrokerResolver) ResolveBroker(_ context.Context, accountID uuid.UUID) (broker.Broker, error) {
	if err, ok := r.errs[accountID]; ok {
		return nil, err
	}
	if b, ok := r.brokers[accountID]; ok {
		return b, nil
	}
	return nil, errors.New("broker not found")
}

func TestExitPosition_Follower_LongAndShort_MultiProductIsolation(t *testing.T) {
	fID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", Enabled: true},
		},
	}

	b := &fake.Broker{
		OrderID: "ORD_EXIT_MIS",
		OpenOrders: []broker.Order{
			{OrderID: "LIM_MIS", Tradingsymbol: "RELIANCE", Product: "MIS", Status: "OPEN"},
			{OrderID: "LIM_CNC", Tradingsymbol: "RELIANCE", Product: "CNC", Status: "OPEN"},
			{OrderID: "LIM_NIFTY", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Status: "OPEN"},
		},
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "MIS", Quantity: 15},
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: -75},
		},
	}
	syncer := &fakeSyncer{}
	svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{fID: b}}, syncer, nil)

	res, err := svc.ExitPosition(context.Background(), fID, domain.ExitPositionRequest{
		Instrument: " reliance ",
		Product:    " mis ",
	})
	if err != nil {
		t.Fatalf("ExitPosition failed: %v", err)
	}
	if res.Action != "position_exit" || res.Status != "completed" {
		t.Errorf("got action=%q status=%q, want position_exit/completed", res.Action, res.Status)
	}
	if res.CancelledOrders != 1 || res.PositionsSquaredOff != 1 {
		t.Errorf("got cancelled=%d squared=%d, want 1/1", res.CancelledOrders, res.PositionsSquaredOff)
	}
	if len(b.CancelCalls) != 1 || b.CancelCalls[0] != "LIM_MIS" {
		t.Errorf("expected only LIM_MIS cancelled, got %v", b.CancelCalls)
	}
	if len(b.Calls) != 1 {
		t.Fatalf("expected 1 order placed, got %d", len(b.Calls))
	}
	if b.Calls[0].Tradingsymbol != "RELIANCE" || b.Calls[0].Product != "MIS" || b.Calls[0].TransactionType != "SELL" || b.Calls[0].Quantity != 15 || b.Calls[0].OrderType != "MARKET" {
		t.Errorf("unexpected order params: %+v", b.Calls[0])
	}
	if !strings.HasPrefix(b.Calls[0].Tag, domain.SquareOffTagPrefix) {
		t.Errorf("expected sqoff tag prefix, got %q", b.Calls[0].Tag)
	}
	if len(syncer.synced) != 1 || syncer.synced[0] != fID {
		t.Errorf("expected SyncAccountPortfolio called for %s, got %v", fID, syncer.synced)
	}

	// Short position exit -> BUY
	b2 := &fake.Broker{
		OrderID: "ORD_EXIT_SHORT",
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: -75},
		},
	}
	svc2 := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{fID: b2}}, syncer, nil)
	res2, err := svc2.ExitPosition(context.Background(), fID, domain.ExitPositionRequest{
		Instrument: "NIFTY26OCTFUT",
		Product:    "NRML",
	})
	if err != nil {
		t.Fatalf("ExitPosition short failed: %v", err)
	}
	if res2.PositionsSquaredOff != 1 || len(b2.Calls) != 1 || b2.Calls[0].TransactionType != "BUY" || b2.Calls[0].Quantity != 75 {
		t.Errorf("expected BUY 75 for short position, got res=%+v calls=%+v", res2, b2.Calls)
	}
}

func TestExitPosition_DisabledFollower_Allowed(t *testing.T) {
	fID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", Enabled: false},
		},
	}
	b := &fake.Broker{
		OrderID:   "ORD_DIS_EXIT",
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}},
	}
	svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{fID: b}}, nil, nil)

	res, err := svc.ExitPosition(context.Background(), fID, domain.ExitPositionRequest{
		Instrument: "RELIANCE",
		Product:    "CNC",
	})
	if err != nil {
		t.Fatalf("expected disabled follower manual exit to succeed, got %v", err)
	}
	if res.Status != "completed" || res.PositionsSquaredOff != 1 || len(b.Calls) != 1 {
		t.Errorf("unexpected result: %+v calls=%d", res, len(b.Calls))
	}
}

func TestExitPosition_Master_CascadesToEnabledFollowers_SkipsDisabled_BrokerAgnosticProducts(t *testing.T) {
	gID := uuid.New()
	masterID := uuid.New()
	fEnabledID := uuid.New()
	fDisabledID := uuid.New()

	twoX := decimal.NewFromFloat(2.0)
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{
			masterID:    "master",
			fEnabledID:  "follower",
			fDisabledID: "follower",
		},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			masterID: {
				GroupID:  gID,
				MasterID: masterID,
				Followers: []domain.GroupFollower{
					{AccountID: fEnabledID, Enabled: true, Name: "Enabled"},
					{AccountID: fDisabledID, Enabled: false, Name: "Disabled"},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			masterID:    {ID: masterID, Role: "master", Active: true, Enabled: true},
			fEnabledID:  {ID: fEnabledID, Role: "follower", Enabled: true, CloneFactor: &twoX},
			fDisabledID: {ID: fDisabledID, Role: "follower", Enabled: false},
		},
		lotSizes: map[string]int{
			"NFO:NIFTY26OCTFUT": 75,
		},
		imbalances: map[uuid.UUID]bool{
			gID: true,
		},
	}

	// Master on Dhan uses MARGIN / INTRADAY; Follower on Kite uses NRML / MIS
	bMaster := &fake.Broker{
		OrderID: "M_ORD",
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "MARGIN", Quantity: 75},
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "INTRADAY", Quantity: 10},
		},
	}
	bEnabled := &fake.Broker{
		OrderID: "F_EN_ORD",
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 150},
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "MIS", Quantity: 20},
		},
	}
	bDisabled := &fake.Broker{
		OrderID: "F_DIS_ORD",
		Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75},
		},
	}

	syncer := &fakeSyncer{}
	svc := squareoff.NewService(store, &fakeResolver{
		brokers: map[uuid.UUID]*fake.Broker{
			masterID:    bMaster,
			fEnabledID:  bEnabled,
			fDisabledID: bDisabled,
		},
	}, syncer, nil)

	res, err := svc.ExitPosition(context.Background(), masterID, domain.ExitPositionRequest{
		Instrument: "NIFTY26OCTFUT",
		Product:    "MARGIN",
	})
	if err != nil {
		t.Fatalf("Master ExitPosition failed: %v", err)
	}
	if res.Action != "position_exit" || res.Status != "completed" {
		t.Errorf("got action=%q status=%q, want position_exit/completed", res.Action, res.Status)
	}
	if res.GroupID == nil || *res.GroupID != gID {
		t.Errorf("expected GroupID %s, got %v", gID, res.GroupID)
	}
	if res.FollowersAffected != 1 || res.PositionsSquaredOff != 2 {
		t.Errorf("got followersAffected=%d squared=%d, want 1/2", res.FollowersAffected, res.PositionsSquaredOff)
	}
	if len(bMaster.Calls) != 1 || bMaster.Calls[0].Product != "MARGIN" || bMaster.Calls[0].Quantity != 75 {
		t.Errorf("unexpected master calls: %+v", bMaster.Calls)
	}
	if len(bEnabled.Calls) != 1 || bEnabled.Calls[0].Product != "NRML" || bEnabled.Calls[0].Quantity != 150 {
		t.Errorf("unexpected enabled follower calls: %+v", bEnabled.Calls)
	}
	if len(bDisabled.Calls) != 0 {
		t.Errorf("expected disabled follower untouched, got %+v", bDisabled.Calls)
	}
	// Single-position exit must NOT clear group imbalance flag
	if !store.imbalances[gID] {
		t.Errorf("expected group imbalance flag to remain true after single-position exit")
	}
}

func TestExitPosition_Validation_NotFound_And_ErrorPreservation(t *testing.T) {
	fID := uuid.New()
	missingID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", Enabled: true},
		},
	}
	svc := squareoff.NewService(store, &multiErrBrokerResolver{}, nil, nil)

	// 1. Missing instrument or product -> ErrInvalidInput
	for _, req := range []domain.ExitPositionRequest{
		{Instrument: "", Product: "CNC"},
		{Instrument: "  ", Product: "CNC"},
		{Instrument: "RELIANCE", Product: ""},
		{Instrument: "RELIANCE", Product: "  "},
	} {
		_, err := svc.ExitPosition(context.Background(), fID, req)
		if !errors.Is(err, domain.ErrInvalidInput) {
			t.Errorf("req %+v: expected ErrInvalidInput, got %v", req, err)
		}
	}

	// 2. Account not found -> ErrNotFound
	_, err := svc.ExitPosition(context.Background(), missingID, domain.ExitPositionRequest{
		Instrument: "RELIANCE",
		Product:    "CNC",
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}

	// 3. Preserve ErrUnproxiedNotAllowed, ErrIPRequired, ErrAuthExpired, ErrBrokerUnreachable, and raw internal error
	cases := []struct {
		name      string
		brokerErr error
		wantIs    error
		wantNotIs error
	}{
		{"unproxied", domain.ErrUnproxiedNotAllowed, domain.ErrUnproxiedNotAllowed, domain.ErrBrokerUnreachable},
		{"ip_required", domain.ErrIPRequired, domain.ErrIPRequired, domain.ErrBrokerUnreachable},
		{"auth_expired_sentinel", domain.ErrAuthExpired, domain.ErrAuthExpired, domain.ErrBrokerUnreachable},
		{"auth_expired_kite_str", errors.New("TokenException: invalid token"), domain.ErrAuthExpired, domain.ErrBrokerUnreachable},
		{"network_timeout", errors.New("dial tcp: network timeout"), domain.ErrBrokerUnreachable, nil},
		{"unknown_internal_err", errors.New("unexpected db decode failure"), nil, domain.ErrBrokerUnreachable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &multiErrBrokerResolver{
				errs: map[uuid.UUID]error{fID: tc.brokerErr},
			}
			s := squareoff.NewService(store, r, nil, nil)
			_, err := s.ExitPosition(context.Background(), fID, domain.ExitPositionRequest{
				Instrument: "RELIANCE",
				Product:    "CNC",
			})
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("expected errors.Is(%v), got %v", tc.wantIs, err)
			}
			if tc.wantNotIs != nil && errors.Is(err, tc.wantNotIs) {
				t.Errorf("did NOT expect errors.Is(%v), got %v", tc.wantNotIs, err)
			}
		})
	}
}

func TestExitPosition_Edge_AlreadyEmpty_MultiExchange_AuthRetry_PartialCascade(t *testing.T) {
	fID := uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{fID: "follower"},
		accounts: map[uuid.UUID]domain.Account{
			fID: {ID: fID, Role: "follower", Enabled: true},
		},
	}

	// 1. Empty / already closed position -> status "empty" + portfolio synced
	bEmpty := &fake.Broker{
		Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 0}},
	}
	syncer := &fakeSyncer{}
	svcEmpty := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{fID: bEmpty}}, syncer, nil)
	resEmpty, err := svcEmpty.ExitPosition(context.Background(), fID, domain.ExitPositionRequest{
		Instrument: "RELIANCE",
		Product:    "CNC",
	})
	if err != nil {
		t.Fatalf("empty exit failed: %v", err)
	}
	if resEmpty.Status != "empty" || resEmpty.PositionsSquaredOff != 0 {
		t.Errorf("expected status=empty, squared=0; got %+v", resEmpty)
	}
	if len(syncer.synced) != 1 {
		t.Errorf("expected sync on empty exit, got %d", len(syncer.synced))
	}

	// 2. Multi-exchange same (instrument, product) -> exits both
	bMulti := &fake.Broker{
		OrderID: "ORD_MULTI",
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
			{Exchange: "BSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 5},
		},
	}
	svcMulti := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{fID: bMulti}}, nil, nil)
	resMulti, err := svcMulti.ExitPosition(context.Background(), fID, domain.ExitPositionRequest{
		Instrument: "RELIANCE",
		Product:    "CNC",
	})
	if err != nil || resMulti.PositionsSquaredOff != 2 || len(bMulti.Calls) != 2 {
		t.Fatalf("expected 2 multi-exchange exits, got res=%+v calls=%d err=%v", resMulti, len(bMulti.Calls), err)
	}

	// 3. Auth expired on first GetPositions -> sync refreshes broker -> cancels open orders + exits
	expiredBroker := &fake.Broker{
		Err: errors.New("TokenException: invalid token"),
	}
	refreshedBroker := &fake.Broker{
		OrderID: "ORD_REFRESHED",
		OpenOrders: []broker.Order{
			{OrderID: "LIM_1", Tradingsymbol: "RELIANCE", Product: "", Status: "OPEN"}, // empty product fallback
		},
		Positions: []broker.Position{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10},
		},
	}
	var currentBroker *fake.Broker = expiredBroker
	authSyncer := &fakeSyncer{
		onSync: func(_ uuid.UUID) {
			currentBroker = refreshedBroker
		},
	}
	svcAuth := squareoff.NewService(store, fakeResolverFunc(func(_ context.Context, _ uuid.UUID) (broker.Broker, error) {
		return currentBroker, nil
	}), authSyncer, nil)
	resAuth, err := svcAuth.ExitPosition(context.Background(), fID, domain.ExitPositionRequest{
		Instrument: "RELIANCE",
		Product:    "CNC",
	})
	if err != nil {
		t.Fatalf("auth-retry exit failed: %v", err)
	}
	if resAuth.CancelledOrders != 1 || resAuth.PositionsSquaredOff != 1 || len(refreshedBroker.Calls) != 1 {
		t.Errorf("expected 1 cancel + 1 exit after token refresh, got res=%+v calls=%d", resAuth, len(refreshedBroker.Calls))
	}

	// 4. Master cascade partial failure (master succeeds, f1 RMS error, f2 succeeds)
	gID := uuid.New()
	mID, f1ID, f2ID := uuid.New(), uuid.New(), uuid.New()
	cascadeStore := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{mID: "master", f1ID: "follower", f2ID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			mID: {
				GroupID:  gID,
				MasterID: mID,
				Followers: []domain.GroupFollower{
					{AccountID: f1ID, Enabled: true},
					{AccountID: f2ID, Enabled: true},
				},
			},
		},
		accounts: map[uuid.UUID]domain.Account{
			mID:  {ID: mID, Role: "master", Active: true, Enabled: true},
			f1ID: {ID: f1ID, Role: "follower", Enabled: true},
			f2ID: {ID: f2ID, Role: "follower", Enabled: true},
		},
	}
	bM := &fake.Broker{OrderID: "M_OK", Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}}
	bF1 := &placeErrBroker{
		Broker:   &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}},
		placeErr: errors.New("insufficient margin"),
	}
	bF2 := &fake.Broker{OrderID: "F2_OK", Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}}
	svcPartial := squareoff.NewService(cascadeStore, &multiErrBrokerResolver{
		brokers: map[uuid.UUID]broker.Broker{mID: bM, f1ID: bF1, f2ID: bF2},
	}, nil, nil)
	resPartial, err := svcPartial.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{
		Instrument: "RELIANCE",
		Product:    "CNC",
	})
	if err != nil {
		t.Fatalf("partial cascade should not return top-level error, got %v", err)
	}
	if resPartial.Status != "partial" || resPartial.PositionsSquaredOff != 2 || len(resPartial.Errors) != 1 {
		t.Errorf("expected partial status with 2 placed and 1 error, got %+v", resPartial)
	}
	if len(cascadeStore.failedOrders) != 1 {
		t.Errorf("expected failed follower order persisted, got %+v", cascadeStore.failedOrders)
	}
}

func TestExitPosition_ModelB_CloneFactor_Cap_And_EdgeCases(t *testing.T) {
	dec := func(v float64) *decimal.Decimal {
		d := decimal.NewFromFloat(v)
		return &d
	}
	intPtr := func(v int) *int { return &v }

	t.Run("half_clone_factor_scales_down_and_preserves_extra_manual_lots", func(t *testing.T) {
		gID, mID, fHalfID, fManualID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles: map[uuid.UUID]string{mID: "master", fHalfID: "follower", fManualID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{
				mID: {
					GroupID:  gID,
					MasterID: mID,
					Followers: []domain.GroupFollower{
						{AccountID: fHalfID, Enabled: true},
						{AccountID: fManualID, Enabled: true},
					},
				},
			},
			accounts: map[uuid.UUID]domain.Account{
				mID:       {ID: mID, Role: "master", Active: true, Enabled: true},
				fHalfID:   {ID: fHalfID, Role: "follower", Enabled: true, CloneFactor: dec(0.5)},
				fManualID: {ID: fManualID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
			},
			lotSizes: map[string]int{"NFO:NIFTY26OCTFUT": 75},
		}

		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 150}}}
		bHalf := &fake.Broker{OrderID: "F1", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75}}}
		bManual := &fake.Broker{OrderID: "F2", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 225}}}

		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{mID: bM, fHalfID: bHalf, fManualID: bManual}}, nil, nil)
		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "NIFTY26OCTFUT", Product: "NRML"})
		if err != nil {
			t.Fatalf("ExitPosition: %v", err)
		}
		if res.Status != "completed" || res.PositionsSquaredOff != 3 {
			t.Fatalf("got status=%s squared=%d, want completed/3", res.Status, res.PositionsSquaredOff)
		}
		if len(bHalf.Calls) != 1 || bHalf.Calls[0].Quantity != 75 || bHalf.Calls[0].TransactionType != "SELL" {
			t.Errorf("expected 0.5x follower to sell 75, got %+v", bHalf.Calls)
		}
		if len(bManual.Calls) != 1 || bManual.Calls[0].Quantity != 150 || bManual.Calls[0].TransactionType != "SELL" {
			t.Errorf("expected 1.0x follower with 225 to sell 150 (leaving +75 manual), got %+v", bManual.Calls)
		}
	})

	t.Run("max_qty_per_order_caps_exit", func(t *testing.T) {
		gID, mID, fID := uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles:       map[uuid.UUID]string{mID: "master", fID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{mID: {GroupID: gID, MasterID: mID, Followers: []domain.GroupFollower{{AccountID: fID, Enabled: true}}}},
			accounts: map[uuid.UUID]domain.Account{
				mID: {ID: mID, Role: "master", Active: true, Enabled: true},
				fID: {ID: fID, Role: "follower", Enabled: true, CloneFactor: dec(2.0), MaxQtyPerOrder: intPtr(150)},
			},
			lotSizes: map[string]int{"NFO:NIFTY26OCTFUT": 75},
		}
		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 150}}}
		bF := &fake.Broker{OrderID: "F1", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 300}}}
		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{mID: bM, fID: bF}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "NIFTY26OCTFUT", Product: "NRML"})
		if err != nil || res.Status != "completed" {
			t.Fatalf("ExitPosition failed: %v %+v", err, res)
		}
		if len(bF.Calls) != 1 || bF.Calls[0].Quantity != 150 {
			t.Errorf("expected max_qty_per_order cap to 150, got %+v", bF.Calls)
		}
	})

	t.Run("caps_at_live_qty_skips_flat_and_opposite_and_below_one_lot", func(t *testing.T) {
		gID, mID := uuid.New(), uuid.New()
		fPartialID, fFlatID, fOppID, fBelowLotID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles: map[uuid.UUID]string{mID: "master", fPartialID: "follower", fFlatID: "follower", fOppID: "follower", fBelowLotID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{
				mID: {
					GroupID:  gID,
					MasterID: mID,
					Followers: []domain.GroupFollower{
						{AccountID: fPartialID, Enabled: true},
						{AccountID: fFlatID, Enabled: true},
						{AccountID: fOppID, Enabled: true},
						{AccountID: fBelowLotID, Enabled: true},
					},
				},
			},
			accounts: map[uuid.UUID]domain.Account{
				mID:         {ID: mID, Role: "master", Active: true, Enabled: true},
				fPartialID:  {ID: fPartialID, Role: "follower", Enabled: true, CloneFactor: dec(2.0)},
				fFlatID:     {ID: fFlatID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
				fOppID:      {ID: fOppID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
				fBelowLotID: {ID: fBelowLotID, Role: "follower", Enabled: true, CloneFactor: dec(0.5)},
			},
			lotSizes: map[string]int{"NFO:NIFTY26OCTFUT": 75},
		}
		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75}}}
		bPartial := &fake.Broker{OrderID: "FP", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75}}}
		bFlat := &fake.Broker{OrderID: "FF", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 0}}}
		bOpp := &fake.Broker{OrderID: "FO", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: -75}}}
		bBelow := &fake.Broker{OrderID: "FB", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", Product: "NRML", Quantity: 75}}}

		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{
			mID: bM, fPartialID: bPartial, fFlatID: bFlat, fOppID: bOpp, fBelowLotID: bBelow,
		}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "NIFTY26OCTFUT", Product: "NRML"})
		if err != nil {
			t.Fatalf("ExitPosition: %v", err)
		}
		// Master (75) + fPartial (capped from 150 -> 75) = 2 orders; flat/opp/below-lot skipped
		if res.PositionsSquaredOff != 2 {
			t.Errorf("expected 2 orders (master + capped partial), got %d: %+v", res.PositionsSquaredOff, res.Orders)
		}
		if len(bPartial.Calls) != 1 || bPartial.Calls[0].Quantity != 75 {
			t.Errorf("expected fPartial capped at 75, got %+v", bPartial.Calls)
		}
		if len(bFlat.Calls) != 0 {
			t.Errorf("expected flat follower skipped, got %+v", bFlat.Calls)
		}
		if len(bOpp.Calls) != 0 {
			t.Errorf("expected opposite-direction follower skipped, got %+v", bOpp.Calls)
		}
		if len(bBelow.Calls) != 0 {
			t.Errorf("expected below-one-lot follower skipped, got %+v", bBelow.Calls)
		}
	})

	t.Run("short_master_with_2x_follower_places_scaled_buy", func(t *testing.T) {
		gID, mID, fID := uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles:       map[uuid.UUID]string{mID: "master", fID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{mID: {GroupID: gID, MasterID: mID, Followers: []domain.GroupFollower{{AccountID: fID, Enabled: true}}}},
			accounts: map[uuid.UUID]domain.Account{
				mID: {ID: mID, Role: "master", Active: true, Enabled: true},
				fID: {ID: fID, Role: "follower", Enabled: true, CloneFactor: dec(2.0)},
			},
			lotSizes: map[string]int{"MCX:CRUDEOIL17SEP26C10600": 100},
		}
		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "NRML", Quantity: -100}}}
		bF := &fake.Broker{OrderID: "F1", Positions: []broker.Position{{Exchange: "MCX", Tradingsymbol: "CRUDEOIL17SEP26C10600", Product: "NRML", Quantity: -200}}}
		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{mID: bM, fID: bF}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "CRUDEOIL17SEP26C10600", Product: "NRML"})
		if err != nil || res.PositionsSquaredOff != 2 {
			t.Fatalf("ExitPosition short failed: %v %+v", err, res)
		}
		if len(bF.Calls) != 1 || bF.Calls[0].TransactionType != "BUY" || bF.Calls[0].Quantity != 200 {
			t.Errorf("expected BUY 200 on 2x short follower, got %+v", bF.Calls)
		}
	})

	t.Run("master_place_order_failure_does_not_exit_followers", func(t *testing.T) {
		gID, mID, fID := uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles:       map[uuid.UUID]string{mID: "master", fID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{mID: {GroupID: gID, MasterID: mID, Followers: []domain.GroupFollower{{AccountID: fID, Enabled: true}}}},
			accounts: map[uuid.UUID]domain.Account{
				mID: {ID: mID, Role: "master", Active: true, Enabled: true},
				fID: {ID: fID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
			},
		}
		bM := &placeErrBroker{
			Broker:   &fake.Broker{Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "MIS", Quantity: 10}}},
			placeErr: errors.New("master rms reject"),
		}
		bF := &fake.Broker{OrderID: "F1", Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "MIS", Quantity: 10}}}
		svc := squareoff.NewService(store, &multiErrBrokerResolver{brokers: map[uuid.UUID]broker.Broker{mID: bM, fID: bF}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "RELIANCE", Product: "MIS"})
		if err != nil {
			t.Fatalf("expected partial result, got err=%v", err)
		}
		if res.Status != "partial" || len(res.Errors) != 1 || len(bF.Calls) != 0 {
			t.Errorf("expected follower untouched when master fails, got res=%+v fCalls=%d", res, len(bF.Calls))
		}
	})
}

func TestExitPosition_CrossBrokerSymbolMatching(t *testing.T) {
	dec := func(v float64) *decimal.Decimal {
		d := decimal.NewFromFloat(v)
		return &d
	}
	t.Run("positive_equity_angelone_master_exits_kite_and_dhan_followers_with_open_orders", func(t *testing.T) {
		gID, mID, fKiteID, fDhanID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles: map[uuid.UUID]string{mID: "master", fKiteID: "follower", fDhanID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{
				mID: {
					GroupID:  gID,
					MasterID: mID,
					Followers: []domain.GroupFollower{
						{AccountID: fKiteID, Enabled: true},
						{AccountID: fDhanID, Enabled: true},
					},
				},
			},
			accounts: map[uuid.UUID]domain.Account{
				mID:     {ID: mID, Role: "master", Active: true, Enabled: true},
				fKiteID: {ID: fKiteID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
				fDhanID: {ID: fDhanID, Role: "follower", Enabled: true, CloneFactor: dec(0.5)},
			},
		}

		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "SBIN-EQ", Product: "CNC", Quantity: 10}}}
		bKite := &fake.Broker{
			OrderID:    "FK1",
			OpenOrders: []broker.Order{{OrderID: "OPEN-1", Exchange: "NSE", Tradingsymbol: "SBIN", Product: "CNC"}},
			Positions:  []broker.Position{{Exchange: "NSE", Tradingsymbol: "SBIN", Product: "CNC", Quantity: 10}},
		}
		bDhan := &fake.Broker{
			OrderID:   "FD1",
			Positions: []broker.Position{{Exchange: "NSE_EQ", Tradingsymbol: "SBIN", Product: "CNC", Quantity: 10}},
		}

		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{
			mID: bM, fKiteID: bKite, fDhanID: bDhan,
		}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "SBIN-EQ", Product: "CNC"})
		if err != nil {
			t.Fatalf("ExitPosition equity cross-broker: %v", err)
		}
		if res.PositionsSquaredOff != 3 {
			t.Fatalf("PositionsSquaredOff = %d, want 3 (master + 2 followers): %+v", res.PositionsSquaredOff, res.Orders)
		}
		if res.CancelledOrders != 1 {
			t.Errorf("CancelledOrders = %d, want 1 (Kite open SBIN order)", res.CancelledOrders)
		}
		if len(bKite.Calls) != 1 || bKite.Calls[0].Tradingsymbol != "SBIN" || bKite.Calls[0].Quantity != 10 {
			t.Errorf("unexpected Kite exit calls: %+v", bKite.Calls)
		}
		if len(bDhan.Calls) != 1 || bDhan.Calls[0].Tradingsymbol != "SBIN" || bDhan.Calls[0].Quantity != 5 {
			t.Errorf("unexpected Dhan exit calls (want 5 for 0.5x cloneFactor): %+v", bDhan.Calls)
		}
	})

	t.Run("positive_weekly_fo_angelone_master_exits_kite_and_dhan_followers", func(t *testing.T) {
		gID, mID, fKiteID, fDhanID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles: map[uuid.UUID]string{mID: "master", fKiteID: "follower", fDhanID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{
				mID: {
					GroupID:  gID,
					MasterID: mID,
					Followers: []domain.GroupFollower{
						{AccountID: fKiteID, Enabled: true},
						{AccountID: fDhanID, Enabled: true},
					},
				},
			},
			accounts: map[uuid.UUID]domain.Account{
				mID:     {ID: mID, Role: "master", Active: true, Enabled: true},
				fKiteID: {ID: fKiteID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
				fDhanID: {ID: fDhanID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
			},
			lotSizes: map[string]int{"NFO:NIFTY03NOV2621000PE": 65},
		}

		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY03NOV2621000PE", Product: "NRML", Quantity: 130}}}
		bKite := &fake.Broker{OrderID: "FK1", Positions: []broker.Position{{Exchange: "NFO", Tradingsymbol: "NIFTY26N0321000PE", Product: "NRML", Quantity: 130}}}
		bDhan := &fake.Broker{OrderID: "FD1", Positions: []broker.Position{{Exchange: "NSE_FNO", Tradingsymbol: "NIFTY-03Nov2026-21000-PE", Product: "MARGIN", Quantity: 130}}}

		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{
			mID: bM, fKiteID: bKite, fDhanID: bDhan,
		}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "NIFTY03NOV2621000PE", Product: "NRML"})
		if err != nil {
			t.Fatalf("ExitPosition weekly FO cross-broker: %v", err)
		}
		if res.PositionsSquaredOff != 3 {
			t.Fatalf("PositionsSquaredOff = %d, want 3: %+v", res.PositionsSquaredOff, res.Orders)
		}
	})

	t.Run("positive_monthly_dayless_kite_matches_dated_dhan_and_mcx_aliases", func(t *testing.T) {
		gID, mID, fDhanID := uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles: map[uuid.UUID]string{mID: "master", fDhanID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{
				mID: {GroupID: gID, MasterID: mID, Followers: []domain.GroupFollower{{AccountID: fDhanID, Enabled: true}}},
			},
			accounts: map[uuid.UUID]domain.Account{
				mID:     {ID: mID, Role: "master", Active: true, Enabled: true},
				fDhanID: {ID: fDhanID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
			},
			lotSizes: map[string]int{"MCX:CRUDEOIL26NOV5000PE": 100},
		}

		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "MCX", Tradingsymbol: "CRUDEOIL26NOV5000PE", Product: "NRML", Quantity: 100}}}
		bDhan := &fake.Broker{OrderID: "FD1", Positions: []broker.Position{{Exchange: "MCX_COMM", Tradingsymbol: "CRUDEOIL-17Nov2026-5000-PE", Product: "MARGIN", Quantity: 100}}}

		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{mID: bM, fDhanID: bDhan}}, nil, nil)
		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "CRUDEOIL26NOV5000PE", Product: "NRML"})
		if err != nil || res.PositionsSquaredOff != 2 {
			t.Fatalf("expected 2 positions closed for MCX monthly dayless<->dated, err=%v res=%+v", err, res)
		}
	})

	t.Run("negative_different_weekly_expiry_same_month_and_bse_exchange_and_product_not_exited", func(t *testing.T) {
		gID, mID, fID := uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles: map[uuid.UUID]string{mID: "master", fID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{
				mID: {GroupID: gID, MasterID: mID, Followers: []domain.GroupFollower{{AccountID: fID, Enabled: true}}},
			},
			accounts: map[uuid.UUID]domain.Account{
				mID: {ID: mID, Role: "master", Active: true, Enabled: true},
				fID: {ID: fID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
			},
			lotSizes: map[string]int{"NFO:NIFTY03NOV2621000PE": 65},
		}

		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY03NOV2621000PE", Product: "NRML", Quantity: 65},
		}}
		bF := &fake.Broker{OrderID: "F1", Positions: []broker.Position{
			{Exchange: "NFO", Tradingsymbol: "NIFTY26N1021000PE", Product: "NRML", Quantity: 65},   // different week in Nov!
			{Exchange: "NFO", Tradingsymbol: "NIFTY26N0321000PE", Product: "MIS", Quantity: 65},    // different product!
			{Exchange: "NFO", Tradingsymbol: "NIFTY26N0321000PE", Product: "NRML", Quantity: -65},  // opposite direction!
			{Exchange: "NFO", Tradingsymbol: "NIFTY26N0321000PE", Product: "NRML", Quantity: 65},   // ONLY this matches!
		}}
		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{mID: bM, fID: bF}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "NIFTY03NOV2621000PE", Product: "NRML"})
		if err != nil {
			t.Fatalf("ExitPosition: %v", err)
		}
		if res.PositionsSquaredOff != 2 || len(bF.Calls) != 1 || bF.Calls[0].Product != "NRML" || bF.Calls[0].TransactionType != "SELL" {
			t.Errorf("expected only matching same-week NRML long closed, got squared=%d calls=%+v", res.PositionsSquaredOff, bF.Calls)
		}
	})

	t.Run("negative_nse_equity_master_does_not_exit_bse_equity_follower", func(t *testing.T) {
		gID, mID, fID := uuid.New(), uuid.New(), uuid.New()
		store := &fakeSquareOffStore{
			roles: map[uuid.UUID]string{mID: "master", fID: "follower"},
			groupDetail: map[uuid.UUID]domain.GroupDetail{
				mID: {GroupID: gID, MasterID: mID, Followers: []domain.GroupFollower{{AccountID: fID, Enabled: true}}},
			},
			accounts: map[uuid.UUID]domain.Account{
				mID: {ID: mID, Role: "master", Active: true, Enabled: true},
				fID: {ID: fID, Role: "follower", Enabled: true, CloneFactor: dec(1.0)},
			},
		}

		bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "SBIN-EQ", Product: "CNC", Quantity: 5}}}
		bF := &fake.Broker{OrderID: "F1", Positions: []broker.Position{{Exchange: "BSE", Tradingsymbol: "SBIN", Product: "CNC", Quantity: 5}}}
		svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{mID: bM, fID: bF}}, nil, nil)

		res, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "SBIN-EQ", Product: "CNC"})
		if err != nil {
			t.Fatalf("ExitPosition: %v", err)
		}
		if res.PositionsSquaredOff != 1 || len(bF.Calls) != 0 {
			t.Errorf("expected BSE SBIN untouched when NSE SBIN-EQ exited, got squared=%d calls=%+v", res.PositionsSquaredOff, bF.Calls)
		}
	})
}

func TestExitPosition_FollowerAccountsError_AbortsBeforeTrading(t *testing.T) {
	gID, mID, fID := uuid.New(), uuid.New(), uuid.New()
	store := &fakeSquareOffStore{
		roles: map[uuid.UUID]string{mID: "master", fID: "follower"},
		groupDetail: map[uuid.UUID]domain.GroupDetail{
			mID: {GroupID: gID, MasterID: mID, Followers: []domain.GroupFollower{{AccountID: fID, Enabled: true}}},
		},
		accounts: map[uuid.UUID]domain.Account{
			mID: {ID: mID, Role: "master", Active: true, Enabled: true},
		},
		accountsErr: errors.New("db connection lost"),
	}
	bM := &fake.Broker{OrderID: "M1", Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}}
	bF := &fake.Broker{OrderID: "F1", Positions: []broker.Position{{Exchange: "NSE", Tradingsymbol: "RELIANCE", Product: "CNC", Quantity: 10}}}
	svc := squareoff.NewService(store, &fakeResolver{brokers: map[uuid.UUID]*fake.Broker{mID: bM, fID: bF}}, nil, nil)

	_, err := svc.ExitPosition(context.Background(), mID, domain.ExitPositionRequest{Instrument: "RELIANCE", Product: "CNC"})
	if err == nil || !strings.Contains(err.Error(), "load follower accounts") {
		t.Fatalf("expected load follower accounts error, got %v", err)
	}
	if len(bM.Calls) != 0 || len(bF.Calls) != 0 {
		t.Errorf("expected zero broker calls when follower accounts load fails, got master=%d follower=%d", len(bM.Calls), len(bF.Calls))
	}
}


