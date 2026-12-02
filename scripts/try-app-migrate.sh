#!/usr/bin/env bash
# After try-app, in demo-team-staging: the hello App's scheduled component
# and its migration.
#   1. cleanup, a CronJob, runs (a Job created from it by hand) and succeeds.
#   2. A new version whose migration fails: web keeps the image it runs and
#      keeps serving.
#   3. The migration fixed: web rolls out the new image.
# The "new version" is another reference to the same code: the image's
# manifest for the node's architecture instead of its multi-arch index, so
# no second image has to be published. Restores examples/app/app.yaml at the
# end.
set -euo pipefail

ns=demo-team-staging
app=apps.platform.idplatformkit.io/hello   # "app" alone is Argo CD's Application
timeout=300

state() { kubectl get "$app" -n "$ns" -o jsonpath='{.status.migration.state}'; }
job() { kubectl get "$app" -n "$ns" -o jsonpath='{.status.migration.job}'; }
web_image() { kubectl get deployment hello-web -n "$ns" -o jsonpath='{.spec.template.spec.containers[0].image}'; }
# wait_state <state> <previous job>: the status of a new Job, not the one the
# status showed before the change was reconciled.
wait_state() {
  local want=$1 previous=$2 start
  start=$(date +%s)
  until [ "$(job)" != "$previous" ] && [ "$(state)" = "$want" ]; do
    [ $(( $(date +%s) - start )) -lt "$timeout" ] || { echo "FAIL: the migration isn't $want after ${timeout}s: $(state)" >&2; exit 1; }
    sleep 3
  done
  echo "migration $want after $(( $(date +%s) - start ))s: $(job)"
}
get() { curl -sS --fail --cacert .local-ca/ca.crt "$(kubectl get "$app" -n "$ns" -o jsonpath='{.status.url}')/"; }

kubectl wait "$app" -n "$ns" --for=condition=Ready --timeout=${timeout}s >/dev/null
[ "$(state)" = Succeeded ] || { echo "FAIL: run make try-app first: the migration is '$(state)'" >&2; exit 1; }
body=$(get)
case "$body" in *'"visits":'[0-9]*) echo "OK: web counts its visits in the table the migration created: $body" ;;
  *) echo "FAIL: $body" >&2; exit 1 ;; esac

echo "--- the scheduled component"
kubectl get cronjob hello-cleanup -n "$ns" -o jsonpath='schedule {.spec.schedule} {.spec.timeZone}, concurrency {.spec.concurrencyPolicy}{"\n"}'
kubectl delete job hello-cleanup-try -n "$ns" --ignore-not-found >/dev/null
kubectl create job hello-cleanup-try -n "$ns" --from=cronjob/hello-cleanup >/dev/null
kubectl wait job/hello-cleanup-try -n "$ns" --for=condition=Complete --timeout=${timeout}s >/dev/null
echo "OK: $(kubectl logs job/hello-cleanup-try -n "$ns" | tail -1)"
kubectl delete job hello-cleanup-try -n "$ns" >/dev/null

echo "--- a new version whose migration fails"
old=$(web_image)
first=$(job)
arch=$(kubectl get nodes -o jsonpath='{.items[0].status.nodeInfo.architecture}')
manifest=$(docker buildx imagetools inspect "$old" --raw |
  jq -r --arg a "$arch" '.manifests[] | select(.platform.os == "linux" and .platform.architecture == $a) | .digest')
new="${old%@*}@$manifest"
kubectl patch "$app" -n "$ns" --type merge -p "{\"spec\":{\"images\":{\"hello\":\"$new\"},\"migrate\":{\"env\":{\"MIGRATE_FAIL\":\"true\"}}}}" >/dev/null
wait_state Failed "$first"
failed=$(job)
[ "$(web_image)" = "$old" ] || { echo "FAIL: web runs $(web_image) although the migration failed" >&2; exit 1; }
get >/dev/null
echo "OK: web keeps $old and serves"

echo "--- the migration fixed"
kubectl patch "$app" -n "$ns" --type merge -p '{"spec":{"migrate":{"env":{"MIGRATE_FAIL":null}}}}' >/dev/null
wait_state Succeeded "$failed"
fixed=$(job)
start=$(date +%s)
until [ "$(web_image)" = "$new" ]; do
  [ $(( $(date +%s) - start )) -lt "$timeout" ] || { echo "FAIL: web still runs $(web_image)" >&2; exit 1; }
  sleep 3
done
kubectl rollout status deployment/hello-web -n "$ns" --timeout=${timeout}s >/dev/null
kubectl wait "$app" -n "$ns" --for=condition=Ready --timeout=${timeout}s >/dev/null
echo "OK: web rolled out $new: $(get)"

echo "--- restoring examples/app/app.yaml"
kubectl apply -f examples/app/app.yaml >/dev/null
wait_state Succeeded "$fixed"
start=$(date +%s)
until [ "$(web_image)" = "$old" ]; do
  [ $(( $(date +%s) - start )) -lt "$timeout" ] || { echo "FAIL: web still runs $(web_image)" >&2; exit 1; }
  sleep 3
done
kubectl rollout status deployment/hello-web -n "$ns" --timeout=${timeout}s >/dev/null
echo "OK: web runs $old again"
