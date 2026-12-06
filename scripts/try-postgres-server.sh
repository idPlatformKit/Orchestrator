#!/usr/bin/env bash
# The shared Postgres server (#74): it runs the version pinned in
# platform/postgres-server/values.yaml, and its databases survive a restart
# of its pod. Creates a throwaway database, deletes the pod, checks the
# database came back with its data, then drops it.
set -euo pipefail

ns=postgres-system
pod=postgres-server-postgresql-0
admin_password=$(kubectl get secret postgres-server-auth -n "$ns" -o jsonpath='{.data.postgres-password}' | base64 -d)
psql_admin() { # psql_admin <database> <sql>
  kubectl exec -n "$ns" "$pod" -- env PGPASSWORD="$admin_password" psql -U postgres -d "$1" -tAc "$2"
}

want=$(sed -n 's/^# postgres-version: *//p' platform/postgres-server/values.yaml)
got=$(psql_admin postgres "show server_version" | cut -d' ' -f1)
[ "$got" = "$want" ] || { echo "FAIL: the server runs $got, values.yaml pins $want" >&2; exit 1; }
echo "OK: the server runs PostgreSQL $got, as pinned"

db=idpk_persistence_check
psql_admin postgres "drop database if exists $db" >/dev/null
psql_admin postgres "create database $db" >/dev/null
psql_admin "$db" "create table marker (x int); insert into marker values (42)" >/dev/null

uid=$(kubectl get pod "$pod" -n "$ns" -o jsonpath='{.metadata.uid}')
kubectl delete pod "$pod" -n "$ns" --wait=true >/dev/null
start=$(date +%s)
until [ "$(kubectl get pod "$pod" -n "$ns" -o jsonpath='{.metadata.uid}' 2>/dev/null)" != "$uid" ] &&
      kubectl wait pod "$pod" -n "$ns" --for=condition=Ready --timeout=5s >/dev/null 2>&1; do
  [ $(( $(date +%s) - start )) -lt 180 ] || { echo "FAIL: the server isn't back after 180s" >&2; exit 1; }
  sleep 2
done
echo "server back in $(( $(date +%s) - start ))s"

got=$(psql_admin "$db" "select x from marker")
[ "$got" = 42 ] || { echo "FAIL: the data is gone after a restart: '$got'" >&2; exit 1; }
psql_admin postgres "drop database $db" >/dev/null
echo "OK: a database survives a restart of the server's pod"
