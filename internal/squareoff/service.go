package squareoff

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"envoytrade/internal/broker"
	"envoytrade/internal/domain"
	"envoytrade/internal/instrument"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// Store declares persistence dependencies needed by SquareOff service (PLAN.md §1 seam rule).
type Store interface {
	AccountRole(ctx context.Context, id uuid.UUID) (string, error)
	GroupDetail(ctx context.Context, groupID uuid.UUID) (domain.GroupDetail, error)
	Accounts(ctx context.Context, ids []uuid.UUID) ([]domain.Account, error)
	InstrumentLotSize(ctx context.Context, exchange, tradingsymbol string) (int, error)
	AppendOrderEvent(ctx context.Context, ev domain.OrderEvent) error
	InsertFollowerOrder(ctx context.Context, o domain.FollowerOrder) (int64, error)
	UpdateFollowerOrderPlaced(ctx context.Context, id int64, brokerOrderID string, placedQty int) error
	UpdateFollowerOrderFailed(ctx context.Context, id int64, terminalStatus string, errMsg string) error
	SetGroupImbalance(ctx context.Context, groupID uuid.UUID, hasImbalance bool) error
}


// BrokerResolver resolves the broker.Broker instance for a given account.
type BrokerResolver interface {
	ResolveBroker(ctx context.Context, accountID uuid.UUID) (broker.Broker, error)
}

// PortfolioSyncer updates local database portfolio records after execution.
type PortfolioSyncer interface {
	SyncAccountPortfolio(ctx context.Context, accountID uuid.UUID) error
}

// Service coordinates position square-off across groups and individual accounts.
type Service struct {
	store    Store
	resolver BrokerResolver
	syncer   PortfolioSyncer
	logger   *slog.Logger
}

// NewService constructs a new SquareOff Service.
func NewService(store Store, resolver BrokerResolver, syncer PortfolioSyncer, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:    store,
		resolver: resolver,
		syncer:   syncer,
		logger:   logger.With("component", "squareoff"),
	}
}

func (s *Service) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

func matchSymbol(symbol string, selectedSymbols []string) bool {
	if len(selectedSymbols) == 0 {
		return true
	}
	for _, s := range selectedSymbols {
		if strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(symbol)) {
			return true
		}
	}
	return false
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "tokenexception") ||
		strings.Contains(msg, "incorrect `api_key` or `access_token`") ||
		strings.Contains(msg, "incorrect api_key or access_token") ||
		strings.Contains(msg, "invalid token")
}

func isBrokerUnreachableError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "502") ||
		strings.Contains(msg, "503") ||
		strings.Contains(msg, "504") ||
		strings.Contains(msg, "network") ||
		strings.Contains(msg, "proxy") ||
		strings.Contains(msg, "tunnel") ||
		strings.Contains(msg, "unreachable")
}

func wrapBrokerError(prefix string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, domain.ErrInvalidInput),
		errors.Is(err, domain.ErrAccountDisabled),
		errors.Is(err, domain.ErrUnproxiedNotAllowed),
		errors.Is(err, domain.ErrIPRequired),
		errors.Is(err, domain.ErrAuthExpired),
		errors.Is(err, domain.ErrNotFound),
		errors.Is(err, domain.ErrBrokerUnreachable):
		return fmt.Errorf("%s: %w", prefix, err)
	case isAuthError(err):
		return fmt.Errorf("%s: %w (%v)", prefix, domain.ErrAuthExpired, err)
	case isBrokerUnreachableError(err):
		return fmt.Errorf("%s: %w (%v)", prefix, domain.ErrBrokerUnreachable, err)
	default:
		return fmt.Errorf("%s: %w", prefix, err)
	}
}

func normalizeProduct(product string) string {
	switch strings.ToUpper(strings.TrimSpace(product)) {
	case "MIS", "INTRADAY":
		return "INTRADAY"
	case "NRML", "MARGIN":
		return "MARGIN"
	default:
		return strings.ToUpper(strings.TrimSpace(product))
	}
}

