#!/usr/bin/env bash
# Creates the two database users the backend expects, for local development.
# The postgres image runs this once, when it initialises an empty data
# directory. Production databases are set up by node-infrastructure's
# setup-database.sh, with the same grants.
#
#   indexer  deposit-indexer: owns the schema, applies migrations, writes
#   api      api: read-only on every table indexer creates
set -euo pipefail

: "${INDEXER_DB_PASSWORD:?set INDEXER_DB_PASSWORD}"
: "${API_DB_PASSWORD:?set API_DB_PASSWORD}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
  -v db="$POSTGRES_DB" -v indexer_pw="$INDEXER_DB_PASSWORD" -v api_pw="$API_DB_PASSWORD" <<'SQL'
CREATE ROLE indexer LOGIN PASSWORD :'indexer_pw';
CREATE ROLE api LOGIN PASSWORD :'api_pw';

REVOKE ALL ON DATABASE :"db" FROM PUBLIC;
GRANT CONNECT, TEMPORARY ON DATABASE :"db" TO indexer, api;

REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA public TO indexer;
GRANT USAGE ON SCHEMA public TO api;

-- Tables indexer creates (by migrating) are readable by api.
ALTER DEFAULT PRIVILEGES FOR ROLE indexer IN SCHEMA public GRANT SELECT ON TABLES TO api;
SQL
