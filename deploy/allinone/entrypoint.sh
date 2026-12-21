#!/bin/bash
set -euo pipefail

# Cognik All-in-One entrypoint
# 初始化本地 PostgreSQL，再由 supervisord 管理常驻进程。

export PGDATA="${PGDATA:-/data/postgresql/pgdata}"
PG_BIN="/usr/lib/postgresql/18/bin"

# 初始化程序和 Go 服务共用同一套账号配置。
export COGNIK_DATABASE_USER="${COGNIK_DATABASE_USER:-${POSTGRES_USER:-cognik}}"
export COGNIK_DATABASE_PASSWORD="${COGNIK_DATABASE_PASSWORD:-${POSTGRES_PASSWORD:-cognik_dev}}"
export COGNIK_DATABASE_DBNAME="${COGNIK_DATABASE_DBNAME:-${POSTGRES_DB:-cognik}}"

log() { echo "[entrypoint] $(date +%H:%M:%S) $*"; }

init_pgdata() {
    if [ -f "${PGDATA}/PG_VERSION" ]; then
        log "PGDATA already initialized, skip initdb"
        return 0
    fi
    log "First run: initdb..."
    install -d -m 0700 -o postgres -g postgres "$PGDATA"
    runuser -u postgres -- "${PG_BIN}/initdb" -D "$PGDATA" \
        --auth-host=scram-sha-256 --auth-local=peer --encoding=UTF-8 --locale=C
    log "initdb done"
}

stop_temp_postgres() {
    runuser -u postgres -- "${PG_BIN}/pg_ctl" -D "$PGDATA" -m fast -w stop
}

init_database() {
    log "Starting temp PostgreSQL..."
    runuser -u postgres -- "${PG_BIN}/pg_ctl" -D "$PGDATA" -l "$PGDATA/init.log" -w start
    trap stop_temp_postgres EXIT

    # 从环境读取凭据，按 SQL 标识符和字符串规则转义。已有密码由数据库保留。
    runuser -u postgres -- "${PG_BIN}/psql" -X -v ON_ERROR_STOP=1 -d postgres <<'SQL'
\getenv app_user COGNIK_DATABASE_USER
\getenv app_password COGNIK_DATABASE_PASSWORD
\getenv app_db COGNIK_DATABASE_DBNAME
SELECT format('CREATE ROLE %I LOGIN', :'app_user')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'app_user')
\gexec
SELECT format('ALTER ROLE %I PASSWORD %L', :'app_user', :'app_password')
FROM pg_authid WHERE rolname = :'app_user' AND rolpassword IS NULL
\gexec
SELECT format('CREATE DATABASE %I OWNER %I', :'app_db', :'app_user')
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = :'app_db')
\gexec
SQL
    runuser -u postgres -- "${PG_BIN}/psql" -X -v ON_ERROR_STOP=1 \
        --dbname="$COGNIK_DATABASE_DBNAME" -c 'CREATE EXTENSION IF NOT EXISTS vector'

    log "Database ready (seed data loads via AutoSeed on server start)"
    stop_temp_postgres
    trap - EXIT
}

log "=== Cognik All-in-One Starting ==="
init_pgdata
init_database
log "Launching supervisord..."
exec /usr/bin/supervisord -c /etc/supervisor/supervisord.conf -n
