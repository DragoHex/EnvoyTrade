// Package postgres is the fan-out mechanism's persistence layer: a
// trimmed slice of PLAN.md §2 (accounts, follow_links, master_fills,
// follower_orders, order_events). account_sessions, kill_switch, and
// instruments belong to milestones not built yet.
package postgres

import (
	"context"
	"fmt"
	_ "embed"
	"errors"
	"strings"
	"time"

	"envoytrade/internal/domain"
	"envoytrade/internal/store/postgres/sqlcgen"

	"github.com/google/uuid"
	decimalpgx "github.com/jackc/pgx-shopspring-decimal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

//go:embed migrations/0001_init.sql
var initSchema string

//go:embed migrations/0002_follower_orders_broker_order_id_idx.sql
var followerOrdersBrokerOrderIDIdxSchema string

//go:embed migrations/0003_user_consents.sql
var userConsentsSchema string

const uniqueViolation = "23505"
const foreignKeyViolation = "23503"

// Store wraps a pgx connection pool with the sqlc-generated queries the
// fan-out mechanism needs.
type Store struct {
	pool    *pgxpool.Pool
	queries *sqlcgen.Queries
}

// New wraps an already-connected pool. The pool must have been created
// with NewPool (or otherwise have the shopspring/decimal codec
// registered) — plain pgxpool.New leaves numeric columns unscannable
// into domain's decimal.Decimal fields.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, queries: sqlcgen.New(pool)}
}

// NewPool creates a pgx pool configured to scan Postgres `numeric`
// columns directly into shopspring/decimal.Decimal — clone_factor and
// every price column in this schema depend on it (PLAN.md §4.2 mandates
// decimal, never float64, for money and ratio math).
func NewPool(ctx context.Context, connString string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, err
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		decimalpgx.Register(conn.TypeMap())
		if _, err := conn.Exec(ctx, "SET TIME ZONE 'Asia/Kolkata';"); err != nil {
			return fmt.Errorf("set timezone to Asia/Kolkata: %w", err)
		}
		return nil
	}
	return pgxpool.NewWithConfig(ctx, cfg)
}

// Migrate applies the database schema. Every statement is guarded
// (IF NOT EXISTS / duplicate_object) so it's safe to call on every process
// startup (cmd/server) as well as against a fresh database (tests).
func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, initSchema); err != nil {
		return fmt.Errorf("0001_init: %w", err)
	}

	// Idempotent column additions for existing live deployments
	alterStatements := `
		ALTER TABLE instruments ADD COLUMN IF NOT EXISTS broker text NOT NULL DEFAULT 'kite';
		ALTER TABLE instruments ADD COLUMN IF NOT EXISTS security_id text;
		ALTER TABLE instruments ADD COLUMN IF NOT EXISTS exchange_segment text;
		ALTER TABLE instruments DROP CONSTRAINT IF EXISTS instruments_exchange_tradingsymbol_key;
		ALTER TABLE instruments DROP CONSTRAINT IF EXISTS instruments_broker_exchange_tradingsymbol_key;
		DROP INDEX IF EXISTS instruments_broker_exchange_symbol_idx;
		CREATE INDEX IF NOT EXISTS instruments_broker_exchange_sym_idx ON instruments (broker, exchange, tradingsymbol);
		CREATE INDEX IF NOT EXISTS instruments_expiry_exchange_idx ON instruments (expiry, exchange);
		CREATE INDEX IF NOT EXISTS instruments_broker_sec_id_idx ON instruments (broker, exchange_segment, security_id);
	`
	if _, err := s.pool.Exec(ctx, alterStatements); err != nil {
		return fmt.Errorf("migrate instruments columns: %w", err)
	}

	if _, err := s.pool.Exec(ctx, followerOrdersBrokerOrderIDIdxSchema); err != nil {
		return fmt.Errorf("0002_follower_orders_broker_order_id_idx: %w", err)
	}

	if _, err := s.pool.Exec(ctx, userConsentsSchema); err != nil {
		return fmt.Errorf("0003_user_consents: %w", err)
	}

	return nil
}

// CreateAccount is a fixture helper: the auth/onboarding flow that
// normally populates accounts is a separate milestone, but follow_links
// and master_fills both carry FK references to accounts.id. apiSecret is
// that account's own Kite Connect app secret — every account (master and
// each follower) has its own app, needed to verify that account's
// postback checksums.
func (s *Store) CreateAccount(ctx context.Context, id uuid.UUID, name string, role string, broker string, brokerUserID string, apiKey string, apiSecret string, ipAddress string) error {
	_, err := s.CreateAccountWithCredentials(ctx, id, name, role, broker, brokerUserID, apiKey, apiSecret, ipAddress, "", "")
	return err
}

