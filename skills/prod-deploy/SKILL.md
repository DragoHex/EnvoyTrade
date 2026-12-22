---
name: prod-deploy
description: >
  Deploy EnvoyTrade as a single linux/amd64 embedded-UI binary to production (srv2036476.hstgr.cloud):
  check DB migrations, back up Postgres, rotate the rollback binary, atomically swap and restart systemd,
  and monitor for 10 minutes.
---

# Production Deployment (`srv2036476.hstgr.cloud`)

Deploy a single static `linux/amd64` binary with embedded UI to `root@srv2036476.hstgr.cloud`, rotate the rollback binary, and monitor stability for 10 minutes.

## 1. Pre-Flight & Migration Check

1. Inspect the live host (read-only):
   ```sh
   ssh root@srv2036476.hstgr.cloud 'systemctl show envoytrade -p ActiveState -p SubState -p MainPID && curl -s http://127.0.0.1:8080/healthz && echo "" && ls -lh /usr/local/bin/envoytrade /var/backups/envoytrade/releases/'
   ```
2. Check `internal/store/postgres/migrations/` for new SQL files. Embedded migrations run idempotently via `Store.Migrate` on startup; flag any destructive or manual DDL before continuing.
3. Run unit tests and vet locally:
   ```sh
   go test ./... && go vet ./...
   ```

**Done when:** current live version is recorded, migrations are accounted for, and `go test ./... && go vet ./...` exits `0`.

---

## 2. Build Single `linux/amd64` Binary

1. Build the standalone binary with embedded UI (`scripts/build_binary.sh` runs `pnpm build` then `CGO_ENABLED=0` with `-tags embed_ui`):
   ```sh
   VERSION="<next-version>" GOOS=linux GOARCH=amd64 ./scripts/build_binary.sh
   ```
2. Verify ELF x86-64 static output and record SHA-256:
   ```sh
   file artifacts/envoytrade && shasum -a 256 artifacts/envoytrade
   ```

**Done when:** `artifacts/envoytrade` is a statically linked x86-64 ELF binary and its SHA-256 is recorded.

---

## 3. DB Backup & Rollback Binary Rotation

Back up Postgres and rotate `/var/backups/envoytrade/releases/` so the rollback binary matches `<current-version>`:

```sh
ssh root@srv2036476.hstgr.cloud '
set -e
DUMP="/var/backups/envoytrade/envoytrade_predeploy_$(date +%Y%m%d_%H%M%S).sql.gz"
sudo -u postgres pg_dump envoytrade | gzip > "$DUMP"
chown envoytrade:envoytrade "$DUMP"

cp -p /usr/local/bin/envoytrade /var/backups/envoytrade/releases/envoytrade.<current-version>.bak
sha256sum /var/backups/envoytrade/releases/envoytrade.<current-version>.bak > /var/backups/envoytrade/releases/envoytrade.<current-version>.sha256
chown envoytrade:envoytrade /var/backups/envoytrade/releases/envoytrade.<current-version>.*
rm -f /var/backups/envoytrade/releases/envoytrade.<older-version>.bak /var/backups/envoytrade/releases/envoytrade.<older-version>.sha256
ls -lh "$DUMP" /var/backups/envoytrade/releases/
'
```

**Done when:** pre-deploy `.sql.gz` dump exists and `/var/backups/envoytrade/releases/envoytrade.<current-version>.bak` + `.sha256` match the running binary.

---

## 4. Atomic Binary Swap & Restart

1. Upload to `.new`, verify checksum matches Step 2, swap atomically, and restart:
   ```sh
   scp artifacts/envoytrade root@srv2036476.hstgr.cloud:/usr/local/bin/envoytrade.new && ssh root@srv2036476.hstgr.cloud '
   set -e
   sha256sum /usr/local/bin/envoytrade.new
   chmod 0755 /usr/local/bin/envoytrade.new
   chown root:root /usr/local/bin/envoytrade.new
   mv -f /usr/local/bin/envoytrade.new /usr/local/bin/envoytrade
   systemctl restart envoytrade
   sleep 2
   systemctl show envoytrade -p ActiveState -p SubState -p MainPID -p NRestarts -p MemoryCurrent
   curl -s http://127.0.0.1:8080/healthz && echo ""
   '
   ```
2. Verify startup logs show no errors (`journalctl -u envoytrade -n 25 --no-pager` and `tail -n 15 /var/log/envoytrade/app.log`).

**Done when:** `/healthz` returns `{"status":"ok","version":"<next-version>"}`, `ActiveState=active`, `NRestarts=0`, and startup logs are clean.

---

## 5. 10-Minute Post-Deploy Monitoring

Use `schedule` timers (at +5m and +10m; avoid shell `sleep`) to run:

```sh
ssh root@srv2036476.hstgr.cloud '
systemctl show envoytrade -p ActiveState -p SubState -p MainPID -p NRestarts -p MemoryCurrent
curl -s http://127.0.0.1:8080/healthz && echo ""
journalctl -u envoytrade --since "10 minutes ago" --no-pager
awk -F"\"time\":\"" '\''$2 >= "<deploy-start-iso>"'\'' /var/log/envoytrade/app.log | grep -E "\"level\":\"(ERROR|WARN)\"|panic|FATAL" | tail -n 20
'
```

**Done when:** 10 minutes elapsed with identical `MainPID`, `NRestarts=0`, healthy `/healthz`, and zero panics, crashes, or deploy-induced errors.

---

## Rollback

If any panic, crash, or regression appears during monitoring:

```sh
ssh root@srv2036476.hstgr.cloud '
cp -p /var/backups/envoytrade/releases/envoytrade.<current-version>.bak /usr/local/bin/envoytrade
chown root:root /usr/local/bin/envoytrade && chmod 0755 /usr/local/bin/envoytrade
systemctl restart envoytrade
curl -s http://127.0.0.1:8080/healthz && echo ""
'
```
