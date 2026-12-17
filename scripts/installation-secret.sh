#!/usr/bin/env bash
# Prints one value of the installation's SOPS secrets (docs/secrets.md):
#   scripts/installation-secret.sh <file> <secret> <key>
# e.g. postgres-system.yaml postgres-admin-conn password. Read from the
# instances repository's secrets/, decrypted with the installation's age
# key. Used by `make cloud-up` to hand Cloud SQL its admin password.
set -euo pipefail
cd "$(dirname "$0")/.."
file=$1 secret=$2 key=$3
: "${IDPK_GITHUB_ORG:?no installation configured}" "${IDPK_INSTANCES_REPO:=instances}"
export SOPS_AGE_KEY_FILE="$PWD/${IDPK_AGE_KEY_FILE:-.idpk-age.key}"
[ -f "$SOPS_AGE_KEY_FILE" ] || { echo "installation-secret: no age key in $SOPS_AGE_KEY_FILE" >&2; exit 1; }
gh api "repos/$IDPK_GITHUB_ORG/$IDPK_INSTANCES_REPO/contents/secrets/$file" --jq .content | base64 -d |
	sops decrypt --input-type yaml --output-type yaml /dev/stdin |
	SECRET=$secret KEY=$key yq -r '.spec.secretTemplates[] | select(.name == strenv(SECRET)) | .stringData[strenv(KEY)] // ""' |
	{ read -r v || true; [ -n "$v" ] || { echo "installation-secret: no $secret/$key in secrets/$file" >&2; exit 1; }; printf '%s' "$v"; }