func canonicalSquareOffExchange(ex string) string {
	switch strings.ToUpper(strings.TrimSpace(ex)) {
	case "NSE_EQ", "NSE_CM":
		return "NSE"
	case "BSE_EQ", "BSE_CM":
		return "BSE"
	case "NSE_FO", "NSE_FNO", "NSEFO":
		return "NFO"
	case "BSE_FO", "BSE_FNO", "BSEFO":
		return "BFO"
	case "MCX_FO", "MCX_COMM", "NCO", "NSE_COMM":
		return "MCX"
	default:
		return strings.ToUpper(strings.TrimSpace(ex))
	}
}

// sameCanonicalSymbol reports whether two (exchange, symbol) pairs refer to the same
// tradeable instrument across broker symbol conventions (e.g. SBIN-EQ vs SBIN,
// NIFTY03NOV2621000PE vs NIFTY26N0321000PE vs NIFTY-03Nov2026-21000-PE).
func sameCanonicalSymbol(exA, symA, exB, symB string) bool {
	sA := strings.TrimSpace(symA)
	sB := strings.TrimSpace(symB)
	if sA == "" || sB == "" {
		return false
	}

	cExA := canonicalSquareOffExchange(exA)
	cExB := canonicalSquareOffExchange(exB)
	if strings.EqualFold(sA, sB) {
		if cExA != "" && cExB != "" {
			return cExA == cExB
		}
		return true
	}

	if cExA == "" {
		cExA = cExB
	}
	if cExB == "" {
		cExB = cExA
	}
	if cExA == "" || cExB == "" {
		return false
	}

	ca, errA := instrument.ParseCanonicalContract(cExA, sA)
	cb, errB := instrument.ParseCanonicalContract(cExB, sB)
	if errA != nil || errB != nil {
		return false
	}
	if ca.HasDay && cb.HasDay {
		return ca.CanonicalKey() == cb.CanonicalKey()
	}
	for _, ka := range ca.LookupKeys() {
		for _, kb := range cb.LookupKeys() {
			if ka == kb {
				return true
			}
		}
	}
	return false
}

type positionFilter struct {
	symbols         []string
	exactExchange   string
	exactInstrument string
	exactProduct    string
}

func (f positionFilter) matchesSymbolAndProduct(exchange, symbol, product string) bool {
	if f.exactInstrument != "" {
		if !sameCanonicalSymbol(f.exactExchange, f.exactInstrument, exchange, symbol) {
			return false
		}
		if f.exactProduct != "" {
			return normalizeProduct(product) == normalizeProduct(f.exactProduct)
		}
		return true
	}
	return matchSymbol(symbol, f.symbols)
}

func (f positionFilter) matchesOpenOrder(o broker.Order) bool {
	if f.exactInstrument != "" {
		if !sameCanonicalSymbol(f.exactExchange, f.exactInstrument, o.Exchange, o.Tradingsymbol) {
			return false
		}
		if f.exactProduct != "" && strings.TrimSpace(o.Product) != "" {
			return normalizeProduct(o.Product) == normalizeProduct(f.exactProduct)
		}
		return true
	}
	return matchSymbol(o.Tradingsymbol, f.symbols)
}

func (s *Service) getPositionsWithRetry(ctx context.Context, b broker.Broker, accountID uuid.UUID) ([]broker.Position, broker.Broker, error) {
	positions, err := b.GetPositions(ctx)
	if err != nil && s.syncer != nil && (errors.Is(err, domain.ErrAuthExpired) || isAuthError(err)) {
		s.log().Info("squareoff: token expired or rejected, syncing portfolio", "account_id", accountID)
		if syncErr := s.syncer.SyncAccountPortfolio(ctx, accountID); syncErr == nil {
			if refreshedBroker, rErr := s.resolver.ResolveBroker(ctx, accountID); rErr == nil {
				b = refreshedBroker
				positions, err = b.GetPositions(ctx)
			}
		}
	}
	return positions, b, err
}

