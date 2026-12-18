#!/usr/bin/env bash
# `make try-openbao` (after make try-tenant): OpenBao keeps its data across a
# restart and unseals itself, with no root token. Writes a secret with the
# demo-team tenant's staging identity, deletes OpenBao's pod, then reads the
# secret back once OpenBao is up again.
set -euo pipefail
cd "$(dirname "$0")/.."
tenant=demo-team
openbao_ns=${OPENBAO_NAMESPACE:-openbao-system}
openbao_pod=${OPENBAO_RELEASE:-openbao}-0

fail() { echo "FAIL: $*" >&2; exit 1; }
bao() { kubectl exec -i -n "$openbao_ns" "$openbao_pod" -- env BAO_NAMESPACE="$tenant" "$@"; }
login() { bao bao write -field=token auth/kubernetes/login role=staging jwt="$(kubectl create token demo-app -n "$tenant-staging" --duration=10m)"; }

status=$(bao bao status -format=json)
# The seal depends on the profile: static (local), gcpckms (gcp, Cloud KMS).
seal=static
[ "${IDPK_PROFILE:-local}" = gcp ] && seal=gcpckms
[ "$(echo "$status" | jq -r .type)" = "$seal" ] || fail "seal type isn't $seal: $(echo "$status" | jq -r .type)"
[ "$(echo "$status" | jq -r .storage_type)" = raft ] || fail "storage isn't raft (dev mode?): $(echo "$status" | jq -r .storage_type)"
echo "OpenBao: seal $seal, storage raft, sealed $(echo "$status" | jq -r .sealed)"

value="kept-$(date +%s)"
bao env BAO_TOKEN="$(login)" bao kv put staging/restart-check value="$value" >/dev/null
echo "wrote staging/restart-check"

uid=$(kubectl get pod "$openbao_pod" -n "$openbao_ns" -o jsonpath='{.metadata.uid}')
kubectl delete pod "$openbao_pod" -n "$openbao_ns" --wait=true >/dev/null
for _ in $(seq 1 60); do
  new=$(kubectl get pod "$openbao_pod" -n "$openbao_ns" -o jsonpath='{.metadata.uid}' 2>/dev/null || true)
  ready=$(kubectl get pod "$openbao_pod" -n "$openbao_ns" -o jsonpath='{.status.containerStatuses[0].ready}' 2>/dev/null || true)
  [ -n "$new" ] && [ "$new" != "$uid" ] && [ "$ready" = true ] && break
  sleep 3
done
[ "$ready" = true ] || fail "OpenBao isn't ready 3 minutes after its restart"
[ "$(bao bao status -format=json | jq -r .sealed)" = false ] || fail "OpenBao is sealed after its restart"
echo "restarted: unsealed by itself"

got=$(bao env BAO_TOKEN="$(login)" bao kv get -field=value staging/restart-check)
[ "$got" = "$value" ] || fail "read '$got' after the restart, expected $value"
bao env BAO_TOKEN="$(login)" bao kv metadata delete staging/restart-check >/dev/null
echo "OK: the secret survived OpenBao's restart"
