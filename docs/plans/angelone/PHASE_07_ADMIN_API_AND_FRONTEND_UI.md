# Phase 7: Domain Proxy, Admin HTTP API & Frontend UI

This document specifies Phase 7 of the Angel One SmartAPI integration across `internal/domain`, `internal/httpapi`, and `frontend/src`.

---

## 1. Scope & Objective

Whitelist `"angelone"` end-to-end across static proxy pool matching, Admin HTTP account onboarding/patching, quota enforcement, scrip status/sync UI, broker IP limit management, and `AccountDetailDrawer` while conforming strictly to [`frontend/AGENTS.md`](../../../frontend/AGENTS.md) (`<ThemedSelect>`, `<BrokerLogo>`, color palette).

---

## 2. Domain & Admin HTTP API (`internal/domain`, `internal/httpapi`)

### 2.1 Proxy Pool Whitelist Normalization ([`internal/domain/proxy.go`](../../../internal/domain/proxy.go))
- Update `NormalizeWhitelistedBrokers`: map `"angelone"`, `"angel"`, `"angel_one"`, `"angel-one"`, `"angel one"` -> `"AngelOne"`.
- Update `ProxyIP.MatchesBroker`: normalize those aliases cleanly so proxies tagged `"AngelOne"` or unrestricted (`""`) match `broker == "angelone"`.
- Update [`internal/domain/proxy_test.go`](../../../internal/domain/proxy_test.go).

### 2.2 Account Onboarding & Updates ([`internal/httpapi/accounts.go`](../../../internal/httpapi/accounts.go))
- **Broker Normalization & Enum Validation (`postAccount`):**
  - Normalize aliases (`"angel"`, `"angel-one"`, `"angel_one"`, `"angel one"` -> `"angelone"`).
  - Accept `"angelone"` alongside `"kite"`, `"dhan"`, `"kotakneo"`, `"testbroker"`.
- **Credential Validation for `"angelone"`:**
  - Normalize `req.BrokerAccountID` via `angelone.NormalizeClientCode(req.BrokerAccountID)` (trimmed uppercase Client Code).
  - Require non-empty `req.ApiKey` (SmartAPI API Key).
  - Encrypt `Password` and `TotpSecret` via AES-256-GCM (`internal/crypto`) before storing (`CreateAccountWithCredentials` / `SetAccountEncryptedCredentials`).
- **Quota & Proxy IP Checks:**
  - `store.CheckAccountQuota(ctx, userID, "angelone")` enforces user-level `brokerIPLimits["angelone"]` and `maxIPs`.
  - `proxyIP.MatchesBroker("angelone")` rejects incompatible proxy allocations (`HTTP 400`).
- **Initial Pending Status & Background Auth/Sync:**
  - When `encPass != "" && encTotp != ""` on `"angelone"`, initialize `auth_status = "pending"`, `status = "pending"`, and trigger `h.syncer.SyncAccountPortfolio(context.Background(), id)` asynchronously so headless TOTP+PIN login populates initial tokens and RMS balances immediately.
  - On `patchAccount`: re-encrypt updated password/TOTP secret, evict cached broker instance (`brokerEvicter.Evict(id)`), and trigger background portfolio sync / follower worker registration cleanly (using detached timeout context where needed).

---

## 3. Frontend Dashboard (`frontend/src/`)

### 3.1 Branding & Broker Registry ([`frontend/src/components/BrokerLogo.tsx`](../../../frontend/src/components/BrokerLogo.tsx))
- Add `AngelOneLogo` SVG icon matching EnvoyTrade's vector sizing (`height` / `Math.round(height * 1.5)`).
- Define `ANGELONE_CONFIG = { id: 'angelone', name: 'Angel One', Logo: AngelOneLogo }`.
- Export in `SUPPORTED_BROKERS` (`[KITE_CONFIG, DHAN_CONFIG, KOTAK_CONFIG, ANGELONE_CONFIG]`), `BROKER_REGISTRY` (`angelone`, `angel`, `angel one`, `angel-one`, `angel_one`), and `isSvg()`.