// SquareOffAccount closes open positions strictly for one designated account.
func (s *Service) SquareOffAccount(ctx context.Context, accountID uuid.UUID, symbols []string) (domain.SquareOffResult, error) {
	s.log().Info("squareoff: starting account square off", "account_id", accountID, "symbols", symbols)

	role, err := s.store.AccountRole(ctx, accountID)
	if err != nil {
		return domain.SquareOffResult{}, fmt.Errorf("check account role: %w", err)
	}

	var acc domain.Account
	if role == "follower" {
		accs, err := s.store.Accounts(ctx, []uuid.UUID{accountID})
		if err != nil {
			return domain.SquareOffResult{}, fmt.Errorf("load account: %w", err)
		}
		if len(accs) == 0 {
			return domain.SquareOffResult{}, domain.ErrNotFound
		}
		acc = accs[0]
	} else {
		acc = domain.Account{ID: accountID, Role: role, Enabled: true, Active: true}
	}

	res, _, err := s.squareOffSingleAccountFiltered(ctx, acc, false, "square_off", positionFilter{symbols: symbols}, nil)
	return res, err
}

// ExitPosition closes a single (instrument, product) position on an account.
// For followers, copy-disabled accounts are still permitted to exit manually.
// For masters, exiting cascades to all enabled followers in the master's group
// using Model B: SizeOrder(|masterExitedQty|, cloneFactor, lotSize, maxQtyPerOrder),
// capped at each follower's live same-direction position.
func (s *Service) ExitPosition(ctx context.Context, accountID uuid.UUID, req domain.ExitPositionRequest) (domain.SquareOffResult, error) {
	instrument := strings.TrimSpace(req.Instrument)
	product := strings.TrimSpace(req.Product)
	if instrument == "" || product == "" {
		return domain.SquareOffResult{}, fmt.Errorf("%w: instrument and product are required", domain.ErrInvalidInput)
	}

	s.log().Info("squareoff: starting position exit", "account_id", accountID, "instrument", instrument, "product", product)

	accs, err := s.store.Accounts(ctx, []uuid.UUID{accountID})
	if err != nil {
		return domain.SquareOffResult{}, fmt.Errorf("load account: %w", err)
	}
	if len(accs) == 0 {
		return domain.SquareOffResult{}, domain.ErrNotFound
	}
	acc := accs[0]

	filter := positionFilter{
		exactInstrument: instrument,
		exactProduct:    product,
	}

	if acc.Role != "master" {
		res, _, err := s.squareOffSingleAccountFiltered(ctx, acc, true, "position_exit", filter, nil)
		return res, err
	}

	// Master account: exit master and cascade proportionally to enabled followers.
	var groupID *uuid.UUID
	var followers []domain.GroupFollower
	groupDetail, err := s.store.GroupDetail(ctx, accountID)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			return domain.SquareOffResult{}, fmt.Errorf("load group detail: %w", err)
		}
	} else {
		gID := groupDetail.GroupID
		groupID = &gID
		followers = groupDetail.Followers
	}

	enabledIDs := make([]uuid.UUID, 0, len(followers))
	for _, f := range followers {
		if f.Enabled {
			enabledIDs = append(enabledIDs, f.AccountID)
		} else {
			s.log().Info("squareoff: skipping disabled follower on position exit", "follower_id", f.AccountID)
		}
	}

	var accByID map[uuid.UUID]domain.Account
	if len(enabledIDs) > 0 {
		followerAccs, accErr := s.store.Accounts(ctx, enabledIDs)
		if accErr != nil {
			return domain.SquareOffResult{}, fmt.Errorf("load follower accounts: %w", accErr)
		}
		accByID = make(map[uuid.UUID]domain.Account, len(followerAccs))
		for _, fa := range followerAccs {
			accByID[fa.ID] = fa
		}
	}

	result := domain.SquareOffResult{
		Action:            "position_exit",
		Status:            "completed",
		GroupID:           groupID,
		AccountID:         &accountID,
		Role:              "master",
		FollowersAffected: len(enabledIDs),
		Orders:            make([]domain.SquareOffOrder, 0),
		Errors:            make([]string, 0),
	}

	masterResult, masterExits, err := s.squareOffSingleAccountFiltered(ctx, acc, true, "position_exit", filter, nil)
	if err != nil {
		s.log().Error("squareoff: master exit position error", "master_id", accountID, "error", err)
		result.Errors = append(result.Errors, fmt.Sprintf("master %s: %v", accountID, err))
		result.Status = "partial"
	} else {
		result.CancelledOrders += masterResult.CancelledOrders
		result.PositionsSquaredOff += masterResult.PositionsSquaredOff
		result.Orders = append(result.Orders, masterResult.Orders...)
		if len(masterResult.Errors) > 0 {
			result.Errors = append(result.Errors, masterResult.Errors...)
			result.Status = "partial"
		}
	}

	// Model B: only cascade to enabled followers if Master actually exited at least one position.
	if len(masterExits) > 0 && len(enabledIDs) > 0 {
		lotSizes := make(map[string]int, len(masterExits))
		for _, me := range masterExits {
			k := lotKey(me.Exchange, me.Tradingsymbol)
			if _, ok := lotSizes[k]; !ok {
				lotSize, lErr := s.store.InstrumentLotSize(ctx, me.Exchange, me.Tradingsymbol)
				if lErr != nil || lotSize <= 0 {
					lotSize = 1
				}
				lotSizes[k] = lotSize
			}
		}

		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, fID := range enabledIDs {
			fAcc, ok := accByID[fID]
			if !ok {
				s.log().Error("squareoff: follower account missing from store; skipping cascade", "follower_id", fID)
				mu.Lock()
				result.Errors = append(result.Errors, fmt.Sprintf("follower %s: %v", fID, domain.ErrNotFound))
				result.Status = "partial"
				mu.Unlock()
				continue
			}
			cf := decimal.NewFromFloat(1.0)
			if fAcc.CloneFactor != nil {
				cf = *fAcc.CloneFactor
			}
			maxQty := 0
			if fAcc.MaxQtyPerOrder != nil {
				maxQty = *fAcc.MaxQtyPerOrder
			}
			scale := &followerExitScale{
				masterExits: masterExits,
				cloneFactor: cf,
				maxQty:      maxQty,
				lotSizes:    lotSizes,
			}

			wg.Add(1)
			go func(target domain.Account, sc *followerExitScale) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						s.log().Error("squareoff: follower exit position panicked", "follower_id", target.ID, "panic", r)
						mu.Lock()
						result.Errors = append(result.Errors, fmt.Sprintf("follower %s panicked: %v", target.ID, r))
						result.Status = "partial"
						mu.Unlock()
					}
				}()
				followerFilter := filter
				if len(masterExits) == 1 {
					followerFilter.exactExchange = masterExits[0].Exchange
				}
				fRes, _, fErr := s.squareOffSingleAccountFiltered(ctx, target, true, "position_exit", followerFilter, sc)
				mu.Lock()
				defer mu.Unlock()
				if fErr != nil {
					s.log().Error("squareoff: follower exit position error", "follower_id", target.ID, "error", fErr)
					result.Errors = append(result.Errors, fmt.Sprintf("follower %s: %v", target.ID, fErr))
					result.Status = "partial"
				} else {
					result.CancelledOrders += fRes.CancelledOrders
					result.PositionsSquaredOff += fRes.PositionsSquaredOff
					result.Orders = append(result.Orders, fRes.Orders...)
					if len(fRes.Errors) > 0 {
						result.Errors = append(result.Errors, fRes.Errors...)
						result.Status = "partial"
					}
				}
			}(fAcc, scale)
		}
		wg.Wait()
	}

	if len(result.Errors) > 0 {
		result.Status = "partial"
	} else if result.PositionsSquaredOff == 0 {
		result.Status = "empty"
	}

	return result, nil
}

