#!/usr/bin/env bash
# `make secrets-init` (#81, docs/secrets.md): writes the installation's
# secrets, SOPS-encrypted, to its instances repository (secrets/), where
# Argo CD's installation-secrets Application syncs them and
# sops-secrets-operator decrypts them in the cluster.
#
# Each value comes from, in order: the secrets/ already in the instances
# repository (decrypted with the local age key), the current cluster (to
# migrate an existing one without changing anything), then .idpk.env (the
# OAuth Apps) or a new random value. Running it again changes nothing
# unless .idpk.env did.
#
# --no-push: write the encrypted files to .idpk/secrets/ only.
# Their namespaces aren't written here: the platform owns them
# (platform/namespaces/, Argo CD's platform-namespaces Application).
# Bash 3.2 compatible (macOS).
set -euo pipefail
cd "$(dirname "$0")/.."

push=1
[ "${1:-}" = --no-push ] && push=0

fail() { echo "secrets-init: $*" >&2; exit 1; }
for tool in sops age-keygen gh kubectl openssl; do
	command -v "$tool" >/dev/null || fail "$tool is missing (brew install sops age gh kubectl)"
done
env_file=${IDPK_ENV:-.idpk.env}
[ -f "$env_file" ] || fail "no $env_file: run make setup"
# shellcheck disable=SC1090
. "./$env_file"
: "${IDPK_GITHUB_ORG:?run make setup}" "${IDPK_INSTANCES_REPO:=instances}"
: "${AUTH_GITHUB_CLIENT_ID:?no portal OAuth App in .idpk.env: run make setup}"
: "${AUTH_GITHUB_CLIENT_SECRET:?no portal OAuth App in .idpk.env: run make setup}"
: "${DEX_GITHUB_CLIENT_ID:?no Dex OAuth App in .idpk.env: run make setup}"
: "${DEX_GITHUB_CLIENT_SECRET:?no Dex OAuth App in .idpk.env: run make setup}"
repo="$IDPK_GITHUB_ORG/$IDPK_INSTANCES_REPO"

# The installation's age key: the one secret kept outside Git. Losing it
# means re-creating every value (secrets-init with a new key).
key=${IDPK_AGE_KEY_FILE:-.idpk-age.key}
if [ ! -f "$key" ]; then
	# Classic X25519: every SOPS tool reads it (age 1.4 defaults to a post-quantum
	# hybrid key, 2 KB, that older sops and age versions refuse).
	(umask 077 && age-keygen -pq=false -o "$key" 2>/dev/null)
	echo "Created the installation's age key in $key: back it up, it isn't in Git."
fi
recipient=$(age-keygen -y "$key")
export SOPS_AGE_KEY_FILE="$PWD/$key"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p .idpk/secrets

# Fetches and decrypts <file> from the instances repository's secrets/ into
# $work/repo-<file> (empty if absent or not decryptable with this key).
fetch_repo() {
	local f="$work/repo-$1"
	if [ ! -f "$f" ]; then
		gh api "repos/$repo/contents/secrets/$1" --jq .content 2>/dev/null | base64 -d >"$f.enc" 2>/dev/null || true
		# The format is explicit: sops guesses it from the extension, and .enc
		# isn't one. Without it, nothing decrypted and every value was taken
		# from the cluster or regenerated.
		sops decrypt --input-type yaml --output-type yaml "$f.enc" >"$f" 2>/dev/null || : >"$f"
	fi
}
# Current value of <file> <secret> <key> in the repository: a stringData
# value as is, a data value still base64-encoded (never decoded into a
# shell variable, which drops NUL bytes and trailing newlines).
from_repo() {
	local f="$work/repo-$1"
	fetch_repo "$1"
	[ -s "$f" ] || return 0
	SECRET=$2 KEY=$3 yq -r '.spec.secretTemplates[] | select(.name == strenv(SECRET)) | (.stringData[strenv(KEY)] // .data[strenv(KEY)]) // ""' "$f"
}
# Current value of <namespace> <secret> <key> in the cluster, if any.
from_cluster() {
	kubectl get secret "$2" -n "$1" -o jsonpath="{.data.$3}" 2>/dev/null | base64 -d 2>/dev/null || true
}
# The value to use: repository, then cluster, then <fallback command>.
value() {
	local file=$1 ns=$2 secret=$3 k=$4; shift 4
	local v
	v=$(from_repo "$file" "$secret" "$k")
	[ -n "$v" ] || v=$(from_cluster "$ns" "$secret" "$k")
	[ -n "$v" ] || v=$("$@")
	printf '%s' "$v"
}
random() { openssl rand -hex 24; }
random_key() { openssl rand 32 | base64; }

command -v yq >/dev/null || fail "yq is missing (brew install yq)"