### 3.2 Account Detail Drawer ([`frontend/src/components/AccountDetailDrawer.tsx`](../../../frontend/src/components/AccountDetailDrawer.tsx))
- Add `"Angel One"` to the `<ThemedSelect>` broker selector (never native `<select>`).
- Dynamic form labels & inputs when `broker() === 'angelone'`:
  - `brokerAccountId`: Label `"Angel One Client Code"` (placeholder `"e.g. A123456"`).
  - `apiKey`: Label `"SmartAPI API Key"` (required).
  - `password`: Label `"Password / Trading PIN"` (masked, `"Leave blank to keep unchanged"` on edit).
  - `totpSecret`: Label `"TOTP Secret Key"` (Base32 secret).
- Ensure edit mode preserves empty optional secrets cleanly without overwriting existing encrypted DB values.

### 3.3 Quota, Admin IPs, User Limits & Admin Status UI
- [`frontend/src/components/AccountQuotaPopover.tsx`](../../../frontend/src/components/AccountQuotaPopover.tsx): Include `'angelone'` in `coreKeys` / `order`.
- [`frontend/src/pages/admin/AdminIPsPage.tsx`](../../../frontend/src/pages/admin/AdminIPsPage.tsx): Add `{ value: 'AngelOne', label: 'Angel One', badge: { text: 'Specialized', variant: 'emerald' as const } }` to `getWhitelistedBrokerSelectOptions` & `WHITELISTED_BROKER_OPTIONS`.
- [`frontend/src/pages/admin/AdminUsersPage.tsx`](../../../frontend/src/pages/admin/AdminUsersPage.tsx): Add `Angel One Allowed IPs` `<ThemedNumberInput id="edit-angelone-ips">` bound to `editBrokerLimits()['angelone']`.
- [`frontend/src/pages/admin/AdminStatusPage.tsx`](../../../frontend/src/pages/admin/AdminStatusPage.tsx): Add `'angelone'` to manual scrip sync buttons (`<For each={['kite', 'dhan', 'kotakneo', 'angelone']}>`).

---

## 4. TDD Test Matrix

| Test Case | Scenario | Expected Behavior |
|---|---|---|
| `TestProxyIP_MatchesBroker_AngelOne` | `"AngelOne"`, `"angelone"`, `"angel"` vs `"Dhan"` | Matches Angel One aliases and unrestricted `""`; rejects `"Dhan"`. |
| `TestPostAccount_AngelOne_Success` | Valid Client Code, API Key, PIN, TOTP, static proxy | Encrypts creds, validates quota & proxy, sets `pending`, returns `201 Created` & spawns initial sync. |
| `TestPostAccount_AngelOne_MissingClientCodeOrKey` | Empty Client Code or API Key | Rejects with `400 Bad Request`. |
| `TestPostAccount_AngelOne_QuotaAndProxyChecks` | Exceeded `angelone` IP limit or Kite-only proxy | Rejects with `403` / `400`. |
| `TestPatchAccount_AngelOne_RotateCreds` | Update PIN/TOTP via PATCH | Re-encrypts creds, evicts broker pool, triggers async sync. |
| `TestFrontend_BrokerLogo_AngelOne` | `<BrokerLogo broker="angelone" />` & `"angel"` | Renders SVG logo + `"Angel One"` tooltip. |
| `TestFrontend_AccountDrawer_AngelOne` | Select `"angelone"` via `<ThemedSelect>` | Renders Angel One Client Code, SmartAPI API Key, Password/PIN, and TOTP inputs. |
| `TestFrontend_AdminUsers_AngelOneLimit` | Edit user IP limits including `angelone` | Sum validation & payload include `brokerIPLimits.angelone`. |