type exitedPosition struct {
	Exchange      string
	Tradingsymbol string
	Product       string
	SignedQty     int
}

type followerExitScale struct {
	masterExits []exitedPosition
	cloneFactor decimal.Decimal
	maxQty      int
	lotSizes    map[string]int
}

func lotKey(exchange, symbol string) string {
	return strings.ToUpper(strings.TrimSpace(exchange)) + ":" + strings.ToUpper(strings.TrimSpace(symbol))
}

func (sc *followerExitScale) computeFollowerExitQty(p broker.Position) (int, int, domain.SizingReason, bool) {
	if p.Quantity == 0 {
		return 0, 1, domain.ReasonOK, false
	}

	var matched *exitedPosition
	for i := range sc.masterExits {
		me := &sc.masterExits[i]
		if normalizeProduct(me.Product) != normalizeProduct(p.Product) {
			continue
		}
		if !sameCanonicalSymbol(me.Exchange, me.Tradingsymbol, p.Exchange, p.Tradingsymbol) {
			continue
		}
		if canonicalSquareOffExchange(me.Exchange) == canonicalSquareOffExchange(p.Exchange) {
			matched = me
			break
		}
		if matched == nil {
			matched = me
		}
	}
	if matched == nil {
		return 0, 1, domain.ReasonOK, false
	}

	// Only exit same-direction exposure to prevent flipping/doubling opposite positions.
	if (matched.SignedQty > 0 && p.Quantity < 0) || (matched.SignedQty < 0 && p.Quantity > 0) {
		return 0, 1, domain.ReasonOK, false
	}

	lotSize := sc.lotSizes[lotKey(p.Exchange, p.Tradingsymbol)]
	if lotSize <= 0 {
		lotSize = sc.lotSizes[lotKey(matched.Exchange, matched.Tradingsymbol)]
	}
	if lotSize <= 0 {
		lotSize = 1
	}

	scaledQty, reason := domain.SizeOrder(abs(matched.SignedQty), sc.cloneFactor, lotSize, sc.maxQty)
	if (reason != domain.ReasonOK && reason != domain.ReasonCapped) || scaledQty <= 0 {
		return 0, lotSize, reason, false
	}

	qty := scaledQty
	if liveAbs := abs(p.Quantity); liveAbs < qty {
		qty = liveAbs
	}
	if qty <= 0 {
		return 0, lotSize, reason, false
	}
	return qty, lotSize, reason, true
}

