#!/usr/bin/env bash
# Stops what an on-demand GCP cluster is billed for, once it has expired:
# the GKE cluster (its load balancer goes with it), Cloud SQL, the Gateway's
# static IP, the wildcard record pointing at it, and the disks the cluster's
# volumes left behind. The free parts (network, private DNS zone, IAM grants)
# stay: the next `make cloud-up` re-creates the rest on top of them.
#
# Run by the cloud-ttl workflow, or by hand (`make cloud-ttl`). Needs only the
# delete permissions of the foundation's `idpkCloudTtl` role, no IAM admin,
# which a full `tofu destroy` would need.
#
#   scripts/cloud-stop.sh check   prints the cluster's expiry, stops it if past
#   scripts/cloud-stop.sh now     stops it whatever its expiry
#
# Env: IDPK_GCP_PROJECT, IDPK_GCP_ZONE, IDPK_GCP_REGION, IDPK_DOMAIN,
# IDPK_DNS_ZONE; IDPK_CLOUD_TTL_HOURS (default 4) when the cluster has no
# idpk-expires label.
set -euo pipefail
mode=${1:-check}
project=${IDPK_GCP_PROJECT:?} zone=${IDPK_GCP_ZONE:-europe-west1-b}
region=${IDPK_GCP_REGION:-europe-west1} domain=${IDPK_DOMAIN:?} dns_zone=${IDPK_DNS_ZONE:?}
ttl=${IDPK_CLOUD_TTL_HOURS:-4}
cluster=idplatformkit
g() { gcloud --project "$project" --quiet "$@"; }

if json=$(g container clusters describe "$cluster" --zone "$zone" --format=json 2>/dev/null); then
	expires=$(jq -r '.resourceLabels["idpk-expires"] // empty' <<<"$json")
	if [ -z "$expires" ]; then
		created=$(jq -r .createTime <<<"$json")
		expires=$(( $(date -d "$created" +%s 2>/dev/null || date -j -f '%Y-%m-%dT%H:%M:%S' "${created%%[.+Z]*}" +%s) + ttl * 3600 ))
		echo "No idpk-expires label: created $created, TTL ${ttl} h"
	fi
	now=$(date +%s)
	echo "Cluster $cluster expires at $(date -u -d "@$expires" +%FT%TZ 2>/dev/null || date -u -r "$expires" +%FT%TZ)"
	if [ "$mode" = check ] && [ "$now" -lt "$expires" ]; then
		echo "Not expired: $(( (expires - now) / 60 )) min left"
		exit 0
	fi
	echo "Deleting the GKE cluster (its load balancer goes with it)"
	g container clusters delete "$cluster" --zone "$zone"
elif [ "$mode" = check ]; then
	echo "No cluster: checking for leftovers"
fi

if g sql instances describe idpk-shared >/dev/null 2>&1; then
	echo "Deleting Cloud SQL instance idpk-shared"
	g sql instances delete idpk-shared
fi

record="*.${domain}."
zone_name=${dns_zone//./-}
if [ -n "$(g dns record-sets list --zone "$zone_name" --name "$record" --type A --format='value(name)')" ]; then
	echo "Deleting DNS record $record"
	g dns record-sets delete "$record" --zone "$zone_name" --type A
fi

if g compute addresses describe idpk-gateway --region "$region" >/dev/null 2>&1; then
	echo "Releasing static IP idpk-gateway"
	g compute addresses delete idpk-gateway --region "$region"
fi

# PersistentVolumes' disks outlive the cluster (OpenBao's Raft volume did).
for disk in $(g compute disks list --verbosity=error --filter="labels.goog-k8s-cluster-name=$cluster AND zone:$zone AND -users:*" --format='value(name)'); do
	echo "Deleting leftover disk $disk"
	g compute disks delete "$disk" --zone "$zone"
done
echo "Nothing billed by the hour is left."