// CreateAccountWithCredentials creates an account with encrypted credentials, or reactivates
// an existing soft-deleted account with the same broker and broker user id.
// Returns the resolved account UUID (the original UUID if reactivated, or id if newly created).
func (s *Store) CreateAccountWithCredentials(ctx context.Context, id uuid.UUID, name string, role string, broker string, brokerUserID string, apiKey string, apiSecret string, ipAddress string, encPassword, encTotpSecret string) (uuid.UUID, error) {
	var userID *uuid.UUID
	if u, ok := domain.UserFromContext(ctx); ok {
		userID = &u.ID
	}

	// 1. Check if an account with (broker, broker_user_id) already exists
	existing, err := s.queries.AccountByBrokerAndUserIDAny(ctx, sqlcgen.AccountByBrokerAndUserIDAnyParams{
		Broker:       broker,
		BrokerUserID: brokerUserID,
	})
	if err == nil {
		if !existing.DeletedAt.Valid {
			// Account exists and is currently active!
			return uuid.Nil, domain.ErrDuplicate
		}
		// Multi-tenant check: if user context is present and existing account belongs to another user
		if userID != nil && existing.UserID != nil && *existing.UserID != *userID {
			return uuid.Nil, domain.ErrDuplicate
		}
		// Reactivate existing account
		restoredID, err := s.queries.ReactivateAccountWithCredentials(ctx, sqlcgen.ReactivateAccountWithCredentialsParams{
			ID:                  existing.ID,
			Name:                name,
			Role:                role,
			ApiKey:              apiKey,
			ApiSecret:           apiSecret,
			IpAddress:           ipAddress,
			EncryptedPassword:   encPassword,
			EncryptedTotpSecret: encTotpSecret,
			UserID:              userID,
		})
		if isIPUniqueViolation(err) {
			return uuid.Nil, domain.ErrIPAlreadyAssigned
		}
		if err != nil {
			return uuid.Nil, err
		}
		return restoredID, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("check existing account: %w", err)
	}

	// 2. Insert new account
	err = s.queries.CreateAccountWithCredentials(ctx, sqlcgen.CreateAccountWithCredentialsParams{
		ID:                  id,
		Name:                name,
		Role:                role,
		Broker:              broker,
		BrokerUserID:        brokerUserID,
		ApiKey:              apiKey,
		ApiSecret:           apiSecret,
		IpAddress:           ipAddress,
		EncryptedPassword:   encPassword,
		EncryptedTotpSecret: encTotpSecret,
		UserID:              userID,
	})
	if isIPUniqueViolation(err) {
		return uuid.Nil, domain.ErrIPAlreadyAssigned
	}
	if isUniqueViolation(err) {
		return uuid.Nil, domain.ErrDuplicate
	}
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// SetAccountEncryptedCredentials updates encrypted password and TOTP secret.
func (s *Store) SetAccountEncryptedCredentials(ctx context.Context, id uuid.UUID, encPassword, encTotpSecret string) error {
	n, err := s.queries.SetAccountEncryptedCredentials(ctx, sqlcgen.SetAccountEncryptedCredentialsParams{
		ID:                  id,
		EncryptedPassword:   encPassword,
		EncryptedTotpSecret: encTotpSecret,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetAccountAccessToken stores the active access token and token status.
func (s *Store) SetAccountAccessToken(ctx context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error {
	var exp pgtype.Timestamptz
	if expiresAt != nil {
		exp = pgtype.Timestamptz{Time: *expiresAt, Valid: true}
	}
	n, err := s.queries.SetAccountAccessToken(ctx, sqlcgen.SetAccountAccessTokenParams{
		ID:             id,
		AccessToken:    token,
		TokenExpiresAt: exp,
		AuthStatus:     authStatus,
		AuthError:      authError,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetAccountAuthStatusIfTokenMatch updates auth_status, auth_error, and status
// without modifying access_token, and only if the stored access_token still
// matches expectedToken. Returns applied=false (err=nil) when the token rotated.
func (s *Store) SetAccountAuthStatusIfTokenMatch(ctx context.Context, id uuid.UUID, expectedToken, authStatus, authError string) (bool, error) {
	n, err := s.queries.SetAccountAuthStatusIfTokenMatch(ctx, sqlcgen.SetAccountAuthStatusIfTokenMatchParams{
		ID:          id,
		AccessToken: expectedToken,
		AuthStatus:  authStatus,
		AuthError:   authError,
	})
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// AccountAuthInfo retrieves an account's authentication details and credentials.
func (s *Store) AccountAuthInfo(ctx context.Context, id uuid.UUID) (domain.AccountAuthInfo, error) {
	row, err := s.queries.AccountAuthInfo(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.AccountAuthInfo{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.AccountAuthInfo{}, err
	}
	var expiresAt *time.Time
	if row.TokenExpiresAt.Valid {
		t := row.TokenExpiresAt.Time.In(domain.IST)
		expiresAt = &t
	}
	return domain.AccountAuthInfo{
		ID:                  row.ID,
		Role:                row.Role,
		Broker:              row.Broker,
		BrokerAccountID:     row.BrokerUserID,
		ApiKey:              row.ApiKey,
		ApiSecret:           row.ApiSecret,
		IPAddress:           row.IpAddress,
		EncryptedPassword:   row.EncryptedPassword,
		EncryptedTotpSecret: row.EncryptedTotpSecret,
		AccessToken:         row.AccessToken,
		TokenExpiresAt:      expiresAt,
		AuthStatus:          row.AuthStatus,
		AuthError:           row.AuthError,
	}, nil
}

// AccountByBrokerUserID resolves the account a postback's user_id
// belongs to. Returns domain.ErrNotFound if no account has this
// broker_user_id.
func (s *Store) AccountByBrokerUserID(ctx context.Context, brokerUserID string) (uuid.UUID, string, string, error) {
	row, err := s.queries.AccountByBrokerUserID(ctx, brokerUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}, "", "", domain.ErrNotFound
	}
	return row.ID, row.Role, row.ApiSecret, err
}

// AccountByBrokerAndUserID resolves an account by its broker and broker_user_id.
// Strictly matches the UNIQUE(broker, broker_user_id) constraint.
// Returns domain.ErrNotFound if no account matches.
func (s *Store) AccountByBrokerAndUserID(ctx context.Context, brokerName, brokerUserID string) (uuid.UUID, string, string, error) {
	var id uuid.UUID
	var role string
	var apiSecret string
	err := s.pool.QueryRow(ctx,
		`SELECT id, role, api_secret FROM accounts WHERE LOWER(broker) = LOWER($1) AND broker_user_id = $2 AND deleted_at IS NULL`,
		brokerName, brokerUserID,
	).Scan(&id, &role, &apiSecret)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.UUID{}, "", "", domain.ErrNotFound
	}
	if err != nil {
		return uuid.UUID{}, "", "", fmt.Errorf("lookup account by broker and user id: %w", err)
	}
	return id, role, apiSecret, nil
}

// SingleActiveMasterByBroker returns the active master account ID if there is
// exactly one active master for the given broker, or domain.ErrNotFound when
// zero or multiple active masters exist.
func (s *Store) SingleActiveMasterByBroker(ctx context.Context, brokerName string) (uuid.UUID, error) {
	ids, err := s.queries.ActiveMastersByBroker(ctx, brokerName)
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("lookup active masters for broker %s: %w", brokerName, err)
	}
	if len(ids) != 1 {
		return uuid.UUID{}, domain.ErrNotFound
	}
	return ids[0], nil
}

// FollowerAccountByOrderOrTag resolves follower_id from follower_orders using
// indexed lookups on idempotency_tag first, then broker_order_id.
func (s *Store) FollowerAccountByOrderOrTag(ctx context.Context, brokerOrderID, tag string) (uuid.UUID, error) {
	if tag != "" {
		id, err := s.queries.FollowerAccountByTag(ctx, tag)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return uuid.UUID{}, fmt.Errorf("lookup follower account by tag: %w", err)
		}
	}
	if brokerOrderID != "" {
		bID := brokerOrderID
		id, err := s.queries.FollowerAccountByBrokerOrderID(ctx, &bID)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return uuid.UUID{}, fmt.Errorf("lookup follower account by broker order id: %w", err)
		}
	}
	return uuid.UUID{}, domain.ErrNotFound
}

// CreateFollowLink is a fixture helper for tests and, later, onboarding
// — and the Accounts page's "attach account to group" action. Returns
// domain.ErrDuplicate if the follower is already attached to a group
// (follower_id is the follow_links primary key).
func (s *Store) CreateFollowLink(ctx context.Context, link domain.FollowLink) error {
	groupID := link.GroupID
	if groupID == uuid.Nil {
		if link.MasterID != uuid.Nil {
			g, err := s.queries.GroupByMasterID(ctx, link.MasterID)
			if err != nil {
				return domain.ErrNotFound
			}
			groupID = g.ID
		} else {
			return domain.ErrNotFound
		}
	}
	err := s.queries.CreateFollowLink(ctx, sqlcgen.CreateFollowLinkParams{
		FollowerID:     link.FollowerID,
		GroupID:        groupID,
		CloneFactor:    link.CloneFactor,
		MaxQtyPerOrder: nullableMaxQty(link.MaxQtyPerOrder),
		Enabled:        link.Enabled,
	})
	if isUniqueViolation(err) {
		return domain.ErrDuplicate
	}
	if isForeignKeyViolation(err) {
		return domain.ErrConflict
	}
	return err
}

// CreateFollowLinksBatch attaches multiple follower accounts to a group in a single
// atomic statement. Returns domain.ErrDuplicate if any follower is already attached
// or duplicated in the batch, or domain.ErrConflict/domain.ErrNotFound if foreign
// key constraints fail.
func (s *Store) CreateFollowLinksBatch(ctx context.Context, groupID uuid.UUID, links []domain.FollowLink) error {
	if len(links) == 0 {
		return nil
	}
	if groupID == uuid.Nil {
		return domain.ErrNotFound
	}

	seen := make(map[uuid.UUID]struct{}, len(links))
	followerIDs := make([]uuid.UUID, len(links))
	cloneFactors := make([]decimal.Decimal, len(links))
	maxQtys := make([]int32, len(links))

	for i, l := range links {
		if l.FollowerID == uuid.Nil {
			return fmt.Errorf("invalid follower id at index %d: %w", i, domain.ErrNotFound)
		}
		if _, ok := seen[l.FollowerID]; ok {
			return fmt.Errorf("duplicate follower id %s in batch: %w", l.FollowerID, domain.ErrDuplicate)
		}
		seen[l.FollowerID] = struct{}{}

		if l.CloneFactor.Sign() <= 0 {
			return fmt.Errorf("clone factor must be positive for follower %s: %w", l.FollowerID, domain.ErrConflict)
		}

		followerIDs[i] = l.FollowerID
		cloneFactors[i] = l.CloneFactor
		maxQtys[i] = int32(l.MaxQtyPerOrder)
	}

	err := s.queries.InsertFollowLinksBatch(ctx, sqlcgen.InsertFollowLinksBatchParams{
		FollowerIds:  followerIDs,
		GroupID:      groupID,
		CloneFactors: cloneFactors,
		MaxQtys:      maxQtys,
	})
	if isUniqueViolation(err) {
		return domain.ErrDuplicate
	}
	if isForeignKeyViolation(err) {
		return domain.ErrConflict
	}
	if err != nil {
		return fmt.Errorf("insert follow links batch: %w", err)
	}
	return nil
}

func nullableMaxQty(v int) *int32 {
	if v <= 0 {
		return nil
	}
	v32 := int32(v)
	return &v32
}

// EnabledFollowLinks returns every enabled follow_link for the given
// master, the set the engine fans a master fill out to.
func (s *Store) EnabledFollowLinks(ctx context.Context, masterID uuid.UUID) ([]domain.FollowLink, error) {
	rows, err := s.queries.EnabledFollowLinks(ctx, masterID)
	if err != nil {
		return nil, err
	}
	links := make([]domain.FollowLink, 0, len(rows))
	for _, r := range rows {
		links = append(links, domain.FollowLink{
			FollowerID:     r.FollowerID,
			GroupID:        r.GroupID,
			MasterID:       r.MasterID,
			CloneFactor:    r.CloneFactor,
			MaxQtyPerOrder: int(r.MaxQtyPerOrder),
			Enabled:        r.Enabled,
			EffectiveFrom:  r.EffectiveFrom.Time.In(domain.IST),
			Status:         r.Status,
			AuthStatus:     r.AuthStatus,
		})
	}
	return links, nil
}

// BeginOrderTx starts a database transaction configured with
// SET LOCAL synchronous_commit = 'off'. This allows high-throughput order writes
// to return immediately upon RAM WAL buffer write (~0.2ms) rather than waiting
// for full disk fsync (2-5ms). Standard connection pool synchronous_commit remains 'on'.
func (s *Store) BeginOrderTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin order tx: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL synchronous_commit = 'off'"); err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("set local synchronous_commit off: %w", err)
	}
	return tx, nil
}

// InsertMasterFill persists a master fill. A duplicate WS redelivery
// collides on the unique (master_id, broker_order_id, filled_quantity,
// status) index and returns domain.ErrDuplicate rather than a new row.
// Executes in an order transaction with synchronous_commit = off.
func (s *Store) InsertMasterFill(ctx context.Context, f domain.MasterFill) (int64, error) {
	tx, err := s.BeginOrderTx(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id, err := s.queries.WithTx(tx).InsertMasterFill(ctx, sqlcgen.InsertMasterFillParams{
		MasterID:        f.MasterID,
		BrokerOrderID:   f.BrokerOrderID,
		Exchange:        f.Exchange,
		Tradingsymbol:   f.Tradingsymbol,
		InstrumentToken: f.InstrumentToken,
		TransactionType: f.TransactionType,
		Product:         f.Product,
		OrderType:       f.OrderType,
		FilledQuantity:  int32(f.FilledQuantity),
		AveragePrice:    f.AveragePrice,
		Status:          f.Status,
		OrderTimestamp:  pgtimestamptz(f.OrderTimestamp),
		RawPayload:      f.RawPayload,
		DispatchState:   string(domain.DispatchPending),
	})
	if isUniqueViolation(err) {
		return 0, domain.ErrDuplicate
	}
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit master fill: %w", err)
	}
	return id, nil
}

// MasterFillExists checks if a master fill already exists in the database.
func (s *Store) MasterFillExists(ctx context.Context, masterID uuid.UUID, brokerOrderID string, filledQty int, status string) (bool, error) {
	return s.queries.MasterFillExists(ctx, sqlcgen.MasterFillExistsParams{
		MasterID:       masterID,
		BrokerOrderID:  brokerOrderID,
		FilledQuantity: int32(filledQty),
		Status:         status,
	})
}


// SetMasterFillDispatchState transitions a master fill through the
// outbox states (PLAN.md §4.1).
func (s *Store) SetMasterFillDispatchState(ctx context.Context, id int64, state domain.DispatchState) error {
	return s.queries.SetMasterFillDispatchState(ctx, sqlcgen.SetMasterFillDispatchStateParams{
		ID:            id,
		DispatchState: string(state),
	})
}

// InsertFollowerOrder persists one follower_order row, created before
// any broker call is attempted. A duplicate idempotency_tag or a
// duplicate (master_fill_id, follower_id) pair returns domain.ErrDuplicate.
// Executes in an order transaction with synchronous_commit = off.
func (s *Store) InsertFollowerOrder(ctx context.Context, o domain.FollowerOrder) (int64, error) {
	tx, err := s.BeginOrderTx(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var masterFillID *int64
	if o.MasterFillID != 0 {
		masterFillID = &o.MasterFillID
	}
	origin := o.Origin
	if origin == "" {
		origin = "copy_trade"
	}
	id, err := s.queries.WithTx(tx).InsertFollowerOrder(ctx, sqlcgen.InsertFollowerOrderParams{
		MasterFillID:    masterFillID,
		FollowerID:      o.FollowerID,
		IdempotencyTag:  o.IdempotencyTag,
		IntendedQty:     int32(o.IntendedQty),
		LotSize:         int32(o.LotSize),
		SizingReason:    int32(o.SizingReason),
		Origin:          origin,
		Tradingsymbol:   o.Tradingsymbol,
		Exchange:        o.Exchange,
		Product:         o.Product,
		TransactionType: o.TransactionType,
		OrderType:       o.OrderType,
	})
	if isUniqueViolation(err) {
		return 0, domain.ErrDuplicate
	}
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit follower order: %w", err)
	}
	return id, nil
}

// InsertFollowerOrdersBatch persists multiple follower_order rows in a single
// atomic parameterized PostgreSQL UNNEST query. A duplicate idempotency_tag is
// skipped via ON CONFLICT (idempotency_tag) DO NOTHING.
// Executes in an order transaction with synchronous_commit = off.
// Returns a map of [idempotency_tag]orderID for every newly inserted order.
func (s *Store) InsertFollowerOrdersBatch(ctx context.Context, orders []domain.FollowerOrder) (map[string]int64, error) {
	if len(orders) == 0 {
		return make(map[string]int64), nil
	}

	tx, err := s.BeginOrderTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	masterFillIDs := make([]int64, len(orders))
	followerIDs := make([]uuid.UUID, len(orders))
	tags := make([]string, len(orders))
	intendedQtys := make([]int32, len(orders))
	lotSizes := make([]int32, len(orders))
	sizingReasons := make([]int16, len(orders))
	origins := make([]string, len(orders))
	tradingsymbols := make([]string, len(orders))
	exchanges := make([]string, len(orders))
	products := make([]string, len(orders))
	transactionTypes := make([]string, len(orders))
	orderTypes := make([]string, len(orders))

	for i, o := range orders {
		masterFillIDs[i] = o.MasterFillID
		followerIDs[i] = o.FollowerID
		tags[i] = o.IdempotencyTag
		intendedQtys[i] = int32(o.IntendedQty)
		lotSizes[i] = int32(o.LotSize)
		sizingReasons[i] = int16(o.SizingReason)
		orig := o.Origin
		if orig == "" {
			orig = "copy_trade"
		}
		origins[i] = orig
		tradingsymbols[i] = o.Tradingsymbol
		exchanges[i] = o.Exchange
		products[i] = o.Product
		transactionTypes[i] = o.TransactionType
		orderTypes[i] = o.OrderType
	}

	const batchQuery = `
INSERT INTO follower_orders (
    master_fill_id, follower_id, idempotency_tag, intended_qty, lot_size, sizing_reason,
    origin, tradingsymbol, exchange, product, transaction_type, order_type
)
SELECT * FROM UNNEST(
    $1::bigint[], $2::uuid[], $3::text[], $4::integer[], $5::integer[], $6::smallint[],
    $7::text[], $8::text[], $9::text[], $10::text[], $11::text[], $12::text[]
)
ON CONFLICT (idempotency_tag) DO NOTHING
RETURNING id, idempotency_tag;
`

	rows, err := tx.Query(ctx, batchQuery,
		masterFillIDs, followerIDs, tags, intendedQtys, lotSizes, sizingReasons,
		origins, tradingsymbols, exchanges, products, transactionTypes, orderTypes,
	)
	if err != nil {
		return nil, fmt.Errorf("execute follower orders batch insert: %w", err)
	}
	defer rows.Close()

	res := make(map[string]int64, len(orders))
	for rows.Next() {
		var id int64
		var tag string
		if err := rows.Scan(&id, &tag); err != nil {
			return nil, fmt.Errorf("scan follower orders batch result: %w", err)
		}
		res[tag] = id
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate follower orders batch result: %w", err)
	}
	rows.Close()

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit follower orders batch: %w", err)
	}

	return res, nil
}


// InsertDirectFollowerOrder persists an external/manual or dashboard-initiated follower order,
// using a deterministic tag or unique constraint on (follower_id, broker_order_id) to ensure idempotency.
// Executes in an order transaction with synchronous_commit = off.
func (s *Store) InsertDirectFollowerOrder(ctx context.Context, upd domain.OrderUpdate) (int64, error) {
	tx, err := s.BeginOrderTx(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag := upd.Tag
	if tag == "" {
		tag = "ext-" + upd.BrokerOrderID
	}
	origin := "manual"
	if strings.HasPrefix(tag, "sqoff-") {
		origin = "square_off"
	} else if strings.HasPrefix(tag, "rebal-") {
		origin = "rebalance"
	}
	var brokerOrderID *string
	if upd.BrokerOrderID != "" {
		brokerOrderID = &upd.BrokerOrderID
	}
	var terminalStatus *string
	if upd.Status != "" {
		terminalStatus = &upd.Status
	}
	qty := upd.Quantity
	if qty <= 0 {
		qty = upd.FilledQuantity
	}
	placedQty := int32(qty)

	id, err := s.queries.WithTx(tx).InsertDirectFollowerOrder(ctx, sqlcgen.InsertDirectFollowerOrderParams{
		FollowerID:      upd.FollowerID,
		BrokerOrderID:   brokerOrderID,
		IdempotencyTag:  tag,
		IntendedQty:     int32(qty),
		PlacedQty:       &placedQty,
		FilledQty:       int32(upd.FilledQuantity),
		LotSize:         1,
		SizingReason:    int32(domain.ReasonOK),
		TerminalStatus:  terminalStatus,
		AveragePrice:    decimal.NullDecimal{Decimal: upd.AveragePrice, Valid: !upd.AveragePrice.IsZero()},
		Origin:          origin,
		Tradingsymbol:   upd.Tradingsymbol,
		Exchange:        upd.Exchange,
		Product:         upd.Product,
		TransactionType: upd.TransactionType,
		OrderType:       upd.OrderType,
	})
	if isUniqueViolation(err) {
		return 0, domain.ErrDuplicate
	}
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit direct follower order: %w", err)
	}
	return id, err
}

// UpdateFollowerOrderByTag resolves an in-flight worker order whose postback arrived before
// the worker placement write.
func (s *Store) UpdateFollowerOrderByTag(ctx context.Context, followerID uuid.UUID, tag, brokerOrderID, status string, filledQty int, avgPrice decimal.Decimal) (int64, error) {
	var bID *string
	if brokerOrderID != "" {
		bID = &brokerOrderID
	}
	var termStatus *string
	if status != "" {
		termStatus = &status
	}
	id, err := s.queries.UpdateFollowerOrderByTag(ctx, sqlcgen.UpdateFollowerOrderByTagParams{
		FollowerID:     followerID,
		IdempotencyTag: tag,
		BrokerOrderID:  bID,
		TerminalStatus: termStatus,
		FilledQty:      int32(filledQty),
		AveragePrice:   decimal.NullDecimal{Decimal: avgPrice, Valid: !avgPrice.IsZero()},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.ErrNotFound
	}
	return id, err
}

// FollowerOrderTerminalExists checks if a follower order already exists in terminal state.
func (s *Store) FollowerOrderTerminalExists(ctx context.Context, followerID uuid.UUID, brokerOrderID string) (bool, error) {
	bID := &brokerOrderID
	return s.queries.FollowerOrderTerminalExists(ctx, sqlcgen.FollowerOrderTerminalExistsParams{
		FollowerID:    followerID,
		BrokerOrderID: bID,
	})
}

// GetFollowerOrder fetches one follower_order by id.
func (s *Store) GetFollowerOrder(ctx context.Context, id int64) (domain.FollowerOrder, error) {
	row, err := s.queries.GetFollowerOrder(ctx, id)
	if err != nil {
		return domain.FollowerOrder{}, err
	}
	var masterFillID int64
	if row.MasterFillID != nil {
		masterFillID = *row.MasterFillID
	}
	o := domain.FollowerOrder{
		ID:              row.ID,
		MasterFillID:    masterFillID,
		FollowerID:      row.FollowerID,
		IdempotencyTag:  row.IdempotencyTag,
		IntendedQty:     int(row.IntendedQty),
		LotSize:         int(row.LotSize),
		SizingReason:    domain.SizingReason(row.SizingReason),
		FilledQty:       int(row.FilledQty),
		AttemptCount:    int(row.AttemptCount),
		Origin:          row.Origin,
		Tradingsymbol:   row.Tradingsymbol,
		Exchange:        row.Exchange,
		Product:         row.Product,
		TransactionType: row.TransactionType,
		OrderType:       row.OrderType,
		CreatedAt:       row.CreatedAt.Time.In(domain.IST),
		UpdatedAt:       row.UpdatedAt.Time.In(domain.IST),
	}
	if row.PlacedQty != nil {
		placedQty := int(*row.PlacedQty)
		o.PlacedQty = &placedQty
	}
	if row.BrokerOrderID != nil {
		o.BrokerOrderID = *row.BrokerOrderID
	}
	if row.TerminalStatus != nil {
		o.TerminalStatus = *row.TerminalStatus
	}
	if row.LastError != nil {
		o.LastError = *row.LastError
	}
	if row.AveragePrice.Valid {
		o.AveragePrice = row.AveragePrice.Decimal
	}
	return o, nil
}

// FollowerOrdersByMasterFill returns every follower_order fanned out from
// one master fill — used to assert redelivery doesn't create duplicates.
func (s *Store) FollowerOrdersByMasterFill(ctx context.Context, masterFillID int64) ([]domain.FollowerOrder, error) {
	mfID := masterFillID
	rows, err := s.queries.FollowerOrdersByMasterFill(ctx, &mfID)
	if err != nil {
		return nil, err
	}
	orders := make([]domain.FollowerOrder, 0, len(rows))
	for _, r := range rows {
		orders = append(orders, domain.FollowerOrder{ID: r.ID, FollowerID: r.FollowerID})
	}
	return orders, nil
}

// StashPendingOrderUpdate records an early postback that arrived before
// the follower_orders row received its broker_order_id.
func (s *Store) StashPendingOrderUpdate(ctx context.Context, brokerOrderID, status string, filledQty int, avgPrice decimal.Decimal, rawPayload []byte) error {
	query := `
		INSERT INTO pending_order_updates (broker_order_id, status, filled_quantity, average_price, raw_payload, received_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (broker_order_id) DO UPDATE SET
			status = EXCLUDED.status,
			filled_quantity = EXCLUDED.filled_quantity,
			average_price = EXCLUDED.average_price,
			raw_payload = EXCLUDED.raw_payload,
			received_at = now()`
	_, err := s.pool.Exec(ctx, query, brokerOrderID, status, filledQty, avgPrice, rawPayload)
	return err
}

// UpdateFollowerOrderPlaced records a successful broker placement.
// If an early postback was stashed in pending_order_updates, it is consumed in the
// exact same transaction, applying terminal status and appending the audit event in 0ms.
// Executes in an order transaction with synchronous_commit = off.
func (s *Store) UpdateFollowerOrderPlaced(ctx context.Context, id int64, brokerOrderID string, placedQty int) error {
	tx, err := s.BeginOrderTx(ctx)
	if err != nil {
		return fmt.Errorf("begin order tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	placedQty32 := int32(placedQty)
	updateQuery := `
		UPDATE follower_orders
		SET broker_order_id = $2, placed_qty = $3, attempt_count = attempt_count + 1, updated_at = now()
		WHERE id = $1`
	if _, err := tx.Exec(ctx, updateQuery, id, brokerOrderID, placedQty32); err != nil {
		return fmt.Errorf("update follower_orders placed: %w", err)
	}

	// Check if postback arrived early and was stashed
	consumeQuery := `
		DELETE FROM pending_order_updates
		WHERE broker_order_id = $1
		RETURNING status, filled_quantity, average_price, raw_payload`
	var (
		status     string
		filledQty  int32
		avgPrice   *decimal.Decimal
		rawPayload []byte
	)
	row := tx.QueryRow(ctx, consumeQuery, brokerOrderID)
	err = row.Scan(&status, &filledQty, &avgPrice, &rawPayload)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check pending_order_updates: %w", err)
	}

	if err == nil {
		applyQuery := `
			UPDATE follower_orders
			SET terminal_status = $2, filled_qty = $3, average_price = $4, updated_at = now()
			WHERE id = $1`
		if _, err := tx.Exec(ctx, applyQuery, id, status, filledQty, avgPrice); err != nil {
			return fmt.Errorf("apply stashed follower_orders status: %w", err)
		}

		var followerID uuid.UUID
		var masterFillID int64
		if err := tx.QueryRow(ctx, `SELECT follower_id, master_fill_id FROM follower_orders WHERE id = $1`, id).Scan(&followerID, &masterFillID); err == nil {
			eventQuery := `
				INSERT INTO order_events (follower_order_id, master_fill_id, account_id, event_type, payload)
				VALUES ($1, $2, $3, 'status_update', $4)`
			_, _ = tx.Exec(ctx, eventQuery, id, masterFillID, followerID, rawPayload)
		}
	}

	return tx.Commit(ctx)
}

// SweepPendingOrderUpdates deletes pending order updates older than cutoff, returning
// the deleted broker order IDs for alerting.
func (s *Store) SweepPendingOrderUpdates(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx, `DELETE FROM pending_order_updates WHERE received_at < $1 RETURNING broker_order_id`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var deleted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	return deleted, rows.Err()
}

// UpdateFollowerOrderFailed records a terminal failure — no retry in
// this slice (PLAN.md §4.4's retry policy is a separate milestone).
func (s *Store) UpdateFollowerOrderFailed(ctx context.Context, id int64, terminalStatus string, errMsg string) error {
	return s.queries.UpdateFollowerOrderFailed(ctx, sqlcgen.UpdateFollowerOrderFailedParams{
		ID:             id,
		TerminalStatus: &terminalStatus,
		LastError:      &errMsg,
	})
}

// UpdateFollowerOrderStatus records a status update delivered by
// postback/WS for an order already placed, located by broker_order_id
// (never by id — the caller doesn't know it, only the broker's order
// id). Returns the updated row's id and domain.ErrNotFound if no
// follower_order has this broker_order_id yet (the postback can race the
// worker's own UpdateFollowerOrderPlaced write).
// Executes in an order transaction with synchronous_commit = off.
func (s *Store) UpdateFollowerOrderStatus(ctx context.Context, brokerOrderID string, status string, filledQty int, averagePrice decimal.Decimal) (int64, error) {
	tx, err := s.BeginOrderTx(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id, err := s.queries.WithTx(tx).UpdateFollowerOrderStatus(ctx, sqlcgen.UpdateFollowerOrderStatusParams{
		BrokerOrderID:  &brokerOrderID,
		TerminalStatus: &status,
		FilledQty:      int32(filledQty),
		AveragePrice:   decimal.NullDecimal{Decimal: averagePrice, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit update follower order status: %w", err)
	}
	return id, nil
}

// AppendOrderEvent writes one immutable transition-log row — the SEBI
// audit trail (PLAN.md §2).
// Executes in an order transaction with synchronous_commit = off.
func (s *Store) AppendOrderEvent(ctx context.Context, ev domain.OrderEvent) error {
	tx, err := s.BeginOrderTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.queries.WithTx(tx).AppendOrderEvent(ctx, sqlcgen.AppendOrderEventParams{
		FollowerOrderID: ev.FollowerOrderID,
		MasterFillID:    ev.MasterFillID,
		AccountID:       ev.AccountID,
		EventType:       ev.EventType,
		Payload:         ev.Payload,
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit order event: %w", err)
	}
	return nil
}

// OrderEventsByFollowerOrder returns every event for a follower_order, in
// insertion order — the sequence a SEBI/exchange audit query would ask
// for.
func (s *Store) OrderEventsByFollowerOrder(ctx context.Context, followerOrderID int64) ([]domain.OrderEvent, error) {
	rows, err := s.queries.OrderEventsByFollowerOrder(ctx, &followerOrderID)
	if err != nil {
		return nil, err
	}
	events := make([]domain.OrderEvent, 0, len(rows))
	for _, r := range rows {
		events = append(events, domain.OrderEvent{
			ID:              r.ID,
			FollowerOrderID: r.FollowerOrderID,
			MasterFillID:    r.MasterFillID,
			AccountID:       r.AccountID,
			EventType:       r.EventType,
			Payload:         r.Payload,
			OccurredAt:      r.OccurredAt.Time.In(domain.IST),
		})
	}
	return events, nil
}

// UpsertInstrument inserts or refreshes one row of the instrument master.
// Real deployments call this from the daily sync job (PLAN.md §3.1);
// tests use it to seed the lot sizes fan-out depends on.
func (s *Store) UpsertInstrument(ctx context.Context, ins domain.Instrument) error {
	segment := ins.Segment
	brokerName := ins.Broker
	if brokerName == "" {
		brokerName = "kite"
	}
	var secID, exSeg *string
	if ins.SecurityID != "" {
		secID = &ins.SecurityID
	}
	if ins.ExchangeSegment != "" {
		exSeg = &ins.ExchangeSegment
	}
	return s.queries.UpsertInstrument(ctx, sqlcgen.UpsertInstrumentParams{
		InstrumentToken: ins.InstrumentToken,
		Broker:          brokerName,
		Exchange:        ins.Exchange,
		Tradingsymbol:   ins.Tradingsymbol,
		LotSize:         int32(ins.LotSize),
		TickSize:        ins.TickSize,
		Segment:         &segment,
		SecurityID:      secID,
		ExchangeSegment: exSeg,
		Expiry:          pgdate(ins.Expiry),
	})
}

// PruneInstrumentsByBroker deletes all instruments belonging to the specified broker.
func (s *Store) PruneInstrumentsByBroker(ctx context.Context, broker string) (int64, error) {
	return s.queries.PruneInstrumentsByBroker(ctx, broker)
}

// ActiveFOInstrumentsForCache loads up to 4,000 F&O contracts per broker for the current month and next 3 weeks,
// prioritizing liquid index contracts so no single broker starves others inside the 20,000-entry cache budget.
func (s *Store) ActiveFOInstrumentsForCache(ctx context.Context) ([]domain.Instrument, error) {
	rows, err := s.queries.ActiveFOInstrumentsForCache(ctx)
	if err != nil {
		return nil, err
	}
	res := make([]domain.Instrument, len(rows))
	for i, r := range rows {
		var exp *time.Time
		if r.Expiry.Valid {
			t := r.Expiry.Time
			exp = &t
		}
		res[i] = domain.Instrument{
			Broker:          r.Broker,
			Exchange:        r.Exchange,
			Tradingsymbol:   r.Tradingsymbol,
			LotSize:         int(r.LotSize),
			TickSize:        r.TickSize,
			SecurityID:      r.SecurityID,
			ExchangeSegment: r.ExchangeSegment,
			Expiry:          exp,
		}
	}
	return res, nil
}

// VacuumInstruments runs VACUUM (ANALYZE) instruments to reclaim storage and update statistics.
func (s *Store) VacuumInstruments(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, "VACUUM (ANALYZE) instruments;")
	return err
}

// InstrumentCountByBroker returns the count of instruments grouped by broker name.
func (s *Store) InstrumentCountByBroker(ctx context.Context) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, "SELECT broker, count(*)::bigint FROM instruments GROUP BY broker;")
	if err != nil {
		return nil, fmt.Errorf("query instrument counts: %w", err)
	}
	defer rows.Close()

	counts := make(map[string]int64)
	for rows.Next() {
		var broker string
		var count int64
		if err := rows.Scan(&broker, &count); err != nil {
			return nil, fmt.Errorf("scan instrument count: %w", err)
		}
		counts[strings.ToLower(strings.TrimSpace(broker))] = count
	}
	return counts, rows.Err()
}

// BrokerScripDetails returns the scrip count and max refreshed_at timestamp grouped by broker name.
func (s *Store) BrokerScripDetails(ctx context.Context) (map[string]domain.BrokerScripStatus, error) {
	rows, err := s.pool.Query(ctx, "SELECT broker, count(*)::bigint, MAX(refreshed_at) FROM instruments GROUP BY broker;")
	if err != nil {
		return nil, fmt.Errorf("query broker scrip details: %w", err)
	}
	defer rows.Close()

	details := make(map[string]domain.BrokerScripStatus)
	now := time.Now().UTC()
	for rows.Next() {
		var (
			b           string
			count       int64
			refreshedAt pgtype.Timestamptz
		)
		if err := rows.Scan(&b, &count, &refreshedAt); err != nil {
			return nil, fmt.Errorf("scan broker scrip details: %w", err)
		}
		brokerName := strings.ToLower(strings.TrimSpace(b))
		var lastRefreshed *time.Time
		status := "healthy"
		if refreshedAt.Valid {
			t := refreshedAt.Time.In(domain.IST)
			lastRefreshed = &t
			if now.Sub(refreshedAt.Time) > 24*time.Hour {
				status = "stale"
			}
		} else {
			status = "stale"
		}
		if count == 0 {
			status = "empty"
		}

		details[brokerName] = domain.BrokerScripStatus{
			Broker:        brokerName,
			Count:         count,
			LastRefreshed: lastRefreshed,
			Status:        status,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Ensure all standard brokers are represented even if 0 rows exist in DB
	for _, expectedBroker := range []string{"kite", "dhan", "kotakneo", "angelone"} {
		if _, exists := details[expectedBroker]; !exists {
			details[expectedBroker] = domain.BrokerScripStatus{
				Broker: expectedBroker,
				Count:  0,
				Status: "empty",
			}
		}
	}

	return details, nil
}

type pgExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// ReplaceBrokerInstruments atomically prunes all instruments for broker and inserts
// the replacement slice in chunks within a single database transaction.
func (s *Store) ReplaceBrokerInstruments(ctx context.Context, broker string, instruments []domain.Instrument) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin replace %s instruments tx: %w", broker, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	pruned, err := s.queries.WithTx(tx).PruneInstrumentsByBroker(ctx, broker)
	if err != nil {
		return 0, fmt.Errorf("prune %s instruments: %w", broker, err)
	}

	const chunkSize = 5000
	for i := 0; i < len(instruments); i += chunkSize {
		end := i + chunkSize
		if end > len(instruments) {
			end = len(instruments)
		}
		if err := execBatchInsertInstruments(ctx, tx, instruments[i:end]); err != nil {
			return 0, fmt.Errorf("batch insert %s instruments chunk [%d:%d]: %w", broker, i, end, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit replace %s instruments tx: %w", broker, err)
	}
	return pruned, nil
}

// BatchInsertInstruments inserts a slice of instruments in a single bulk UNNEST statement.
func (s *Store) BatchInsertInstruments(ctx context.Context, instruments []domain.Instrument) error {
	return execBatchInsertInstruments(ctx, s.pool, instruments)
}

func execBatchInsertInstruments(ctx context.Context, exec pgExecer, instruments []domain.Instrument) error {
	if len(instruments) == 0 {
		return nil
	}

	tokens := make([]int64, len(instruments))
	brokers := make([]string, len(instruments))
	exchanges := make([]string, len(instruments))
	symbols := make([]string, len(instruments))
	lots := make([]int32, len(instruments))
	ticks := make([]decimal.Decimal, len(instruments))
	segments := make([]*string, len(instruments))
	secIDs := make([]*string, len(instruments))
	exSegs := make([]*string, len(instruments))
	expiries := make([]*time.Time, len(instruments))

	for i, ins := range instruments {
		tokens[i] = ins.InstrumentToken
		b := ins.Broker
		if b == "" {
			b = "kite"
		}
		brokers[i] = b
		exchanges[i] = ins.Exchange
		symbols[i] = ins.Tradingsymbol
		lots[i] = int32(ins.LotSize)
		ticks[i] = ins.TickSize
		if ins.Segment != "" {
			seg := ins.Segment
			segments[i] = &seg
		}
		if ins.SecurityID != "" {
			sec := ins.SecurityID
			secIDs[i] = &sec
		}
		if ins.ExchangeSegment != "" {
			es := ins.ExchangeSegment
			exSegs[i] = &es
		}
		expiries[i] = ins.Expiry
	}

	query := `
		INSERT INTO instruments (
			instrument_token, broker, exchange, tradingsymbol, lot_size, tick_size, segment, security_id, exchange_segment, expiry, refreshed_at
		)
		SELECT 
			t.token, t.broker, t.exchange, t.symbol, t.lot, t.tick, t.seg, t.sec_id, t.ex_seg, t.exp::date, now()
		FROM UNNEST(
			$1::bigint[],
			$2::text[],
			$3::text[],
			$4::text[],
			$5::integer[],
			$6::numeric[],
			$7::text[],
			$8::text[],
			$9::text[],
			$10::date[]
		) AS t(token, broker, exchange, symbol, lot, tick, seg, sec_id, ex_seg, exp)
		ON CONFLICT (instrument_token) DO UPDATE SET
			broker = EXCLUDED.broker,
			exchange = EXCLUDED.exchange,
			tradingsymbol = EXCLUDED.tradingsymbol,
			lot_size = EXCLUDED.lot_size,
			tick_size = EXCLUDED.tick_size,
			segment = EXCLUDED.segment,
			security_id = EXCLUDED.security_id,
			exchange_segment = EXCLUDED.exchange_segment,
			expiry = EXCLUDED.expiry,
			refreshed_at = now();
	`

	_, err := exec.Exec(ctx, query, tokens, brokers, exchanges, symbols, lots, ticks, segments, secIDs, exSegs, expiries)
	return err
}

// InstrumentLotSize resolves the canonical lot size for an
// (exchange, tradingsymbol) pair. Returns domain.ErrNotFound if the
// instrument master has no matching row — e.g. the daily sync job hasn't
// picked it up yet, or the symbol doesn't exist.
func (s *Store) InstrumentLotSize(ctx context.Context, exchange, tradingsymbol string) (int, error) {
	lotSize, err := s.queries.InstrumentLotSize(ctx, sqlcgen.InstrumentLotSizeParams{
		Exchange:      exchange,
		Tradingsymbol: tradingsymbol,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.ErrNotFound
	}
	return int(lotSize), err
}

// InstrumentTickSize resolves the authoritative tick size (> 0) for an
// (exchange, tradingsymbol) pair, preferring Kite rows which carry exact
// exchange tick sizes over brokers that omit or hardcode tick_size.
func (s *Store) InstrumentTickSize(ctx context.Context, exchange, tradingsymbol string) (decimal.Decimal, error) {
	const query = `
SELECT tick_size
FROM instruments
WHERE (
    exchange = $1
    OR ($1 = 'NFO' AND exchange = 'NSE' AND (segment IN ('D', 'NFO', 'NSE_FNO') OR exchange_segment = 'NSE_FNO'))
    OR ($1 = 'NSE' AND exchange = 'NFO')
    OR ($1 = 'BFO' AND exchange = 'BSE' AND (segment IN ('D', 'BFO', 'BSE_FNO') OR exchange_segment = 'BSE_FNO'))
    OR ($1 = 'BSE' AND exchange = 'BFO')
)
  AND (tradingsymbol = $2 OR UPPER(tradingsymbol) = UPPER($2))
  AND tick_size > 0
ORDER BY
    CASE WHEN broker = 'kite' THEN 0 ELSE 1 END,
    CASE WHEN expiry >= CURRENT_DATE THEN 0 ELSE 1 END,
    expiry ASC NULLS LAST
LIMIT 1;`

	var tickSize decimal.Decimal
	err := s.pool.QueryRow(ctx, query, exchange, tradingsymbol).Scan(&tickSize)
	if errors.Is(err, pgx.ErrNoRows) {
		return decimal.Zero, domain.ErrNotFound
	}
	return tickSize, err
}

func canonicalBrokerName(broker string) string {
	b := strings.ToLower(strings.TrimSpace(broker))
	switch b {
	case "angel":
		return "angelone"
	case "kotak":
		return "kotakneo"
	case "zerodha":
		return "kite"
	default:
		return b
	}
}

// InstrumentSecurityIDByBroker resolves native (security_id, exchange_segment, lot_size)
// strictly within the specified broker so shared symbols never leak across brokers.
func (s *Store) InstrumentSecurityIDByBroker(ctx context.Context, broker, exchange, tradingsymbol string) (string, string, int, error) {
	b := canonicalBrokerName(broker)
	row, err := s.queries.InstrumentSecurityIDByBroker(ctx, sqlcgen.InstrumentSecurityIDByBrokerParams{
		Broker:        b,
		Exchange:      exchange,
		Tradingsymbol: tradingsymbol,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, domain.ErrNotFound
	}
	if err != nil {
		return "", "", 0, fmt.Errorf("instrument security id by broker (%s %s:%s): %w", b, exchange, tradingsymbol, err)
	}
	return row.SecurityID, row.ExchangeSegment, int(row.LotSize), nil
}

// InstrumentSymbolBySecurityIDByBroker resolves canonical (exchange, tradingsymbol, lot_size, tick_size)
// from Postgres for a broker's (exchange_segment, security_id). Returns domain.ErrNotFound if absent.
func (s *Store) InstrumentSymbolBySecurityIDByBroker(ctx context.Context, broker, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, error) {
	b := canonicalBrokerName(broker)
	seg := strings.TrimSpace(exchangeSegment)
	secID := strings.TrimSpace(securityID)
	if b == "" || seg == "" || secID == "" {
		return "", "", 0, decimal.Zero, domain.ErrNotFound
	}
	row, err := s.queries.InstrumentSymbolBySecurityIDByBroker(ctx, sqlcgen.InstrumentSymbolBySecurityIDByBrokerParams{
		Broker:          b,
		ExchangeSegment: seg,
		SecurityID:      secID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, decimal.Zero, domain.ErrNotFound
	}
	if err != nil {
		return "", "", 0, decimal.Zero, fmt.Errorf("instrument symbol by security id (%s %s:%s): %w", b, seg, secID, err)
	}
	return row.Exchange, row.Tradingsymbol, int(row.LotSize), row.TickSize, nil
}

// InstrumentSymbolBySecurityID resolves canonical (exchange, tradingsymbol, lot_size, tick_size, broker)
// across brokers for an (exchange_segment, security_id) pair. Returns domain.ErrNotFound if absent.
func (s *Store) InstrumentSymbolBySecurityID(ctx context.Context, exchangeSegment, securityID string) (string, string, int, decimal.Decimal, string, error) {
	seg := strings.TrimSpace(exchangeSegment)
	secID := strings.TrimSpace(securityID)
	if seg == "" || secID == "" {
		return "", "", 0, decimal.Zero, "", domain.ErrNotFound
	}
	row, err := s.queries.InstrumentSymbolBySecurityID(ctx, sqlcgen.InstrumentSymbolBySecurityIDParams{
		ExchangeSegment: seg,
		SecurityID:      secID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, decimal.Zero, "", domain.ErrNotFound
	}
	if err != nil {
		return "", "", 0, decimal.Zero, "", fmt.Errorf("instrument symbol by security id (%s:%s): %w", seg, secID, err)
	}
	return row.Exchange, row.Tradingsymbol, int(row.LotSize), row.TickSize, row.Broker, nil
}

// InstrumentSecurityID resolves native (security_id, exchange_segment, lot_size) for an
// (exchange, tradingsymbol) pair from the instruments table. Returns domain.ErrNotFound
// if no matching row exists.
func (s *Store) InstrumentSecurityID(ctx context.Context, exchange, tradingsymbol string) (string, string, int, error) {
	row, err := s.queries.InstrumentSecurityID(ctx, sqlcgen.InstrumentSecurityIDParams{
		Exchange:      exchange,
		Tradingsymbol: tradingsymbol,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, domain.ErrNotFound
	}
	if err != nil {
		return "", "", 0, err
	}
	return row.SecurityID, row.ExchangeSegment, int(row.LotSize), nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolation
}

func isIPUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == "idx_accounts_ip_address_unique"
}

func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation
}

// AccountRole reports whether id is a master or a follower. Returns
// domain.ErrNotFound if id has no accounts row.
func (s *Store) AccountRole(ctx context.Context, id uuid.UUID) (string, error) {
	role, err := s.queries.AccountRole(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	return role, err
}

// Accounts lists every account (master and follower), joined with its
// follow_link (if any) — the flat, ungrouped view the Accounts page's
// list/detail needs. ids filters to just those accounts; nil returns all.
func (s *Store) Accounts(ctx context.Context, ids []uuid.UUID) ([]domain.Account, error) {
	var userID *uuid.UUID
	if u, ok := domain.UserFromContext(ctx); ok {
		userID = &u.ID
	}
	rows, err := s.queries.Accounts(ctx, sqlcgen.AccountsParams{
		Ids:    ids,
		UserID: userID,
	})
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	accounts := make([]domain.Account, 0, len(rows))
	for _, r := range rows {
		accounts = append(accounts, accountFromRow(r, now))
	}
	return accounts, nil
}

func accountFromRow(r sqlcgen.AccountsRow, now time.Time) domain.Account {
	authStatus := r.AuthStatus
	authError := r.AuthError

	// Dynamically evaluate token expiration:
	// If a token expiration time is recorded, check if it has passed.
	// For brokers requiring mandatory daily sessions (e.g. Zerodha/Kite), missing expiry also implies inactive session.
	// For other brokers (e.g. Dhan, testbroker), an authenticated session without explicit expiry is valid.
	tokenExpired := false
	if r.TokenExpiresAt.Valid {
		tokenExpired = !r.TokenExpiresAt.Time.After(now)
	} else if domain.RequiresDailySession(r.Broker) {
		tokenExpired = true
	}

	if authStatus == "authenticated" && tokenExpired {
		authStatus = "error"
		if authError == "" {
			if r.TokenExpiresAt.Valid {
				authError = fmt.Sprintf("Token expired at %s", r.TokenExpiresAt.Time.In(domain.IST).Format("15:04 IST"))
			} else {
				authError = "Token expired / session inactive"
			}
		}
	}
	if authError != "" {
		authError = domain.SanitizeAuthError(authError)
	}

	status := statusFromAccountStatus(r.Status)
	if authStatus == "error" || r.Status == "error" {
		status = "error"
	} else if authStatus == "pending" || r.Status == "pending" || (authStatus == "unauthenticated" && domain.RequiresDailySession(r.Broker) && !r.TokenExpiresAt.Valid) {
		status = "pending"
	}

	a := domain.Account{
		ID:              r.ID,
		Name:            r.Name,
		Role:            r.Role,
		Broker:          r.Broker,
		BrokerAccountID: r.BrokerUserID,
		ApiKey:          r.ApiKey,
		ApiSecret:       r.ApiSecret,
		Active:          r.Active,
		Status:          status,
		IPAddress:       r.IpAddress,
		AuthStatus:      authStatus,
		AuthError:       authError,
		Enabled:         r.Enabled,
		GroupName:       r.GroupName,
		GroupID:         r.GroupID,
	}
	if r.Role == "follower" {
		a.MasterID = r.MasterID
	}
	if r.CloneFactor.Valid {
		a.CloneFactor = &r.CloneFactor.Decimal
	}
	if r.MaxQtyPerOrder != nil {
		maxQty := int(*r.MaxQtyPerOrder)
		a.MaxQtyPerOrder = &maxQty
	}
	return a
}

// AccountsByUserID lists all accounts (master and follower) belonging to a specific user.
func (s *Store) AccountsByUserID(ctx context.Context, userID uuid.UUID) ([]domain.Account, error) {
	rows, err := s.queries.Accounts(ctx, sqlcgen.AccountsParams{
		Ids:    nil,
		UserID: &userID,
	})
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	accounts := make([]domain.Account, 0, len(rows))
	for _, r := range rows {
		accounts = append(accounts, accountFromRow(r, now))
	}
	return accounts, nil
}

// UpdateFollowLinkTerms updates a follower's clone factor and max
// quantity per order — the Accounts page's edit form. Returns
// domain.ErrNotFound if followerID has no follow_link row.
func (s *Store) UpdateFollowLinkTerms(ctx context.Context, followerID uuid.UUID, cloneFactor decimal.Decimal, maxQtyPerOrder *int) error {
	rowsAffected, err := s.queries.UpdateFollowLinkTerms(ctx, sqlcgen.UpdateFollowLinkTermsParams{
		FollowerID:     followerID,
		CloneFactor:    cloneFactor,
		MaxQtyPerOrder: nullableMaxQtyPtr(maxQtyPerOrder),
	})
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func nullableMaxQtyPtr(v *int) *int32 {
	if v == nil {
		return nil
	}
	v32 := int32(*v)
	return &v32
}

// SetAccountStatus updates an account's status column.
// Returns domain.ErrNotFound if id has no accounts row, or domain.ErrInvalidAccountStatus if status is invalid.
func (s *Store) SetAccountStatus(ctx context.Context, id uuid.UUID, status domain.AccountStatus) error {
	if !status.IsValid() {
		return domain.ErrInvalidAccountStatus
	}
	rowsAffected, err := s.queries.SetAccountStatus(ctx, sqlcgen.SetAccountStatusParams{
		ID:     id,
		Status: string(status),
	})
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// DeleteAccount soft-deletes an account row, releasing its proxy IP while preserving
// order history. Returns domain.ErrConflict if a master has followers or a follower
// is attached to a group. Returns domain.ErrNotFound if id has no active accounts row.
func (s *Store) DeleteAccount(ctx context.Context, id uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	qtx := s.queries.WithTx(tx)

	// 1. Verify account exists and is not already deleted
	acc, err := qtx.AccountAuthInfo(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	} else if err != nil {
		return fmt.Errorf("check account: %w", err)
	}

	// 2. Check group attachments
	if acc.Role == "master" {
		followerCount, err := qtx.CountFollowersByMasterID(ctx, id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check master followers: %w", err)
		}
		if followerCount > 0 {
			return domain.ErrConflict
		}
		// Clean up empty master group
		_, _ = qtx.DeleteGroupByMasterID(ctx, id)
	} else {
		// Follower: check if attached to a group
		_, err := qtx.GroupIDForFollower(ctx, id)
		if err == nil {
			return domain.ErrConflict
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check follower group: %w", err)
		}
	}

	// 3. Clear portfolio caches
	_ = qtx.ClearAccountPositions(ctx, id)
	_ = qtx.ClearAccountHoldings(ctx, id)
	_ = qtx.ClearAccountMargins(ctx, id)

	// 4. Soft-delete the account
	rowsAffected, err := qtx.SoftDeleteAccount(ctx, id)
	if err != nil {
		return fmt.Errorf("soft delete account: %w", err)
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}

	return tx.Commit(ctx)
}

// DeleteFollowLink detaches a follower from its group without deleting
// the account itself — the Accounts page's "remove from group" action.
// Returns domain.ErrNotFound if followerID has no follow_link row.
func (s *Store) DeleteFollowLink(ctx context.Context, followerID uuid.UUID) error {
	rowsAffected, err := s.queries.DeleteFollowLink(ctx, followerID)
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SwitchAccountRoleParams contains options for switching an account's role.
type SwitchAccountRoleParams = domain.SwitchAccountRoleParams

// SwitchAccountRoleResult contains metadata after a role switch for lifecycle management.
type SwitchAccountRoleResult = domain.SwitchAccountRoleResult

// SwitchAccountRole atomically switches an account's role between 'master' and 'follower'.
func (s *Store) SwitchAccountRole(ctx context.Context, params domain.SwitchAccountRoleParams) (domain.SwitchAccountRoleResult, error) {
	if params.TargetRole != "master" && params.TargetRole != "follower" {
		return SwitchAccountRoleResult{}, fmt.Errorf("invalid target role: %s", params.TargetRole)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return SwitchAccountRoleResult{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	qtx := s.queries.WithTx(tx)

	acc, err := qtx.AccountAuthInfo(ctx, params.AccountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SwitchAccountRoleResult{}, domain.ErrNotFound
	} else if err != nil {
		return SwitchAccountRoleResult{}, fmt.Errorf("check account: %w", err)
	}

	if acc.Role == params.TargetRole {
		return SwitchAccountRoleResult{}, fmt.Errorf("%w: account already has role %s", domain.ErrConflict, params.TargetRole)
	}

	res := SwitchAccountRoleResult{
		PreviousRole: acc.Role,
		NewRole:      params.TargetRole,
		Broker:       acc.Broker,
		AuthStatus:   acc.AuthStatus,
		HadIP:        acc.IpAddress,
		NewIP:        acc.IpAddress,
	}

	var aActive bool
	err = tx.QueryRow(ctx, "SELECT active FROM accounts WHERE id = $1 AND deleted_at IS NULL", params.AccountID).Scan(&aActive)
	if err == nil {
		res.Active = aActive
	}

	if params.TargetRole == "master" {
		// Follower -> Master: detach from current group if any
		_, _ = qtx.DeleteFollowLink(ctx, params.AccountID)

		setIP := params.ReleaseIP
		targetIP := ""
		if !params.ReleaseIP {
			targetIP = acc.IpAddress
		} else {
			res.NewIP = ""
		}

		rows, err := qtx.SetAccountRoleAndIP(ctx, sqlcgen.SetAccountRoleAndIPParams{
			ID:        params.AccountID,
			Column2:   "master",
			SetIp:     setIP,
			IpAddress: targetIP,
		})
		if err != nil {
			return SwitchAccountRoleResult{}, fmt.Errorf("update account role to master: %w", err)
		}
		if rows == 0 {
			return SwitchAccountRoleResult{}, domain.ErrNotFound
		}
	} else {
		// Master -> Follower:
		// Check if master group has followers attached.
		followerCount, err := qtx.CountFollowersByMasterID(ctx, params.AccountID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return SwitchAccountRoleResult{}, fmt.Errorf("check master followers: %w", err)
		}
		if followerCount > 0 {
			return SwitchAccountRoleResult{}, fmt.Errorf("%w: cannot switch master to follower: group has %d followers attached; reassign group master or detach followers first", domain.ErrConflict, followerCount)
		}

		// Delete empty group belonging to this master (if any)
		_, _ = qtx.DeleteGroupByMasterID(ctx, params.AccountID)

		res.NewIP = params.IPAddress
		rows, err := qtx.SetAccountRoleAndIP(ctx, sqlcgen.SetAccountRoleAndIPParams{
			ID:        params.AccountID,
			Column2:   "follower",
			SetIp:     true,
			IpAddress: params.IPAddress,
		})
		if err != nil {
			return SwitchAccountRoleResult{}, fmt.Errorf("update account role to follower: %w", err)
		}
		if rows == 0 {
			return SwitchAccountRoleResult{}, domain.ErrNotFound
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return SwitchAccountRoleResult{}, fmt.Errorf("commit tx: %w", err)
	}

	return res, nil
}

// SetAccountName updates an account's name.
func (s *Store) SetAccountName(ctx context.Context, id uuid.UUID, name string) error {
	rowsAffected, err := s.queries.SetAccountName(ctx, sqlcgen.SetAccountNameParams{
		ID:   id,
		Name: name,
	})
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetAccountIPAddress updates an account's IP address (IPv4 or IPv6).
func (s *Store) SetAccountIPAddress(ctx context.Context, id uuid.UUID, ip string) error {
	rowsAffected, err := s.queries.SetAccountIPAddress(ctx, sqlcgen.SetAccountIPAddressParams{
		ID:        id,
		IpAddress: ip,
	})
	if isIPUniqueViolation(err) {
		return domain.ErrIPAlreadyAssigned
	}
	if isUniqueViolation(err) {
		return domain.ErrDuplicate
	}
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetAccountAPIKey updates an account's Kite Connect API key.
func (s *Store) SetAccountAPIKey(ctx context.Context, id uuid.UUID, apiKey string) error {
	rowsAffected, err := s.queries.SetAccountAPIKey(ctx, sqlcgen.SetAccountAPIKeyParams{
		ID:     id,
		ApiKey: apiKey,
	})
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetAccountAPISecret updates an account's Kite Connect API secret.
func (s *Store) SetAccountAPISecret(ctx context.Context, id uuid.UUID, apiSecret string) error {
	rowsAffected, err := s.queries.SetAccountAPISecret(ctx, sqlcgen.SetAccountAPISecretParams{
		ID:        id,
		ApiSecret: apiSecret,
	})
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// PendingFollowerOrders returns follower orders still awaiting terminal status created before cutoff.
func (s *Store) PendingFollowerOrders(ctx context.Context, cutoff time.Time) ([]domain.FollowerOrder, error) {
	rows, err := s.queries.PendingFollowerOrders(ctx, pgtype.Timestamptz{Time: cutoff, Valid: true})
	if err != nil {
		return nil, err
	}
	orders := make([]domain.FollowerOrder, 0, len(rows))
	for _, r := range rows {
		orders = append(orders, toFollowerOrder(r))
	}
	return orders, nil
}

// BrokerReadiness evaluates live pre-market readiness of all active master and follower accounts.
func (s *Store) BrokerReadiness(ctx context.Context) (domain.BrokerReadinessSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, broker_user_id, role, auth_status, auth_error, token_expires_at, broker
		FROM accounts
		WHERE deleted_at IS NULL AND active = true
		ORDER BY role ASC, name ASC
	`)
	if err != nil {
		return domain.BrokerReadinessSummary{}, fmt.Errorf("query broker readiness: %w", err)
	}
	defer rows.Close()

	now := time.Now().UTC()
	var summary domain.BrokerReadinessSummary
	summary.AttentionAccounts = make([]domain.AttentionAccount, 0)

	for rows.Next() {
		var (
			id             uuid.UUID
			name           string
			brokerUserID   string
			role           string
			authStatus     string
			authError      string
			tokenExpiresAt pgtype.Timestamptz
			broker         string
		)
		if err := rows.Scan(&id, &name, &brokerUserID, &role, &authStatus, &authError, &tokenExpiresAt, &broker); err != nil {
			return domain.BrokerReadinessSummary{}, fmt.Errorf("scan broker readiness: %w", err)
		}

		var expiresAt *time.Time
		if tokenExpiresAt.Valid {
			t := tokenExpiresAt.Time.In(domain.IST)
			expiresAt = &t
		}

		tokenExpired := false
		if tokenExpiresAt.Valid {
			tokenExpired = !tokenExpiresAt.Time.After(now)
		} else if domain.RequiresDailySession(broker) {
			tokenExpired = true
		}

		isReady := authStatus == "authenticated" && !tokenExpired

		if role == "master" {
			if isReady {
				summary.MasterReady = true
			}
		} else {
			summary.TotalFollowers++
			if isReady {
				summary.FollowersReady++
			}
		}

		if !isReady {
			effectiveAuthStatus := authStatus
			effectiveAuthError := authError

			if effectiveAuthStatus == "authenticated" {
				effectiveAuthStatus = "error"
				if effectiveAuthError == "" {
					if expiresAt != nil {
						effectiveAuthError = fmt.Sprintf("Token expired at %s", expiresAt.Format("15:04 IST"))
					} else {
						effectiveAuthError = "Token expired / session inactive"
					}
				}
			}
			if effectiveAuthError != "" {
				effectiveAuthError = domain.SanitizeAuthError(effectiveAuthError)
			}

			summary.AttentionAccounts = append(summary.AttentionAccounts, domain.AttentionAccount{
				ID:              id,
				Name:            name,
				BrokerAccountID: brokerUserID,
				Role:            role,
				AuthStatus:      effectiveAuthStatus,
				AuthError:       effectiveAuthError,
				TokenExpiresAt:  expiresAt,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return domain.BrokerReadinessSummary{}, err
	}

	return summary, nil
}

// ListRecentOrderIssues returns recent follower orders that failed, were rejected, or had sizing discrepancies.
func (s *Store) ListRecentOrderIssues(ctx context.Context, limit, offset int) ([]domain.OrderIssue, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	const countQuery = `
		SELECT COUNT(*)::int
		FROM follower_orders fo
		WHERE fo.terminal_status IN ('REJECTED', 'CANCELLED')
		   OR fo.sizing_reason != 0
		   OR (fo.last_error IS NOT NULL AND fo.last_error != '')
	`
	var total int
	if err := s.pool.QueryRow(ctx, countQuery).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count order issues: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT fo.id, fo.created_at, COALESCE(a.name, ''), COALESCE(a.broker_user_id, ''),
		       fo.tradingsymbol, fo.exchange, fo.intended_qty, COALESCE(fo.placed_qty, 0),
		       fo.sizing_reason, COALESCE(fo.terminal_status, ''), COALESCE(fo.last_error, '')
		FROM follower_orders fo
		LEFT JOIN accounts a ON fo.follower_id = a.id
		WHERE fo.terminal_status IN ('REJECTED', 'CANCELLED')
		   OR fo.sizing_reason != 0
		   OR (fo.last_error IS NOT NULL AND fo.last_error != '')
		ORDER BY fo.created_at DESC, fo.id DESC
		LIMIT $1 OFFSET $2
	`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("query order issues: %w", err)
	}
	defer rows.Close()

	var issues []domain.OrderIssue
	for rows.Next() {
		var (
			id              int64
			createdAt       time.Time
			followerName    string
			brokerUserID    string
			symbol          string
			exchange        string
			intendedQty     int
			placedQty       int
			sizingReasonInt int
			terminalStatus  string
			lastError       string
		)
		if err := rows.Scan(
			&id, &createdAt, &followerName, &brokerUserID,
			&symbol, &exchange, &intendedQty, &placedQty,
			&sizingReasonInt, &terminalStatus, &lastError,
		); err != nil {
			return nil, 0, fmt.Errorf("scan order issue: %w", err)
		}

		reasonStr := domain.SizingReason(sizingReasonInt).String()
		issues = append(issues, domain.OrderIssue{
			ID:              id,
			CreatedAt:       createdAt.In(domain.IST),
			FollowerName:    followerName,
			BrokerAccountID: brokerUserID,
			Tradingsymbol:   symbol,
			Exchange:        exchange,
			IntendedQty:     intendedQty,
			PlacedQty:       placedQty,
			SizingReason:    reasonStr,
			TerminalStatus:  terminalStatus,
			LastError:       lastError,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	return issues, total, nil
}