func (s *Service) squareOffSingleAccountFiltered(
	ctx context.Context,
	acc domain.Account,
	allowDisabled bool,
	actionName string,
	filter positionFilter,
	scale *followerExitScale,
) (domain.SquareOffResult, []exitedPosition, error) {
	accountID := acc.ID
	role := acc.Role

	if !allowDisabled && role == "follower" && !acc.Enabled {
		return domain.SquareOffResult{}, nil, fmt.Errorf("follower %s: %w", accountID, domain.ErrAccountDisabled)
	}

	b, err := s.resolver.ResolveBroker(ctx, accountID)
	if err != nil {
		return domain.SquareOffResult{}, nil, wrapBrokerError("resolve broker", err)
	}

	positions, b, err := s.getPositionsWithRetry(ctx, b, accountID)
	if err != nil {
		return domain.SquareOffResult{}, nil, wrapBrokerError("fetch positions", err)
	}

	result := domain.SquareOffResult{
		Action:            actionName,
		Status:            "completed",
		AccountID:         &accountID,
		Role:              role,
		FollowersAffected: 1,
		Orders:            make([]domain.SquareOffOrder, 0),
		Errors:            make([]string, 0),
	}

	// 1. Cancel open orders matching the filter to prevent re-entry fills
	openOrders, err := b.GetOpenOrders(ctx)
	if err == nil && len(openOrders) > 0 {
		for _, o := range openOrders {
			if filter.matchesOpenOrder(o) {
				if _, err := b.CancelOrder(ctx, "regular", o.OrderID); err == nil {
					result.CancelledOrders++
				} else {
					s.log().Warn("squareoff: cancel order error", "account_id", accountID, "order_id", o.OrderID, "error", err)
				}
			}
		}
	}

	var exited []exitedPosition

	// 2. Place opposite market counter-orders for matching live positions
	for _, p := range positions {
		if p.Quantity == 0 || !filter.matchesSymbolAndProduct(p.Exchange, p.Tradingsymbol, p.Product) {
			continue
		}

		qty := abs(p.Quantity)
		lotSize := 1
		sizingReason := domain.ReasonOK
		if scale != nil {
			var ok bool
			qty, lotSize, sizingReason, ok = scale.computeFollowerExitQty(p)
			if !ok {
				continue
			}
		}

		side := "SELL"
		if p.Quantity < 0 {
			side = "BUY"
		}
		tag := domain.NewOrderTag(domain.SquareOffTagPrefix)

		var followerOrderID int64
		if role == "follower" {
			var insErr error
			followerOrderID, insErr = s.store.InsertFollowerOrder(ctx, domain.FollowerOrder{
				FollowerID:      accountID,
				IdempotencyTag:  tag,
				IntendedQty:     qty,
				LotSize:         lotSize,
				SizingReason:    sizingReason,
				Origin:          "square_off",
				Tradingsymbol:   p.Tradingsymbol,
				Exchange:        p.Exchange,
				Product:         p.Product,
				TransactionType: side,
				OrderType:       "MARKET",
			})
			if errors.Is(insErr, domain.ErrDuplicate) {
				s.log().Warn("squareoff: duplicate idempotency tag, skipping order placement", "follower_id", accountID, "symbol", p.Tradingsymbol, "tag", tag)
				continue
			}
			if insErr != nil {
				s.log().Warn("squareoff: failed to pre-insert follower order", "follower_id", accountID, "error", insErr)
			}
		}

		orderResp, err := b.PlaceOrder(ctx, "regular", broker.OrderParams{
			Exchange:        p.Exchange,
			Tradingsymbol:   p.Tradingsymbol,
			TransactionType: side,
			Product:         p.Product,
			OrderType:       "MARKET",
			Quantity:        qty,
			Tag:             tag,
		})
		if err != nil {
			if followerOrderID > 0 {
				_ = s.store.UpdateFollowerOrderFailed(ctx, followerOrderID, "REJECTED", err.Error())
			}
			errStr := fmt.Sprintf("account %s square off %s: %v", accountID, p.Tradingsymbol, err)
			s.log().Error("squareoff: place order failed", "account_id", accountID, "symbol", p.Tradingsymbol, "error", err)
			result.Errors = append(result.Errors, errStr)
			result.Status = "partial"
			continue
		}

		if followerOrderID > 0 {
			_ = s.store.UpdateFollowerOrderPlaced(ctx, followerOrderID, orderResp.OrderID, qty)
		}

		exited = append(exited, exitedPosition{
			Exchange:      p.Exchange,
			Tradingsymbol: p.Tradingsymbol,
			Product:       p.Product,
			SignedQty:     p.Quantity,
		})
		result.PositionsSquaredOff++
		result.Orders = append(result.Orders, domain.SquareOffOrder{
			AccountID:     accountID,
			Role:          role,
			BrokerOrderID: orderResp.OrderID,
			Exchange:      p.Exchange,
			Tradingsymbol: p.Tradingsymbol,
			Product:       p.Product,
			Side:          side,
			Quantity:      qty,
			Status:        "placed",
		})
	}

	if actionName == "position_exit" && result.PositionsSquaredOff == 0 && len(result.Errors) == 0 {
		result.Status = "empty"
	} else if result.PositionsSquaredOff == 0 && len(result.Errors) == 0 {
		result.Status = "completed"
	}

	// 3. Trigger local portfolio sync
	if s.syncer != nil {
		_ = s.syncer.SyncAccountPortfolio(ctx, accountID)
	}

	return result, exited, nil
}

