package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"envoytrade/internal/domain"
	"envoytrade/internal/store/postgres/sqlcgen"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// CreateUser inserts a new user record.
func (s *Store) CreateUser(ctx context.Context, id uuid.UUID, email, username, name, passwordHash, role string) error {
	err := s.queries.CreateUser(ctx, sqlcgen.CreateUserParams{
		ID:           id,
		Email:        email,
		Username:     username,
		Name:         name,
		PasswordHash: passwordHash,
		Role:         role,
	})
	if isUniqueViolation(err) {
		return domain.ErrDuplicate
	}
	return err
}

// CreateUserWithConsents atomically creates a user and records their initial consent rows.
func (s *Store) CreateUserWithConsents(ctx context.Context, id uuid.UUID, email, username, name, passwordHash, role string, consents []domain.ConsentRecord) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin create user tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.queries.WithTx(tx).CreateUser(ctx, sqlcgen.CreateUserParams{
		ID:           id,
		Email:        email,
		Username:     username,
		Name:         name,
		PasswordHash: passwordHash,
		Role:         role,
	}); err != nil {
		if isUniqueViolation(err) {
			return domain.ErrDuplicate
		}
		return fmt.Errorf("insert user: %w", err)
	}

	if err := insertConsentsTx(ctx, tx, id, email, consents); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit create user tx: %w", err)
	}
	return nil
}

// RecordUserConsents appends immutable consent records for an existing user.
func (s *Store) RecordUserConsents(ctx context.Context, userID uuid.UUID, emailSnapshot string, consents []domain.ConsentRecord) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin record consents tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := insertConsentsTx(ctx, tx, userID, emailSnapshot, consents); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit record consents tx: %w", err)
	}
	return nil
}

func insertConsentsTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID, emailSnapshot string, consents []domain.ConsentRecord) error {
	const q = `
INSERT INTO user_consents (
	user_id, subject_user_id, email_snapshot, consent_type, document_version, ip_address, user_agent, source
) VALUES ($1, $1, $2, $3, $4, $5, $6, $7);`
	for _, c := range consents {
		source := c.Source
		if source == "" {
			source = "web_signup"
		}
		if _, err := tx.Exec(ctx, q, userID, emailSnapshot, c.ConsentType, c.DocumentVersion, c.IPAddress, c.UserAgent, source); err != nil {
			return fmt.Errorf("insert user_consent (%s): %w", c.ConsentType, err)
		}
	}
	return nil
}

// HasCurrentConsent reports whether userID has an accepted consent row matching consentType and version.
func (s *Store) HasCurrentConsent(ctx context.Context, userID uuid.UUID, consentType, version string) (bool, error) {
	const q = `
SELECT EXISTS (
	SELECT 1 FROM user_consents
	WHERE user_id = $1 AND consent_type = $2 AND document_version = $3
);`
	var exists bool
	if err := s.pool.QueryRow(ctx, q, userID, consentType, version).Scan(&exists); err != nil {
		return false, fmt.Errorf("check user consent: %w", err)
	}
	return exists, nil
}

