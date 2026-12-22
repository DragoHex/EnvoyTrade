package httpapi_test

import (
	"context"
	"os"
	"time"

	"envoytrade/internal/domain"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

func init() {
	if os.Getenv("ENCRYPTION_KEY") == "" {
		_ = os.Setenv("ENCRYPTION_KEY", "envoytrade-test-encryption-key-32b")
	}
}

// stubStore is a hand-written fake satisfying httpapi.GroupsStore,
// httpapi.AccountsStore, and httpapi.ActionsStore — same style as
// internal/kite/callback's fakes (no mock framework).
type stubStore struct {
	groups    []domain.GroupSummary
	groupsErr error
	createGroupErr error
	updateGroupErr error

	detail       domain.GroupDetail
	detailErr    error
	groupDetails map[uuid.UUID]domain.GroupDetail

	setEnabledErr  error
	setEnabledArgs []setEnabledCall

	setActiveErr  error
	setActiveArgs []setActiveCall

	latestFill    domain.MasterFill
	latestFillErr error

	resolveMasterID    uuid.UUID
	resolveMasterIDErr error

	accounts    []domain.Account
	accountsErr error
	accountsIDs []uuid.UUID // last ids arg getAccounts was called with

	accountRoles   map[uuid.UUID]string // AccountRole returns domain.ErrNotFound if id absent
	accountRoleErr error

	createAccountErr               error
	createAccountWithCredentialsID uuid.UUID
	createAccountArgs              []createAccountCall

	createFollowLinkErr  error
	createFollowLinkArgs []domain.FollowLink

	createFollowLinksBatchErr  error
	createFollowLinksBatchArgs [][]domain.FollowLink

	updateFollowLinkTermsErr  error
	updateFollowLinkTermsArgs []updateFollowLinkTermsCall

	setStatusErr  error
	setStatusArgs []setStatusCall

	setIPAddressErr  error
	setIPAddressArgs []setIPAddressCall

	setAPIKeyErr  error
	setAPIKeyArgs []setAPIKeyCall

	setAPISecretErr  error
	setAPISecretArgs []setAPISecretCall

	setAccessTokenErr  error
	setAccessTokenArgs []setAccessTokenCall

	setEncryptedCredentialsErr  error
	setEncryptedCredentialsArgs []setEncryptedCredentialsCall

	deleteAccountErr  error
	deleteAccountArgs []uuid.UUID

	deleteFollowLinkErr  error
	deleteFollowLinkArgs []uuid.UUID

	deleteGroupErr        error
	deleteGroupDeletedIDs []uuid.UUID
	deleteGroupCalls      []deleteGroupCall

	switchRoleErr    error
	switchRoleCalls  []domain.SwitchAccountRoleParams
	switchRoleResult *domain.SwitchAccountRoleResult

	ordersDetail      domain.AccountOrdersDetail
	ordersDetailErr   error
	ordersDetailIDs   []uuid.UUID
	ordersDetailTab   string
	ordersDetailPage  int
	ordersDetailLimit int

	proxyIPs         []domain.ProxyIP
	proxyIPsErr      error
	availableIPs     []domain.ProxyIP
	availableIPsErr  error
	proxyIPByAddr    domain.ProxyIP
	proxyIPByAddrErr error

	proxyStats        domain.ProxyIPStats
	proxyStatsErr     error
	upsertProxyErr    error
	upsertBatchRes    domain.BulkUploadResult
	upsertBatchErr    error
	updateProxyErr      error
	updateProxyFullErr  error
	lastUpdatedProxyIP  domain.ProxyIP
	deleteProxyErr      error

	adminUsers        []domain.UserSummary
	adminUsersTotal   int
	adminUsersErr     error
	createUserErr     error
	updateUserErr     error
	userSessions      []domain.Session
	userSessionsErr   error
	revokeSessionsN   int64
	revokeSessionsErr error
	deleteUserIDs     []uuid.UUID
	deleteUserErr     error
	deleteUserArgs    []uuid.UUID

	usersByID           map[uuid.UUID]*domain.User
	getUserByIDErr      error
	accountsByUserID    map[uuid.UUID][]domain.Account
	accountsByUserIDErr error

	brokerReadiness    domain.BrokerReadinessSummary
	brokerReadinessErr error
	orderIssues        []domain.OrderIssue
	orderIssuesErr     error

	brokerScripDetails    map[string]domain.BrokerScripStatus
	brokerScripDetailsErr error

	checkAccountQuotaErr    error
	lastUpdatedMaxIPs       *int
	lastUpdatedBrokerLimits map[string]int
}

type createAccountCall struct {
	ID                  uuid.UUID
	Name                string
	Role                string
	Broker              string
	BrokerUserID        string
	ApiKey              string
	ApiSecret           string
	IPAddress           string
	EncryptedPassword   string
	EncryptedTotpSecret string
}

type setEncryptedCredentialsCall struct {
	ID                  uuid.UUID
	EncryptedPassword   string
	EncryptedTotpSecret string
}

type setIPAddressCall struct {
	ID uuid.UUID
	IP string
}

type setAPIKeyCall struct {
	ID     uuid.UUID
	ApiKey string
}

type setAPISecretCall struct {
	ID        uuid.UUID
	ApiSecret string
}

type setAccessTokenCall struct {
	ID         uuid.UUID
	Token      string
	ExpiresAt  *time.Time
	AuthStatus string
	AuthError  string
}

type updateFollowLinkTermsCall struct {
	FollowerID     uuid.UUID
	CloneFactor    decimal.Decimal
	MaxQtyPerOrder *int
}

type setStatusCall struct {
	ID     uuid.UUID
	Status domain.AccountStatus
}

type setEnabledCall struct {
	FollowerID uuid.UUID
	Enabled    bool
}

type setActiveCall struct {
	AccountID uuid.UUID
	Active    bool
}

func (s *stubStore) Groups(context.Context) ([]domain.GroupSummary, error) {
	return s.groups, s.groupsErr
}

func (s *stubStore) GroupDetail(_ context.Context, id uuid.UUID) (domain.GroupDetail, error) {
	if s.detailErr != nil {
		return domain.GroupDetail{}, s.detailErr
	}
	if s.groupDetails != nil {
		if d, ok := s.groupDetails[id]; ok {
			return d, nil
		}
	}
	if s.detail.GroupID != uuid.Nil || s.detail.MasterID != uuid.Nil {
		if s.detail.GroupID == id || s.detail.MasterID == id {
			return s.detail, nil
		}
	}
	if s.accountRoles != nil && s.accountRoles[id] == "master" {
		return domain.GroupDetail{
			GroupID:         id,
			GroupName:       "Group " + id.String()[:8],
			MasterID:        id,
			MasterAccountID: "ZX1234",
			MasterActive:    true,
		}, nil
	}
	return domain.GroupDetail{}, domain.ErrNotFound
}

func (s *stubStore) CreateGroup(_ context.Context, id uuid.UUID, name string, masterID uuid.UUID) error {
	return s.createGroupErr
}

func (s *stubStore) UpdateGroup(_ context.Context, id uuid.UUID, name *string, masterID *uuid.UUID) error {
	return s.updateGroupErr
}

type deleteGroupCall struct {
	id             uuid.UUID
	deleteAccounts bool
}

func (s *stubStore) DeleteGroup(_ context.Context, id uuid.UUID, deleteContainedAccounts bool) ([]uuid.UUID, error) {
	s.deleteGroupCalls = append(s.deleteGroupCalls, deleteGroupCall{id: id, deleteAccounts: deleteContainedAccounts})
	if s.deleteGroupErr != nil {
		return nil, s.deleteGroupErr
	}
	return s.deleteGroupDeletedIDs, nil
}

func (s *stubStore) SwitchAccountRole(_ context.Context, params domain.SwitchAccountRoleParams) (domain.SwitchAccountRoleResult, error) {
	s.switchRoleCalls = append(s.switchRoleCalls, params)
	if s.switchRoleErr != nil {
		return domain.SwitchAccountRoleResult{}, s.switchRoleErr
	}
	if s.switchRoleResult != nil {
		return *s.switchRoleResult, nil
	}
	return domain.SwitchAccountRoleResult{
		PreviousRole: "follower",
		NewRole:      params.TargetRole,
		Active:       true,
		AuthStatus:   "authenticated",
		HadIP:        "192.168.1.100",
		NewIP:        params.IPAddress,
	}, nil
}

func (s *stubStore) SetFollowLinkEnabled(_ context.Context, followerID uuid.UUID, enabled bool) error {
	s.setEnabledArgs = append(s.setEnabledArgs, setEnabledCall{followerID, enabled})
	return s.setEnabledErr
}

func (s *stubStore) SetAccountActive(_ context.Context, id uuid.UUID, active bool) error {
	s.setActiveArgs = append(s.setActiveArgs, setActiveCall{id, active})
	return s.setActiveErr
}

func (s *stubStore) LatestMasterFill(context.Context, uuid.UUID) (domain.MasterFill, error) {
	return s.latestFill, s.latestFillErr
}

func (s *stubStore) ResolveMasterID(context.Context, uuid.UUID) (uuid.UUID, error) {
	return s.resolveMasterID, s.resolveMasterIDErr
}

func (s *stubStore) Accounts(_ context.Context, ids []uuid.UUID) ([]domain.Account, error) {
	s.accountsIDs = ids
	if s.accountsErr != nil {
		return nil, s.accountsErr
	}
	if ids == nil {
		return s.accounts, nil
	}
	byID := make(map[uuid.UUID]domain.Account, len(s.accounts))
	for _, a := range s.accounts {
		byID[a.ID] = a
	}
	filtered := make([]domain.Account, 0, len(ids))
	for _, id := range ids {
		if a, ok := byID[id]; ok {
			filtered = append(filtered, a)
		}
	}
	return filtered, nil
}

func (s *stubStore) AccountRole(_ context.Context, id uuid.UUID) (string, error) {
	if s.accountRoleErr != nil {
		return "", s.accountRoleErr
	}
	role, ok := s.accountRoles[id]
	if !ok {
		return "", domain.ErrNotFound
	}
	return role, nil
}

func (s *stubStore) CreateAccount(_ context.Context, id uuid.UUID, name, role, broker, brokerUserID, apiKey, apiSecret, ipAddress string) error {
	s.createAccountArgs = append(s.createAccountArgs, createAccountCall{id, name, role, broker, brokerUserID, apiKey, apiSecret, ipAddress, "", ""})
	return s.createAccountErr
}

func (s *stubStore) CreateAccountWithCredentials(_ context.Context, id uuid.UUID, name, role, broker, brokerUserID, apiKey, apiSecret, ipAddress, encPassword, encTotpSecret string) (uuid.UUID, error) {
	s.createAccountArgs = append(s.createAccountArgs, createAccountCall{id, name, role, broker, brokerUserID, apiKey, apiSecret, ipAddress, encPassword, encTotpSecret})
	if s.createAccountErr != nil {
		return uuid.Nil, s.createAccountErr
	}
	if s.createAccountWithCredentialsID != uuid.Nil {
		return s.createAccountWithCredentialsID, nil
	}
	return id, nil
}

func (s *stubStore) SetAccountEncryptedCredentials(_ context.Context, id uuid.UUID, encPassword, encTotpSecret string) error {
	s.setEncryptedCredentialsArgs = append(s.setEncryptedCredentialsArgs, setEncryptedCredentialsCall{id, encPassword, encTotpSecret})
	return s.setEncryptedCredentialsErr
}

func (s *stubStore) SetAccountIPAddress(_ context.Context, id uuid.UUID, ip string) error {
	s.setIPAddressArgs = append(s.setIPAddressArgs, setIPAddressCall{id, ip})
	return s.setIPAddressErr
}

func (s *stubStore) SetAccountAPIKey(_ context.Context, id uuid.UUID, apiKey string) error {
	s.setAPIKeyArgs = append(s.setAPIKeyArgs, setAPIKeyCall{id, apiKey})
	return s.setAPIKeyErr
}

func (s *stubStore) SetAccountAPISecret(_ context.Context, id uuid.UUID, apiSecret string) error {
	s.setAPISecretArgs = append(s.setAPISecretArgs, setAPISecretCall{id, apiSecret})
	return s.setAPISecretErr
}

func (s *stubStore) SetAccountAccessToken(_ context.Context, id uuid.UUID, token string, expiresAt *time.Time, authStatus, authError string) error {
	s.setAccessTokenArgs = append(s.setAccessTokenArgs, setAccessTokenCall{id, token, expiresAt, authStatus, authError})
	return s.setAccessTokenErr
}

func (s *stubStore) SetAccountName(_ context.Context, id uuid.UUID, name string) error {
	return nil
}

func (s *stubStore) CreateFollowLink(_ context.Context, link domain.FollowLink) error {
	s.createFollowLinkArgs = append(s.createFollowLinkArgs, link)
	return s.createFollowLinkErr
}

func (s *stubStore) CreateFollowLinksBatch(_ context.Context, groupID uuid.UUID, links []domain.FollowLink) error {
	s.createFollowLinksBatchArgs = append(s.createFollowLinksBatchArgs, links)
	if s.createFollowLinksBatchErr != nil {
		return s.createFollowLinksBatchErr
	}
	if s.createFollowLinkErr != nil {
		return s.createFollowLinkErr
	}
	for _, l := range links {
		s.createFollowLinkArgs = append(s.createFollowLinkArgs, l)
	}
	return nil
}

func (s *stubStore) UpdateFollowLinkTerms(_ context.Context, followerID uuid.UUID, cloneFactor decimal.Decimal, maxQtyPerOrder *int) error {
	s.updateFollowLinkTermsArgs = append(s.updateFollowLinkTermsArgs, updateFollowLinkTermsCall{followerID, cloneFactor, maxQtyPerOrder})
	return s.updateFollowLinkTermsErr
}

func (s *stubStore) SetAccountStatus(_ context.Context, id uuid.UUID, status domain.AccountStatus) error {
	s.setStatusArgs = append(s.setStatusArgs, setStatusCall{id, status})
	return s.setStatusErr
}

func (s *stubStore) DeleteAccount(_ context.Context, id uuid.UUID) error {
	s.deleteAccountArgs = append(s.deleteAccountArgs, id)
	return s.deleteAccountErr
}

func (s *stubStore) DeleteFollowLink(_ context.Context, followerID uuid.UUID) error {
	s.deleteFollowLinkArgs = append(s.deleteFollowLinkArgs, followerID)
	return s.deleteFollowLinkErr
}

func (s *stubStore) AccountOrders(_ context.Context, id uuid.UUID, tab string, page int, limit int) (domain.AccountOrdersDetail, error) {
	s.ordersDetailIDs = append(s.ordersDetailIDs, id)
	s.ordersDetailTab = tab
	s.ordersDetailPage = page
	s.ordersDetailLimit = limit
	if s.ordersDetailErr != nil {
		return domain.AccountOrdersDetail{}, s.ordersDetailErr
	}
	if s.ordersDetail.AccountID == uuid.Nil {
		s.ordersDetail.AccountID = id
	}
	return s.ordersDetail, nil
}

func (s *stubStore) BypassAuth() bool {
	return true
}

func (s *stubStore) CreateUser(_ context.Context, _ uuid.UUID, _, _, _, _, _ string) error {
	return nil
}

func (s *stubStore) CreateUserWithConsents(_ context.Context, _ uuid.UUID, _, _, _, _, _ string, _ []domain.ConsentRecord) error {
	return nil
}

func (s *stubStore) RecordUserConsents(_ context.Context, _ uuid.UUID, _ string, _ []domain.ConsentRecord) error {
	return nil
}

func (s *stubStore) HasCurrentConsent(_ context.Context, _ uuid.UUID, _, _ string) (bool, error) {
	return true, nil
}

func (s *stubStore) GetUserByEmail(_ context.Context, _ string) (*domain.User, error) {
	return nil, domain.ErrNotFound
}

func (s *stubStore) GetUserByUsername(_ context.Context, _ string) (*domain.User, error) {
	return nil, domain.ErrNotFound
}

func (s *stubStore) GetUserByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if s.getUserByIDErr != nil {
		return nil, s.getUserByIDErr
	}
	if s.usersByID != nil {
		if u, ok := s.usersByID[id]; ok {
			return u, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (s *stubStore) CreateSession(_ context.Context, _ string, _ uuid.UUID, _, _ string, _ time.Time) error {
	return nil
}

func (s *stubStore) GetSessionWithUser(_ context.Context, _ string) (*domain.SessionWithUser, error) {
	return nil, domain.ErrNotFound
}

func (s *stubStore) TouchSession(_ context.Context, _ string, _ time.Time) error {
	return nil
}

func (s *stubStore) DeleteSession(_ context.Context, _ string) error {
	return nil
}

func (s *stubStore) UpdateUserProfile(_ context.Context, _ uuid.UUID, _, _, _, _, _, _ string) error {
	return nil
}

func (s *stubStore) UpdateUserPassword(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}

func (s *stubStore) DeleteOtherSessions(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}

func (s *stubStore) ListProxyIPs(_ context.Context) ([]domain.ProxyIP, error) {
	if s.proxyIPsErr != nil {
		return nil, s.proxyIPsErr
	}
	return s.proxyIPs, nil
}

func (s *stubStore) AvailableProxyIPs(_ context.Context, _ string, _ *uuid.UUID) ([]domain.ProxyIP, error) {
	if s.availableIPsErr != nil {
		return nil, s.availableIPsErr
	}
	return s.availableIPs, nil
}

func (s *stubStore) ProxyIPByAddress(_ context.Context, ipAddress string) (domain.ProxyIP, error) {
	if s.proxyIPByAddrErr != nil {
		return domain.ProxyIP{}, s.proxyIPByAddrErr
	}
	if s.proxyIPByAddr.IPAddress != "" {
		return s.proxyIPByAddr, nil
	}
	for _, p := range s.proxyIPs {
		if p.IPAddress == ipAddress {
			return p, nil
		}
	}
	for _, p := range s.availableIPs {
		if p.IPAddress == ipAddress {
			return p, nil
		}
	}
	return domain.ProxyIP{IPAddress: ipAddress, Host: "dc46-mum-01.algoip.in", Port: 443}, nil
}

func (s *stubStore) ProxyIPStats(_ context.Context) (domain.ProxyIPStats, error) {
	if s.proxyStatsErr != nil {
		return domain.ProxyIPStats{}, s.proxyStatsErr
	}
	return s.proxyStats, nil
}

func (s *stubStore) UpsertProxyIP(_ context.Context, p domain.ProxyIP) error {
	if s.upsertProxyErr != nil {
		return s.upsertProxyErr
	}
	s.proxyIPs = append(s.proxyIPs, p)
	return nil
}

func (s *stubStore) UpsertProxyIPsBatch(_ context.Context, ips []domain.ProxyIP) (domain.BulkUploadResult, error) {
	if s.upsertBatchErr != nil {
		return domain.BulkUploadResult{}, s.upsertBatchErr
	}
	s.proxyIPs = append(s.proxyIPs, ips...)
	if s.upsertBatchRes.Total == 0 {
		return domain.BulkUploadResult{Total: len(ips), Inserted: len(ips)}, nil
	}
	return s.upsertBatchRes, nil
}

func (s *stubStore) UpdateProxyIP(_ context.Context, ipAddress string, validUntil time.Time, password, plan string) error {
	if s.updateProxyErr != nil {
		return s.updateProxyErr
	}
	return nil
}

func (s *stubStore) UpdateProxyIPFull(_ context.Context, p domain.ProxyIP) error {
	if s.updateProxyFullErr != nil {
		return s.updateProxyFullErr
	}
	s.lastUpdatedProxyIP = p
	return nil
}

func (s *stubStore) DeleteProxyIP(_ context.Context, ipAddress string) error {
	if s.deleteProxyErr != nil {
		return s.deleteProxyErr
	}
	return nil
}

func (s *stubStore) ListUsers(_ context.Context, limit, offset int) ([]domain.UserSummary, int, error) {
	if s.adminUsersErr != nil {
		return nil, 0, s.adminUsersErr
	}
	return s.adminUsers, s.adminUsersTotal, nil
}


func (s *stubStore) CheckAccountQuota(_ context.Context, _ uuid.UUID, _ string) error {
	return s.checkAccountQuotaErr
}

func (s *stubStore) UpdateUserRoleAndStatus(_ context.Context, userID uuid.UUID, role string, active *bool, maxIPs *int, brokerIPLimits map[string]int) error {
	if s.updateUserErr != nil {
		return s.updateUserErr
	}
	s.lastUpdatedMaxIPs = maxIPs
	s.lastUpdatedBrokerLimits = brokerIPLimits
	return nil
}

func (s *stubStore) ListUserSessions(_ context.Context, userID uuid.UUID) ([]domain.Session, error) {
	if s.userSessionsErr != nil {
		return nil, s.userSessionsErr
	}
	return s.userSessions, nil
}

func (s *stubStore) RevokeAllUserSessions(_ context.Context, userID uuid.UUID) (int64, error) {
	if s.revokeSessionsErr != nil {
		return 0, s.revokeSessionsErr
	}
	return s.revokeSessionsN, nil
}

func (s *stubStore) DeleteUser(_ context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	s.deleteUserArgs = append(s.deleteUserArgs, userID)
	if s.deleteUserErr != nil {
		return nil, s.deleteUserErr
	}
	return s.deleteUserIDs, nil
}

func (s *stubStore) AccountsByUserID(_ context.Context, userID uuid.UUID) ([]domain.Account, error) {
	if s.accountsByUserIDErr != nil {
		return nil, s.accountsByUserIDErr
	}
	if s.accountsByUserID != nil {
		return s.accountsByUserID[userID], nil
	}
	return nil, nil
}

func (s *stubStore) BrokerReadiness(_ context.Context) (domain.BrokerReadinessSummary, error) {
	if s.brokerReadinessErr != nil {
		return domain.BrokerReadinessSummary{}, s.brokerReadinessErr
	}
	return s.brokerReadiness, nil
}

func (s *stubStore) ListRecentOrderIssues(_ context.Context, limit, offset int) ([]domain.OrderIssue, int, error) {
	if s.orderIssuesErr != nil {
		return nil, 0, s.orderIssuesErr
	}
	total := len(s.orderIssues)
	if offset >= total {
		return []domain.OrderIssue{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return s.orderIssues[offset:end], total, nil
}

func (s *stubStore) BrokerScripDetails(_ context.Context) (map[string]domain.BrokerScripStatus, error) {
	if s.brokerScripDetailsErr != nil {
		return nil, s.brokerScripDetailsErr
	}
	return s.brokerScripDetails, nil
}

// stubActionEngine is a hand-written fake satisfying httpapi.Engine.
type stubActionEngine struct {
	err              error
	calls            []domain.MasterFill
	killSwitchStatus domain.KillSwitchStatus
}

func (e *stubActionEngine) HandleMasterFill(_ context.Context, fill domain.MasterFill) error {
	e.calls = append(e.calls, fill)
	return e.err
}

func (e *stubActionEngine) SetKillSwitch(engaged bool, reason string, engagedBy string) {
	e.killSwitchStatus = domain.KillSwitchStatus{
		Engaged:   engaged,
		Reason:    reason,
		EngagedBy: engagedBy,
	}
}

func (e *stubActionEngine) KillSwitchStatus() domain.KillSwitchStatus {
	return e.killSwitchStatus
}


type stubFollowerRegistrar struct {
	registered   []uuid.UUID
	unregistered []uuid.UUID
	registerErr  error
}

func (s *stubFollowerRegistrar) RegisterFollower(_ context.Context, followerID uuid.UUID) error {
	s.registered = append(s.registered, followerID)
	return s.registerErr
}

func (s *stubFollowerRegistrar) UnregisterFollower(followerID uuid.UUID) {
	s.unregistered = append(s.unregistered, followerID)
}

type stubTickerManager struct {
	started []uuid.UUID
	stopped []uuid.UUID
}

func (s *stubTickerManager) StartMaster(_ context.Context, masterID uuid.UUID) error {
	s.started = append(s.started, masterID)
	return nil
}

func (s *stubTickerManager) StopMaster(masterID uuid.UUID) error {
	s.stopped = append(s.stopped, masterID)
	return nil
}
