#!/usr/bin/env sh
# Connects Entropy to Synapse using only Synapse's API: a project and API key,
# a poll_http connection for Entropy's runs, an http_out connection to the
# demo receiver, and a route that sends failed or inconclusive runs to it.
# Entropy itself is not changed.
#
#   SYNAPSE_ADMIN_TOKEN=... sh examples/entropy/setup.sh
#
# Prints the project API key and the connection ids at the end.
set -eu

SYNAPSE_URL=${SYNAPSE_URL:-http://127.0.0.1:8080}
ENTROPY_URL=${ENTROPY_URL:-http://127.0.0.1:7400}
RECEIVER_URL=${RECEIVER_URL:-http://127.0.0.1:18099}
POLL_INTERVAL=${POLL_INTERVAL:-30}
SIGNING_KEY=${SIGNING_KEY:-entropy-demo-signing-key}
SLUG=${SLUG:-entropy}
: "${SYNAPSE_ADMIN_TOKEN:?set SYNAPSE_ADMIN_TOKEN}"

# field NAME reads "NAME":"value" from the JSON on stdin (enough for these responses).
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p"; }

post() { # post URL TOKEN BODY
  out=$(curl -sS -w '\n%{http_code}' -X POST "$1" -H "Authorization: Bearer $2" -H 'Content-Type: application/json' -d "$3")
  code=$(printf '%s' "$out" | tail -n 1)
  body=$(printf '%s' "$out" | sed '$d')
  case "$code" in 2*) printf '%s' "$body" ;; *) echo "POST $1 failed ($code): $body" >&2; exit 1 ;; esac
}

PROJECT_ID=$(post "$SYNAPSE_URL/v1/admin/projects" "$SYNAPSE_ADMIN_TOKEN" \
  "{\"slug\":\"$SLUG\",\"name\":\"Entropy\"}" | field id)
API_KEY=$(post "$SYNAPSE_URL/v1/admin/projects/$PROJECT_ID/api-keys" "$SYNAPSE_ADMIN_TOKEN" \
  '{"name":"entropy-setup"}' | field token)

POLL_ID=$(post "$SYNAPSE_URL/v1/connections" "$API_KEY" "{
  \"name\": \"entropy-runs\", \"kind\": \"poll_http\",
  \"config\": {
    \"list_url\": \"$ENTROPY_URL/api/runs\", \"items_path\": \"\", \"id_path\": \"id\",
    \"ready\": [{\"path\": \"state\", \"op\": \"eq\", \"value\": \"done\"}],
    \"detail_url\": \"$ENTROPY_URL/api/runs/{id}\",
    \"event_type\": \"entropy.run.finished\", \"interval_sec\": $POLL_INTERVAL
  }
}" | field id)

OUT_ID=$(post "$SYNAPSE_URL/v1/connections" "$API_KEY" "{
  \"name\": \"ops-webhook\", \"kind\": \"http_out\",
  \"config\": {\"url\": \"$RECEIVER_URL/hook\"},
  \"secret\": {\"signing_key\": \"$SIGNING_KEY\"}
}" | field id)

post "$SYNAPSE_URL/v1/routes" "$API_KEY" "{
  \"name\": \"failed-runs\", \"source_connection_id\": \"$POLL_ID\",
  \"event_type\": \"entropy.run.finished\",
  \"filter\": [{\"path\": \"payload.verdict\", \"op\": \"in\", \"value\": [\"failed\", \"inconclusive\"]}],
  \"destination_connection_id\": \"$OUT_ID\"
}" >/dev/null

cat <<EOF
Synapse is now polling Entropy.
  project id         $PROJECT_ID
  API key            $API_KEY      (shown once; keep it)
  entropy-runs       $POLL_ID
  ops-webhook        $OUT_ID
Try:
  curl -H "Authorization: Bearer $API_KEY" "$SYNAPSE_URL/v1/events?type=entropy.run.finished"
  curl -H "Authorization: Bearer $API_KEY" "$SYNAPSE_URL/v1/connections/$POLL_ID/health"
EOF
