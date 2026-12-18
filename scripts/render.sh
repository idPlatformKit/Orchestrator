#!/usr/bin/env bash
# Renders a template from local/ for this installation:
#   __LOCAL_CA__        (alone on its line) -> the local CA certificate,
#                       indented like the placeholder
#   __IDPK_GITHUB_ORG__ -> the installation's GitHub org
#   __IDPK_DOMAIN__     -> the installation's domain (default 127.0.0.1.nip.io)
#   __IDPK_DOMAIN_RE__  -> the same, as a regular expression (dots escaped)
# In the gcp profile (IDPK_PROFILE=gcp) there's no local CA: a `rootCA: |`
# line and the __LOCAL_CA__ line after it are dropped.
# Usage: scripts/render.sh <template> <output>
set -euo pipefail
template=$1 output=$2
ca=${LOCAL_CA_DIR:-.local-ca}/ca.crt
gcp=0
[ "${IDPK_PROFILE:-local}" = gcp ] && gcp=1
[ "$gcp" = 1 ] || [ -f "$ca" ] || { echo "No local CA in $ca: run make local-ca" >&2; exit 1; }
domain=${IDPK_DOMAIN:-127.0.0.1.nip.io}
domain_re=$(printf '%s' "$domain" | sed 's/\./\\\\./g')
mkdir -p "$(dirname "$output")"
awk -v ca="$ca" -v gcp="$gcp" '
	gcp && /^[[:space:]]*rootCA: \|[[:space:]]*$/ { next }
	gcp && /^[[:space:]]*__LOCAL_CA__[[:space:]]*$/ { next }
	/^[[:space:]]*__LOCAL_CA__[[:space:]]*$/ {
		match($0, /^[[:space:]]*/); indent = substr($0, 1, RLENGTH)
		while ((getline line < ca) > 0) print indent line
		close(ca); next
	}
	{ print }
' "$template" | sed -e "s|__IDPK_GITHUB_ORG__|${IDPK_GITHUB_ORG:-}|g" \
	-e "s|__IDPK_DOMAIN_RE__|${domain_re}|g" -e "s|__IDPK_DOMAIN__|${domain}|g" > "$output"
