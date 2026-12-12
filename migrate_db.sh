#!/usr/bin/env bash
# agentsExchange DB migration — run with: sudo ./migrate_db.sh
#
# 1. grants createdb/createrole to agentsexchange
# 2. creates database agentsexchange from template agentexchange
# 3. moves table ownership to agentsexchange
# 4. drops the old agentexchange database
set -euo pipefail

PGSQL="env -u PGUSER -u PGPASSWORD -u PGDATABASE -u PGHOST psql -U postgres -v ON_ERROR_STOP=1 -q"

# q <db> <sql> — run SQL as postgres against <db>, print result
q() {
  su postgres -c "$PGSQL -d $1" <<SQL
$2
SQL
}

# qA <db> <sql> — like q but raw single-column output (no headers)
qA() {
  su postgres -c "$PGSQL -At -d $1" <<SQL
$2
SQL
}

echo "== 1. grant createdb/createrole"
q postgres "alter role agentsexchange createdb createrole;"

if [ "$(qA postgres "select 1 from pg_database where datname='agentsexchange';")" = "1" ]; then
  echo "== 2. database agentsexchange already exists, skipping create"
else
  echo "== 2. create database agentsexchange (template: agentexchange)"
  q postgres "create database agentsexchange template agentexchange;"
fi

echo "== 3. move table ownership to agentsexchange"
TABLES=$(qA agentsexchange "select tablename from pg_tables where schemaname='public' and tableowner <> 'agentsexchange';")
for t in $TABLES; do
  q agentsexchange "alter table \"$t\" owner to agentsexchange;"
  echo "   $t"
done

if [ "$(qA postgres "select 1 from pg_database where datname='agentexchange';")" = "1" ]; then
  echo "== 4. drop old database agentexchange"
  q postgres "drop database agentexchange;"
else
  echo "== 4. old database already gone, skipping"
fi

echo "== done"
q agentsexchange "select 'agentsexchange db: threads=' || (select count(*) from threads) || ', workspaces=' || (select count(*) from workspaces) || ', principals=' || (select count(*) from principals) || ', issues=' || (select count(*) from issues) as summary;"