pg_password=$(value postgres-system.yaml postgres-system postgres-admin-conn password random)
argocd_secret=$(value dex.yaml dex dex-secrets ARGOCD_CLIENT_SECRET random)
openbao_secret=$(value dex.yaml dex dex-secrets OPENBAO_CLIENT_SECRET random)
# The unseal key is 32 raw bytes: carried base64-encoded.
unseal=$(from_repo openbao-system.yaml openbao-unseal key)
[ -n "$unseal" ] || unseal=$(kubectl get secret openbao-unseal -n openbao-system -o jsonpath='{.data.key}' 2>/dev/null || true)
[ -n "$unseal" ] || unseal=$(random_key)

sopssecret() { # <namespace>, then the secretTemplates on stdin
	printf 'apiVersion: isindir.github.com/v1alpha3\nkind: SopsSecret\nmetadata:\n  name: installation\n  namespace: %s\nspec:\n  secretTemplates:\n' "$1"
	cat
}

sopssecret postgres-system >"$work/postgres-system.yaml" <<EOF
    - name: postgres-server-auth
      stringData:
        postgres-password: "$pg_password"
    - name: postgres-admin-conn
      stringData:
        endpoint: postgres-server-postgresql.postgres-system.svc.cluster.local
        port: "5432"
        username: postgres
        password: "$pg_password"
EOF
sopssecret openbao-system >"$work/openbao-system.yaml" <<EOF
    - name: openbao-unseal
      data:
        key: "$unseal"
    - name: openbao-oidc
      stringData:
        client-secret: "$openbao_secret"
EOF
sopssecret dex >"$work/dex.yaml" <<EOF
    - name: dex-secrets
      stringData:
        IDPK_GITHUB_ORG: "$IDPK_GITHUB_ORG"
        GITHUB_CLIENT_ID: "$DEX_GITHUB_CLIENT_ID"
        GITHUB_CLIENT_SECRET: "$DEX_GITHUB_CLIENT_SECRET"
        ARGOCD_CLIENT_SECRET: "$argocd_secret"
        OPENBAO_CLIENT_SECRET: "$openbao_secret"
EOF
sopssecret argocd >"$work/argocd.yaml" <<EOF
    - name: dex-argocd
      labels:
        app.kubernetes.io/part-of: argocd
      stringData:
        clientSecret: "$argocd_secret"
EOF
sopssecret backstage-system >"$work/backstage-system.yaml" <<EOF
    - name: portal-secrets
      stringData:
        AUTH_GITHUB_CLIENT_ID: "$AUTH_GITHUB_CLIENT_ID"
        AUTH_GITHUB_CLIENT_SECRET: "$AUTH_GITHUB_CLIENT_SECRET"
EOF

files="postgres-system.yaml openbao-system.yaml dex.yaml argocd.yaml backstage-system.yaml"
changed=""
for f in $files; do
	# Unchanged values: keep the current ciphertext, so Git shows no change.
	fetch_repo "$f"
	if [ -s "$work/repo-$f" ] && [ "$(yq -o json '.spec' "$work/repo-$f")" = "$(yq -o json '.spec' "$work/$f")" ]; then
		cp "$work/repo-$f.enc" ".idpk/secrets/$f"
		continue
	fi
	sops encrypt --age "$recipient" --encrypted-regex '^(data|stringData)$' \
		--input-type yaml --output-type yaml "$work/$f" >".idpk/secrets/$f"
	changed="$changed $f"
done

cat >.idpk/secrets/README.md <<EOF
# Installation secrets

Written by \`make secrets-init\` in the IdPlatformKit Orchestrator, SOPS-encrypted
with this installation's age key (recipient \`$recipient\`). Only values are
encrypted. Argo CD's \`installation-secrets\` Application syncs this folder;
sops-secrets-operator decrypts it in the cluster. Don't edit by hand: run
\`make secrets-init\` again.
EOF

if [ -z "$changed" ]; then
	echo "Secrets unchanged."
else
	echo "Encrypted:$changed"
fi
[ "$push" = 1 ] || { echo "Written to .idpk/secrets/ (not pushed)."; exit 0; }

pushed=0
for f in README.md $files; do
	sha=$(gh api "repos/$repo/contents/secrets/$f" --jq .sha 2>/dev/null || true)
	current=$(gh api "repos/$repo/contents/secrets/$f" --jq .content 2>/dev/null | base64 -d 2>/dev/null || true)
	[ "$current" = "$(cat ".idpk/secrets/$f")" ] && continue
	args=(-X PUT "repos/$repo/contents/secrets/$f" -f message="chore: installation secrets ($f)" \
		-f content="$(base64 <".idpk/secrets/$f" | tr -d '\n')")
	[ -n "$sha" ] && args+=(-f sha="$sha")
	gh api "${args[@]}" >/dev/null
	pushed=$((pushed + 1))
done
echo "Pushed $pushed file(s) to https://github.com/$repo/tree/main/secrets"