// ListUserConsents returns all consent records for userID ordered newest-first.
func (s *Store) ListUserConsents(ctx context.Context, userID uuid.UUID) ([]domain.UserConsent, error) {
	const q = `
SELECT id, user_id, subject_user_id, email_snapshot, consent_type, document_version, ip_address, user_agent, source, accepted_at
FROM user_consents
WHERE user_id = $1
ORDER BY accepted_at DESC, id DESC;`
	rows, err := s.pool.Query(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("list user consents: %w", err)
	}
	defer rows.Close()

	var out []domain.UserConsent
	for rows.Next() {
		var c domain.UserConsent
		var acceptedAt pgtype.Timestamptz
		if err := rows.Scan(
			&c.ID,
			&c.UserID,
			&c.SubjectUserID,
			&c.EmailSnapshot,
			&c.ConsentType,
			&c.DocumentVersion,
			&c.IPAddress,
			&c.UserAgent,
			&c.Source,
			&acceptedAt,
		); err != nil {
			return nil, fmt.Errorf("scan user consent: %w", err)
		}
		if acceptedAt.Valid {
			c.AcceptedAt = acceptedAt.Time.In(domain.IST)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetUserByEmail finds a user by their email address (case-insensitive).
func (s *Store) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	row, err := s.queries.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	var limits map[string]int
	if len(row.BrokerIpLimits) > 0 {
		_ = json.Unmarshal(row.BrokerIpLimits, &limits)
	}
	return &domain.User{
		ID:             row.ID,
		Email:          row.Email,
		Username:       row.Username,
		Name:           row.Name,
		Phone:          row.Phone,
		Address:        row.Address,
		GSTNumber:      row.GstNumber,
		PasswordHash:   row.PasswordHash,
		Role:           row.Role,
		Active:         row.Active,
		TotpSecret:     row.TotpSecret,
		TotpEnabled:    row.TotpEnabled,
		MaxIPs:         int(row.MaxIps),
		BrokerIPLimits: limits,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}, nil
}

// GetUserByUsername finds a user by their username (case-insensitive).
func (s *Store) GetUserByUsername(ctx context.Context, username string) (*domain.User, error) {
	row, err := s.queries.GetUserByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	var limits map[string]int
	if len(row.BrokerIpLimits) > 0 {
		_ = json.Unmarshal(row.BrokerIpLimits, &limits)
	}
	return &domain.User{
		ID:             row.ID,
		Email:          row.Email,
		Username:       row.Username,
		Name:           row.Name,
		Phone:          row.Phone,
		Address:        row.Address,
		GSTNumber:      row.GstNumber,
		PasswordHash:   row.PasswordHash,
		Role:           row.Role,
		Active:         row.Active,
		TotpSecret:     row.TotpSecret,
		TotpEnabled:    row.TotpEnabled,
		MaxIPs:         int(row.MaxIps),
		BrokerIPLimits: limits,
		CreatedAt:      row.CreatedAt.Time,
		UpdatedAt:      row.UpdatedAt.Time,
	}, nil
}

// GetUserByID finds a user by their primary key UUID.
func (s *Store) GetUserByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	const query = `
SELECT id, email, username, name, phone, address, gst_number, password_hash,
       totp_secret, totp_enabled, role, active, max_ips, broker_ip_limits,
       created_at, updated_at
FROM users
WHERE id = $1;`

	var (
		u                 domain.User
		brokerLimitsBytes []byte
		createdAt         pgtype.Timestamptz
		updatedAt         pgtype.Timestamptz
	)
	err := s.pool.QueryRow(ctx, query, id).Scan(
		&u.ID,
		&u.Email,
		&u.Username,
		&u.Name,
		&u.Phone,
		&u.Address,
		&u.GSTNumber,
		&u.PasswordHash,
		&u.TotpSecret,
		&u.TotpEnabled,
		&u.Role,
		&u.Active,
		&u.MaxIPs,
		&brokerLimitsBytes,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	if len(brokerLimitsBytes) > 0 {
		var limits map[string]int
		if err := json.Unmarshal(brokerLimitsBytes, &limits); err == nil {
			u.BrokerIPLimits = limits
		}
	}
	if createdAt.Valid {
		u.CreatedAt = createdAt.Time.In(domain.IST)
	}
	if updatedAt.Valid {
		u.UpdatedAt = updatedAt.Time.In(domain.IST)
	}
	return &u, nil
}

// UpdateUserProfile updates a user's editable profile information.
func (s *Store) UpdateUserProfile(ctx context.Context, id uuid.UUID, email, username, name, phone, address, gstNumber string) error {
	err := s.queries.UpdateUserProfile(ctx, sqlcgen.UpdateUserProfileParams{
		ID:        id,
		Email:     email,
		Username:  username,
		Name:      name,
		Phone:     phone,
		Address:   address,
		GstNumber: gstNumber,
	})
	if isUniqueViolation(err) {
		return domain.ErrDuplicate
	}
	return err
}

// UpdateUserPassword updates the password hash for a given user.
func (s *Store) UpdateUserPassword(ctx context.Context, id uuid.UUID, passwordHash string) error {
	return s.queries.UpdateUserPassword(ctx, sqlcgen.UpdateUserPasswordParams{
		ID:           id,
		PasswordHash: passwordHash,
	})
}

// CountUsers returns the total count of users registered.
func (s *Store) CountUsers(ctx context.Context) (int64, error) {
	return s.queries.CountUsers(ctx)
}

// CreateSession creates a new session associated with a user.
func (s *Store) CreateSession(ctx context.Context, tokenHash string, userID uuid.UUID, ip, userAgent string, expiresAt time.Time) error {
	var ipPtr, uaPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	if userAgent != "" {
		uaPtr = &userAgent
	}
	return s.queries.CreateSession(ctx, sqlcgen.CreateSessionParams{
		TokenHash: tokenHash,
		UserID:    userID,
		IpAddress: ipPtr,
		UserAgent: uaPtr,
		ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
}

// GetSessionWithUser retrieves an active, unexpired session and its associated user by token hash.
func (s *Store) GetSessionWithUser(ctx context.Context, tokenHash string) (*domain.SessionWithUser, error) {
	const query = `
SELECT s.id, s.token_hash, s.user_id, s.ip_address, s.user_agent,
       s.expires_at, s.created_at, s.last_seen_at,
       u.email, u.username, u.name, u.phone, u.address, u.gst_number, u.role, u.active, u.totp_enabled
FROM sessions s
JOIN users u ON u.id = s.user_id
WHERE s.token_hash = $1 AND s.expires_at > now();`

	var (
		sessWithUser domain.SessionWithUser
		expiresAt    pgtype.Timestamptz
		sessCreated  pgtype.Timestamptz
		lastSeenAt   pgtype.Timestamptz
	)

	err := s.pool.QueryRow(ctx, query, tokenHash).Scan(
		&sessWithUser.Session.ID,
		&sessWithUser.Session.TokenHash,
		&sessWithUser.Session.UserID,
		&sessWithUser.Session.IPAddress,
		&sessWithUser.Session.UserAgent,
		&expiresAt,
		&sessCreated,
		&lastSeenAt,
		&sessWithUser.User.Email,
		&sessWithUser.User.Username,
		&sessWithUser.User.Name,
		&sessWithUser.User.Phone,
		&sessWithUser.User.Address,
		&sessWithUser.User.GSTNumber,
		&sessWithUser.User.Role,
		&sessWithUser.User.Active,
		&sessWithUser.User.TotpEnabled,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	sessWithUser.User.ID = sessWithUser.Session.UserID
	if expiresAt.Valid {
		sessWithUser.Session.ExpiresAt = expiresAt.Time
	}
	if sessCreated.Valid {
		sessWithUser.Session.CreatedAt = sessCreated.Time
	}
	if lastSeenAt.Valid {
		sessWithUser.Session.LastSeenAt = lastSeenAt.Time
	}
	return &sessWithUser, nil
}

// TouchSession updates the session's last_seen_at and sets a new expiration timestamp.
func (s *Store) TouchSession(ctx context.Context, tokenHash string, newExpiry time.Time) error {
	_, err := s.queries.TouchSession(ctx, sqlcgen.TouchSessionParams{
		TokenHash: tokenHash,
		ExpiresAt: pgtype.Timestamptz{Time: newExpiry, Valid: true},
	})
	return err
}

// DeleteSession revokes a session by its token hash.
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.queries.DeleteSession(ctx, tokenHash)
	return err
}

// DeleteOtherSessions invalidates all sessions for a user except the given token hash.
func (s *Store) DeleteOtherSessions(ctx context.Context, userID uuid.UUID, tokenHash string) error {
	_, err := s.queries.DeleteOtherSessions(ctx, sqlcgen.DeleteOtherSessionsParams{
		UserID:    userID,
		TokenHash: tokenHash,
	})
	return err
}

// DeleteExpiredSessions cleans up sessions that have passed their expiration time.
func (s *Store) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	return s.queries.DeleteExpiredSessions(ctx)
}

// ListUsers returns a paginated summary of platform users and total user count.
func (s *Store) ListUsers(ctx context.Context, limit, offset int) ([]domain.UserSummary, int, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	const countQuery = `SELECT COUNT(*)::int FROM users;`
	var total int
	if err := s.pool.QueryRow(ctx, countQuery).Scan(&total); err != nil {
		return nil, 0, err
	}

	const listQuery = `
SELECT 
    u.id, u.email, u.username, u.name, u.role, u.active, u.phone,
    u.max_ips, u.broker_ip_limits,
    u.created_at, u.updated_at,
    COUNT(DISTINCT a.id)::int AS account_count,
    COUNT(DISTINCT s.id)::int AS session_count
FROM users u
LEFT JOIN accounts a ON a.user_id = u.id AND a.deleted_at IS NULL
LEFT JOIN sessions s ON s.user_id = u.id AND s.expires_at > now()
GROUP BY u.id
ORDER BY u.created_at DESC
LIMIT $1 OFFSET $2;`

	rows, err := s.pool.Query(ctx, listQuery, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var result []domain.UserSummary
	for rows.Next() {
		var (
			u                 domain.UserSummary
			brokerLimitsBytes []byte
			createdAt         pgtype.Timestamptz
			updatedAt         pgtype.Timestamptz
		)
		if err := rows.Scan(
			&u.ID,
			&u.Email,
			&u.Username,
			&u.Name,
			&u.Role,
			&u.Active,
			&u.Phone,
			&u.MaxIPs,
			&brokerLimitsBytes,
			&createdAt,
			&updatedAt,
			&u.AccountCount,
			&u.SessionCount,
		); err != nil {
			return nil, 0, err
		}
		if len(brokerLimitsBytes) > 0 {
			var limits map[string]int
			if err := json.Unmarshal(brokerLimitsBytes, &limits); err == nil {
				u.BrokerIPLimits = limits
			}
		}
		if createdAt.Valid {
			u.CreatedAt = createdAt.Time.In(domain.IST)
		}
		if updatedAt.Valid {
			u.UpdatedAt = updatedAt.Time.In(domain.IST)
		}
		result = append(result, u)
	}
	return result, total, rows.Err()
}

// UpdateUserRoleAndStatus updates a user's role, active status, and/or account/IP quotas.
func (s *Store) UpdateUserRoleAndStatus(ctx context.Context, userID uuid.UUID, role string, active *bool, maxIPs *int, brokerIPLimits map[string]int) error {
	var brokerLimitsJSON *string
	if brokerIPLimits != nil {
		data, err := json.Marshal(brokerIPLimits)
		if err != nil {
			return err
		}
		str := string(data)
		brokerLimitsJSON = &str
	}

	const query = `
UPDATE users SET
    role = CASE WHEN $2::text != '' THEN $2::text ELSE role END,
    active = CASE WHEN $3::boolean IS NOT NULL THEN $3::boolean ELSE active END,
    max_ips = CASE WHEN $4::int IS NOT NULL THEN $4::int ELSE max_ips END,
    broker_ip_limits = CASE WHEN $5::text IS NOT NULL THEN $5::jsonb ELSE broker_ip_limits END,
    updated_at = now()
WHERE id = $1;`

	tag, err := s.pool.Exec(ctx, query, userID, role, active, maxIPs, brokerLimitsJSON)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// CheckAccountQuota checks whether user has exceeded global max_ips or broker-specific account quota.
func (s *Store) CheckAccountQuota(ctx context.Context, userID uuid.UUID, broker string) error {
	const userQuery = `
SELECT 
    u.max_ips,
    u.broker_ip_limits,
    COUNT(a.id)::int AS total_used
FROM users u
LEFT JOIN accounts a 
       ON a.user_id = u.id 
      AND a.deleted_at IS NULL
WHERE u.id = $1
GROUP BY u.id, u.max_ips, u.broker_ip_limits;`

	var (
		maxIPs          int
		brokerLimitsRaw []byte
		totalUsed       int
	)
	err := s.pool.QueryRow(ctx, userQuery, userID).Scan(&maxIPs, &brokerLimitsRaw, &totalUsed)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}

	// -1 on max_ips unrestricts all types.
	if maxIPs == -1 {
		return nil
	}

	// Any value >= 0 enforces totalUsed < maxIPs.
	if totalUsed >= maxIPs {
		return domain.ErrAccountQuotaExceeded
	}

	var limits map[string]int
	if len(brokerLimitsRaw) > 0 {
		_ = json.Unmarshal(brokerLimitsRaw, &limits)
	}

	targetBroker := strings.ToLower(strings.TrimSpace(broker))
	if targetBroker == "" {
		targetBroker = "kite"
	}

	brokerLimit := limits[targetBroker]
	generalLimit := limits["general"]

	// For individual types, 0 is 0 IP, not infinity.
	if brokerLimit <= 0 && generalLimit <= 0 {
		return domain.ErrBrokerAccountQuotaExceeded
	}

	const brokerCountsQuery = `
SELECT 
    LOWER(COALESCE(a.broker, 'kite')) AS broker,
    COUNT(a.id)::int AS count
FROM accounts a
WHERE a.user_id = $1 AND a.deleted_at IS NULL
GROUP BY LOWER(COALESCE(a.broker, 'kite'));`

	rows, err := s.pool.Query(ctx, brokerCountsQuery, userID)
	if err != nil {
		return err
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var b string
		var cnt int
		if err := rows.Scan(&b, &cnt); err != nil {
			return err
		}
		counts[b] = cnt
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if counts[targetBroker] < brokerLimit {
		return nil
	}

	excessUsed := 0
	for b, count := range counts {
		dedicated := limits[b]
		if count > dedicated {
			excessUsed += (count - dedicated)
		}
	}

	if excessUsed >= generalLimit {
		return domain.ErrBrokerAccountQuotaExceeded
	}

	return nil
}

// ListUserSessions returns active unexpired sessions for a specific user.
func (s *Store) ListUserSessions(ctx context.Context, userID uuid.UUID) ([]domain.Session, error) {
	const query = `
SELECT id, token_hash, user_id, ip_address, user_agent, expires_at, created_at, last_seen_at
FROM sessions
WHERE user_id = $1 AND expires_at > now()
ORDER BY last_seen_at DESC;`

	rows, err := s.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []domain.Session
	for rows.Next() {
		var (
			sess       domain.Session
			expiresAt  pgtype.Timestamptz
			createdAt  pgtype.Timestamptz
			lastSeenAt pgtype.Timestamptz
		)
		if err := rows.Scan(
			&sess.ID,
			&sess.TokenHash,
			&sess.UserID,
			&sess.IPAddress,
			&sess.UserAgent,
			&expiresAt,
			&createdAt,
			&lastSeenAt,
		); err != nil {
			return nil, err
		}
		if expiresAt.Valid {
			sess.ExpiresAt = expiresAt.Time.In(domain.IST)
		}
		if createdAt.Valid {
			sess.CreatedAt = createdAt.Time.In(domain.IST)
		}
		if lastSeenAt.Valid {
			sess.LastSeenAt = lastSeenAt.Time.In(domain.IST)
		}
		sessions = append(sessions, sess)
	}
	return sessions, rows.Err()
}

// RevokeAllUserSessions revokes all sessions for a specific user.
func (s *Store) RevokeAllUserSessions(ctx context.Context, userID uuid.UUID) (int64, error) {
	const query = `DELETE FROM sessions WHERE user_id = $1;`
	tag, err := s.pool.Exec(ctx, query, userID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// DeleteUser atomically deletes a platform user and all owned sessions, groups,
// follow links, and portfolio caches. Accounts with no order/audit history are
// hard-deleted; accounts referenced by master_fills, follower_orders, or
// order_events are soft-deleted, scrubbed of credentials/IP, and detached
// (user_id = NULL) so historical audit records remain intact.
// Returns all affected account IDs for in-memory broker/ticker/worker cleanup.
func (s *Store) DeleteUser(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var role string
	if err := tx.QueryRow(ctx, `SELECT role FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&role); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("lock user: %w", err)
	}

	var accountIDs []uuid.UUID
	accRows, err := tx.Query(ctx, `SELECT id FROM accounts WHERE user_id = $1`, userID)
	if err != nil {
		return nil, fmt.Errorf("list user accounts: %w", err)
	}
	for accRows.Next() {
		var id uuid.UUID
		if err := accRows.Scan(&id); err != nil {
			accRows.Close()
			return nil, fmt.Errorf("scan user account: %w", err)
		}
		accountIDs = append(accountIDs, id)
	}
	if err := accRows.Err(); err != nil {
		accRows.Close()
		return nil, fmt.Errorf("iterate user accounts: %w", err)
	}
	accRows.Close()

	var groupIDs []uuid.UUID
	grpRows, err := tx.Query(ctx, `SELECT id FROM groups WHERE user_id = $1 OR master_id = ANY($2::uuid[])`, userID, accountIDs)
	if err != nil {
		return nil, fmt.Errorf("list user groups: %w", err)
	}
	for grpRows.Next() {
		var id uuid.UUID
		if err := grpRows.Scan(&id); err != nil {
			grpRows.Close()
			return nil, fmt.Errorf("scan user group: %w", err)
		}
		groupIDs = append(groupIDs, id)
	}
	if err := grpRows.Err(); err != nil {
		grpRows.Close()
		return nil, fmt.Errorf("iterate user groups: %w", err)
	}
	grpRows.Close()

	if len(accountIDs) > 0 || len(groupIDs) > 0 {
		if _, err := tx.Exec(ctx,
			`DELETE FROM follow_links WHERE follower_id = ANY($1::uuid[]) OR group_id = ANY($2::uuid[])`,
			accountIDs, groupIDs,
		); err != nil {
			return nil, fmt.Errorf("delete follow_links: %w", err)
		}
	}

	if len(groupIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM groups WHERE id = ANY($1::uuid[])`, groupIDs); err != nil {
			return nil, fmt.Errorf("delete groups: %w", err)
		}
	}

	if len(accountIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM account_positions WHERE account_id = ANY($1::uuid[])`, accountIDs); err != nil {
			return nil, fmt.Errorf("delete account_positions: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM account_holdings WHERE account_id = ANY($1::uuid[])`, accountIDs); err != nil {
			return nil, fmt.Errorf("delete account_holdings: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM account_margins WHERE account_id = ANY($1::uuid[])`, accountIDs); err != nil {
			return nil, fmt.Errorf("delete account_margins: %w", err)
		}

		// Soft-delete, scrub credentials/IP, and detach accounts that have order/audit history
		// so deleting the user row does not trigger a FK violation from ON DELETE CASCADE.
		if _, err := tx.Exec(ctx, `
			UPDATE accounts
			SET user_id = NULL,
			    deleted_at = COALESCE(deleted_at, now()),
			    ip_address = '',
			    active = false,
			    api_key = '',
			    api_secret = '',
			    encrypted_password = '',
			    encrypted_totp_secret = '',
			    access_token = '',
			    token_expires_at = NULL,
			    auth_status = 'unauthenticated',
			    auth_error = '',
			    updated_at = now()
			WHERE id = ANY($1::uuid[])
			  AND (
			    EXISTS (SELECT 1 FROM master_fills mf WHERE mf.master_id = accounts.id)
			    OR EXISTS (SELECT 1 FROM follower_orders fo WHERE fo.follower_id = accounts.id)
			    OR EXISTS (SELECT 1 FROM order_events oe WHERE oe.account_id = accounts.id)
			  )
		`, accountIDs); err != nil {
			return nil, fmt.Errorf("soft-delete history-bearing accounts: %w", err)
		}

		// Hard-delete remaining accounts owned by the user that have no order/audit history.
		if _, err := tx.Exec(ctx, `DELETE FROM accounts WHERE id = ANY($1::uuid[]) AND user_id = $2`, accountIDs, userID); err != nil {
			return nil, fmt.Errorf("hard-delete clean accounts: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID); err != nil {
		return nil, fmt.Errorf("delete sessions: %w", err)
	}

	tag, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	if err != nil {
		return nil, fmt.Errorf("delete user: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, domain.ErrNotFound
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return accountIDs, nil
}
