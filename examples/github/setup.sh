#!/usr/bin/env sh
# Creates a webhook_in connection for GitHub in an existing Synapse project,
# using only Synapse's API. Optionally routes pull_request events to a URL.
#
#   SYNAPSE_API_KEY=syn_… GITHUB_WEBHOOK_SECRET=… sh examples/github/setup.sh
#   ROUTE_TO=https://ops.example.com/hook  (optional) also sends github.pull_request events there
set -eu

SYNAPSE_URL=${SYNAPSE_URL:-http://127.0.0.1:8080}
NAME=${NAME:-github}
: "${SYNAPSE_API_KEY:?set SYNAPSE_API_KEY (a project API key)}"
: "${GITHUB_WEBHOOK_SECRET:?set GITHUB_WEBHOOK_SECRET (at least 16 characters; the same value goes into GitHub)}"

field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p"; }

post() { # post URL BODY
  out=$(curl -sS -w '\n%{http_code}' -X POST "$1" -H "Authorization: Bearer $SYNAPSE_API_KEY" -H 'Content-Type: application/json' -d "$2")
  code=$(printf '%s' "$out" | tail -n 1)
  body=$(printf '%s' "$out" | sed '$d')
  case "$code" in 2*) printf '%s' "$body" ;; *) echo "POST $1 failed ($code): $body" >&2; exit 1 ;; esac
}

HOOK_ID=$(post "$SYNAPSE_URL/v1/connections" "{
  \"name\": \"$NAME\", \"kind\": \"webhook_in\",
  \"config\": {
    \"auth\": \"hmac_sha256\", \"signature_header\": \"X-Hub-Signature-256\",
    \"event_type_header\": \"X-GitHub-Event\", \"event_type_prefix\": \"github.\",
    \"idempotency_header\": \"X-GitHub-Delivery\"
  },
  \"secret\": {\"key\": \"$GITHUB_WEBHOOK_SECRET\"}
}" | field id)

if [ -n "${ROUTE_TO:-}" ]; then
  OUT_ID=$(post "$SYNAPSE_URL/v1/connections" "{\"name\": \"$NAME-destination\", \"kind\": \"http_out\", \"config\": {\"url\": \"$ROUTE_TO\"}}" | field id)
  post "$SYNAPSE_URL/v1/routes" "{
    \"name\": \"$NAME-pull-requests\", \"source_connection_id\": \"$HOOK_ID\",
    \"event_type\": \"github.pull_request\", \"destination_connection_id\": \"$OUT_ID\"
  }" >/dev/null
fi

cat <<EOF
GitHub connection created: $HOOK_ID
Point the repository webhook at:  <your public URL>/v1/hooks/$HOOK_ID
  content type: application/json   secret: the value of GITHUB_WEBHOOK_SECRET
EOF