// SquareOffGroup flattens open positions across Master and all linked Followers.
func (s *Service) SquareOffGroup(ctx context.Context, groupID uuid.UUID, symbols []string) (domain.SquareOffResult, error) {
	s.log().Info("squareoff: starting group square off", "group_id", groupID, "symbols", symbols)

	groupDetail, err := s.store.GroupDetail(ctx, groupID)
	if err != nil {
		return domain.SquareOffResult{}, fmt.Errorf("load group detail: %w", err)
	}

	masterID := groupDetail.MasterID

	enabledFollowersCount := 0
	for _, f := range groupDetail.Followers {
		if f.Enabled {
			enabledFollowersCount++
		}
	}

	result := domain.SquareOffResult{
		Action:            "square_off",
		Status:            "completed",
		GroupID:           &groupID,
		AccountID:         &masterID,
		Role:              "master",
		FollowersAffected: enabledFollowersCount,
		Orders:            make([]domain.SquareOffOrder, 0),
		Errors:            make([]string, 0),
	}

	var mu sync.Mutex

	// Step 1 & 2 on Master: Cancel open orders and place counter market orders
	masterResult, err := s.SquareOffAccount(ctx, masterID, symbols)
	if err != nil {
		s.log().Error("squareoff: master square off error", "master_id", masterID, "error", err)
		result.Errors = append(result.Errors, fmt.Sprintf("master %s: %v", masterID, err))
		result.Status = "partial"
	} else {
		result.CancelledOrders += masterResult.CancelledOrders
		result.PositionsSquaredOff += masterResult.PositionsSquaredOff
		result.Orders = append(result.Orders, masterResult.Orders...)
		if len(masterResult.Errors) > 0 {
			result.Errors = append(result.Errors, masterResult.Errors...)
			result.Status = "partial"
		}
	}

	// Step 2: Concurrently square off all enabled followers in this group
	if len(groupDetail.Followers) > 0 {
		var wg sync.WaitGroup
		for _, f := range groupDetail.Followers {
			if !f.Enabled {
				s.log().Info("squareoff: skipping disabled follower", "follower_id", f.AccountID)
				continue
			}
			followerID := f.AccountID
			wg.Add(1)
			go func(fID uuid.UUID) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						s.log().Error("squareoff: follower square off panicked", "follower_id", fID, "panic", r)
						mu.Lock()
						result.Errors = append(result.Errors, fmt.Sprintf("follower %s panicked: %v", fID, r))
						result.Status = "partial"
						mu.Unlock()
					}
				}()
				fResult, fErr := s.SquareOffAccount(ctx, fID, symbols)
				mu.Lock()
				defer mu.Unlock()
				if fErr != nil {
					s.log().Error("squareoff: follower square off error", "follower_id", fID, "error", fErr)
					result.Errors = append(result.Errors, fmt.Sprintf("follower %s: %v", fID, fErr))
					result.Status = "partial"
				} else {
					result.CancelledOrders += fResult.CancelledOrders
					result.PositionsSquaredOff += fResult.PositionsSquaredOff
					result.Orders = append(result.Orders, fResult.Orders...)
					if len(fResult.Errors) > 0 {
						result.Errors = append(result.Errors, fResult.Errors...)
						result.Status = "partial"
					}
				}
			}(followerID)
		}
		wg.Wait()
	}

	if len(symbols) == 0 && len(result.Errors) == 0 && result.Status == "completed" {
		if err := s.store.SetGroupImbalance(ctx, groupID, false); err != nil {
			s.log().Warn("squareoff: failed to clear group imbalance state", "group_id", groupID, "error", err)
		}
	}

	s.log().Info("squareoff: group square off finished",
		"group_id", groupID,
		"status", result.Status,
		"cancelled_orders", result.CancelledOrders,
		"positions_closed", result.PositionsSquaredOff,
		"errors_count", len(result.Errors),
	)

	return result, nil
}
