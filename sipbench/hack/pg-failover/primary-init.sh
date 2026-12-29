#!/bin/sh
# pg1's first start (compose.pg-failover.yaml), after freeswitch-core-db.sql: let the standby stream from it, and
# commit only once the standby has the write, as RDS Multi-AZ does, so a failover itself loses no committed row.
# Takes effect when the entrypoint restarts PostgreSQL after its init scripts.
set -eu
echo "host replication freeswitch all scram-sha-256" >> "$PGDATA/pg_hba.conf"
psql -v ON_ERROR_STOP=1 -U freeswitch -d freeswitch -c "ALTER SYSTEM SET synchronous_standby_names = '*'"
