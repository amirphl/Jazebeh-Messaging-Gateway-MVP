#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  cat <<'EOF'
Usage:
  TEST_RECIPIENT=989121234567 \
  TEST_SENDER_NUMBER=982142750000 \
  TEST_PROVIDER_KEY_ID=UNASSIGNED_CREDENTIAL_UUID \
  CONFIRM_REAL_SMS=I_OWN_THE_RECIPIENT \
  bash scripts/test-local.sh

Optional environment:
  TEST_CONTAINER=jazebeh-host-test   Running app container (default)
  TEST_ROOT=http://127.0.0.1:8080   Gateway origin
  TEST_SENDER_ID=snd_...            Reuse a sender instead of looking it up
  RUN_PROJECT_TESTS=1               Run make verify/offline/integration first
  POLL_ATTEMPTS=36                  Five-second attempts per message batch
  REQUIRE_DELIVERED=1               Require handset delivery; default 0 allows pending

The live canary sends exactly three real SMS messages: one single message and
one two-item batch. It creates fresh customers/keys, tests all public routes,
and releases its outbound sender assignment and revokes generated keys on exit. Message and admin records are retained.
EOF
}

if [[ ${1:-} == "--help" || ${1:-} == "-h" ]]; then
  usage
  exit 0
fi

CURRENT_STEP="initialization"
BODY=""
HTTP_STATUS=""
KEY_IDS=()
SENDER_ASSIGNED=false
PROVIDER_ASSIGNED=false

cleanup() {
  local rc=$?
  set +e
  if [[ -n ${TEST_CONTAINER:-} ]]; then
    if [[ $PROVIDER_ASSIGNED == true ]]; then
      docker exec "$TEST_CONTAINER" /app/jazebeh admin provider-key-unassign --customer "$CUSTOMER" --key "$TEST_PROVIDER_KEY_ID" --actor local-canary || rc=1
    fi
    if [[ $SENDER_ASSIGNED == true ]]; then
      docker exec "$TEST_CONTAINER" /app/jazebeh admin sender-unassign --customer "$CUSTOMER" --sender "$SENDER" || rc=1
    fi
    local id
    for id in "${KEY_IDS[@]}"; do
      docker exec "$TEST_CONTAINER" /app/jazebeh admin key-revoke --key "$id" >/dev/null 2>&1 || true
    done
  fi
  if ((rc == 0)); then
    printf '\nPASS: all requested local checks completed. Temporary API keys were revoked.\n'
  else
    printf '\nFAIL: local verification stopped at step: %s\n' "$CURRENT_STEP" >&2
  fi
  exit "$rc"
}
trap cleanup EXIT

on_error() {
  local rc=$?
  local line=$1
  local command=$2
  set +e
  printf '\nERROR: step=%s line=%s exit=%s\nCOMMAND: %s\n' \
    "$CURRENT_STEP" "$line" "$rc" "$command" >&2
  if [[ -n $BODY ]]; then
    printf 'RESPONSE: %s\n' "$BODY" >&2
  fi
  exit "$rc"
}
trap 'on_error "$LINENO" "$BASH_COMMAND"' ERR

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

step() {
  CURRENT_STEP=$1
  shift
  printf '\n==> %s\n' "$CURRENT_STEP"
  "$@"
}

for dependency in docker curl python3 make; do
  command -v "$dependency" >/dev/null 2>&1 || die "Missing dependency: $dependency"
done

: "${TEST_PROVIDER_KEY_ID:?Select an enabled unassigned provider key UUID from provider-key-list}"
: "${TEST_RECIPIENT:?Set TEST_RECIPIENT to a phone you control}"
: "${TEST_SENDER_NUMBER:?Set TEST_SENDER_NUMBER to an approved Candoo service number}"
: "${CONFIRM_REAL_SMS:?Set CONFIRM_REAL_SMS=I_OWN_THE_RECIPIENT to authorize three real SMS messages}"

[[ $CONFIRM_REAL_SMS == I_OWN_THE_RECIPIENT ]] || \
  die "Set CONFIRM_REAL_SMS=I_OWN_THE_RECIPIENT after verifying the recipient"
[[ $TEST_RECIPIENT =~ ^\+?989[0-9]{9}$ ]] || die "Invalid TEST_RECIPIENT; use 989XXXXXXXXX"
[[ $TEST_SENDER_NUMBER =~ ^98[0-9]{3,18}$ ]] || die "Invalid TEST_SENDER_NUMBER; use 98... format"

TEST_CONTAINER=${TEST_CONTAINER:-jazebeh-host-test}
TEST_ROOT=${TEST_ROOT:-http://127.0.0.1:8080}
RUN_PROJECT_TESTS=${RUN_PROJECT_TESTS:-1}
POLL_ATTEMPTS=${POLL_ATTEMPTS:-36}
REQUIRE_DELIVERED=${REQUIRE_DELIVERED:-0}
[[ $POLL_ATTEMPTS =~ ^[1-9][0-9]*$ ]] || die "POLL_ATTEMPTS must be a positive integer"
[[ $REQUIRE_DELIVERED == 0 || $REQUIRE_DELIVERED == 1 ]] || die "REQUIRE_DELIVERED must be 0 or 1"
[[ $(docker inspect -f '{{.State.Running}}' "$TEST_CONTAINER" 2>/dev/null) == true ]] || \
  die "App container is not running: $TEST_CONTAINER"

admin() {
  docker exec "$TEST_CONTAINER" /app/jazebeh admin "$@"
}

request() {
  local method=$1
  local path=$2
  local expected=$3
  local key=${4:-}
  local data=${5:-}
  local idem=${6:-}
  local raw
  local -a args=(-sS --noproxy '*' -X "$method" -w $'\n%{http_code}')
  CURRENT_STEP="$method $path (expect $expected)"
  if [[ -n $key ]]; then
    args+=(-H "X-API-Key: $key")
  fi
  if [[ -n $idem ]]; then
    args+=(-H "Idempotency-Key: $idem")
  fi
  if [[ -n $data ]]; then
    args+=(-H 'Content-Type: application/json' --data-binary "$data")
  fi
  args+=("$TEST_ROOT$path")
  if ! raw=$(curl "${args[@]}" 2>&1); then
    BODY=$raw
    printf 'Curl transport failure for %s %s\n%s\n' "$method" "$path" "$raw" >&2
    return 1
  fi
  HTTP_STATUS=${raw##*$'\n'}
  BODY=${raw%$'\n'*}
  if [[ $HTTP_STATUS != "$expected" ]]; then
    printf 'Expected HTTP %s, received %s for %s %s\n' \
      "$expected" "$HTTP_STATUS" "$method" "$path" >&2
    return 1
  fi
}

json_value() {
  printf '%s' "$BODY" | python3 -c "$1"
}

json_assert() {
  CURRENT_STEP=$1
  local code=$2
  printf '%s' "$BODY" | python3 -c "$code"
}

issue_key() {
  local customer=$1
  local permissions=$2
  local output
  CURRENT_STEP="Issue API key for $customer"
  output=$(admin key-issue --customer "$customer" --scopes "$permissions")
  KEY_ID=$(sed -n 's/^key_id=//p' <<<"$output")
  KEY_SECRET=$(sed -n 's/^api_key=//p' <<<"$output")
  [[ -n $KEY_ID && -n $KEY_SECRET ]] || die "Could not parse key-issue output"
  KEY_IDS+=("$KEY_ID")
}

poll_delivered() {
  local -a remaining=("$@")
  local attempt id state
  local -a next
  local -A last_states=()
  for ((attempt = 1; attempt <= POLL_ATTEMPTS; attempt++)); do
    next=()
    for id in "${remaining[@]}"; do
      request GET "/v1/messages/$id" 200 "$MAIN_KEY"
      state=$(json_value 'import json,sys; print(json.load(sys.stdin)["status"])')
      if [[ $REQUIRE_DELIVERED == 1 && ( $state == provider_accepted || $state == delivery_pending ) ]]; then
        request POST /v1/messages/lookup 200 "$MAIN_KEY" "{\"message_ids\":[\"$id\"]}"
        state=$(json_value 'import json,sys; print(json.load(sys.stdin)["items"][0]["status"])')
      fi
      last_states[$id]=$state
      printf 'poll=%d message=%s status=%s\n' "$attempt" "$id" "$state"
      case $state in
        delivered)
          ;;
        failed|blacklisted|provider_rejected|manual_review)
          die "Message $id entered terminal failure state $state: $BODY"
          ;;
        *)
          next+=("$id")
          ;;
      esac
    done
    remaining=("${next[@]}")
    if ((${#remaining[@]} == 0)); then
      DELIVERY_CONFIRMED=1
      return 0
    fi
    sleep 5
  done
  for id in "${remaining[@]}"; do
    case ${last_states[$id]} in
      provider_accepted|delivery_pending)
        ;;
      *)
        die "Message $id did not reach a provider-accepted state: ${last_states[$id]}; last response: $BODY"
        ;;
    esac
  done
  if [[ $REQUIRE_DELIVERED == 1 ]]; then
    die "Timed out waiting for delivered status: ${remaining[*]}; last response: $BODY"
  fi
  DELIVERY_CONFIRMED=0
  printf 'NOTICE: Candoo accepted all messages; handset delivery is still pending. Continuing without treating that as a failure.\n'
}

configure_build_proxy() {
  local http=${HTTP_PROXY:-${http_proxy:-}}
  local https=${HTTPS_PROXY:-${https_proxy:-}}
  if [[ -z $http && -z $https ]]; then
    if (exec 3<>/dev/tcp/127.0.0.1/12334) 2>/dev/null; then
      http='http://127.0.0.1:12334'
      https=$http
    fi
  fi
  http=${http:-$https}
  https=${https:-$http}
  if [[ -z $http && -z $https ]]; then
    return 0
  fi
  BUILD_HTTP_PROXY=$http
  BUILD_HTTPS_PROXY=$https
  export BUILD_HTTP_PROXY BUILD_HTTPS_PROXY
  if [[ $http$https =~ (127\.0\.0\.1|localhost|\[::1\]) ]]; then
    export DOCKER_BUILD_NETWORK=${DOCKER_BUILD_NETWORK:-host}
    printf 'Using available loopback proxy for builds; Docker build network: %s\n' "$DOCKER_BUILD_NETWORK"
  else
    printf 'Using configured HTTP(S) proxies for dependency-enabled builds\n'
  fi
}

configure_build_proxy
printf 'Real-SMS canary: three messages to %s through sender %s\n' \
  "$TEST_RECIPIENT" "$TEST_SENDER_NUMBER"

if [[ $RUN_PROJECT_TESTS == 1 ]]; then
  step "Run native contract, vet, race, and build checks" make verify
  step "Run dependency-free race tests" make offline-test
  step "Run disposable Docker/PostgreSQL integration tests" env \
    BUILD_HTTP_PROXY="${BUILD_HTTP_PROXY:-}" BUILD_HTTPS_PROXY="${BUILD_HTTPS_PROXY:-}" \
    DOCKER_BUILD_NETWORK="${DOCKER_BUILD_NETWORK:-}" ./scripts/test-in-docker.sh
elif [[ $RUN_PROJECT_TESTS != 0 ]]; then
  die "RUN_PROJECT_TESTS must be 0 or 1"
fi

step "Check gateway health" request GET /health 200
json_assert 'Validate health response' \
  'import json,sys; d=json.load(sys.stdin); assert d["status"] == "ok", d'
step "Check OpenAPI download" request GET /openapi.yaml 200
[[ $BODY == *'operationId: createMessage'* ]] || die "OpenAPI contract is missing createMessage"
step "Check bundled Swagger UI" request GET /docs/ 200
[[ $BODY == *'Jazebeh API'* ]] || die "Swagger UI page is invalid"
CURRENT_STEP="Verify the app runtime has no proxy configuration"
docker exec "$TEST_CONTAINER" sh -c 'test -z "${HTTP_PROXY:-}${HTTPS_PROXY:-}${http_proxy:-}${https_proxy:-}"' || \
  die "Runtime proxy variables are set in $TEST_CONTAINER; proxies are permitted only during image builds"
CURRENT_STEP="Check direct Candoo DNS and HTTPS from the app runtime"
docker exec "$TEST_CONTAINER" sh -c 'getent hosts api.candoosms.com >/dev/null && wget -q -T 10 -O /dev/null https://api.candoosms.com' || \
  die "Direct Candoo access failed in $TEST_CONTAINER; use the proxy-free host-network runtime with working host DNS"
CURRENT_STEP="Check real Candoo credential and balance endpoint"
admin provider-balance --key "$TEST_PROVIDER_KEY_ID" >/dev/null

RUN_ID="local-$(date -u +%Y%m%dT%H%M%SZ)-$$"
FROM=$(date -u -d '1 hour ago' +%Y-%m-%dT%H:%M:%SZ)
TO=$(date -u -d '+1 day' +%Y-%m-%dT%H:%M:%SZ)
PERMISSIONS='messages:send,messages:read,senders:read,reports:read,inbound:read,account:read'

CURRENT_STEP="Create primary test customer"
CUSTOMER=$(admin customer-create --name "$RUN_ID-primary")
admin provider-key-assign --key "$TEST_PROVIDER_KEY_ID" --customer "$CUSTOMER" --actor local-canary
PROVIDER_ASSIGNED=true
admin customer-price-set --customer "$CUSTOMER" --amount 300 --actor local-canary
admin wallet-topup --customer "$CUSTOMER" --amount 900 --actor local-canary --reason "Three test messages" --idempotency-key "$RUN_ID-credit"
issue_key "$CUSTOMER" "$PERMISSIONS"
MAIN_KEY_ID=$KEY_ID
MAIN_KEY=$KEY_SECRET

CURRENT_STEP="Create or reuse approved sender"
if [[ -n ${TEST_SENDER_ID:-} ]]; then
  SENDER=$TEST_SENDER_ID
else
  SENDER=$(admin sender-list | awk -v number="$TEST_SENDER_NUMBER" '$2 == number {print $1; exit}')
  if [[ -z $SENDER ]]; then
    SENDER=$(admin sender-create --number "$TEST_SENDER_NUMBER" --label "$RUN_ID sender")
  fi
fi
admin sender-assign --customer "$CUSTOMER" --sender "$SENDER"
SENDER_ASSIGNED=true

step "List assigned senders" request GET /v1/senders 200 "$MAIN_KEY"
json_assert 'Validate assigned sender' \
  'import json,sys; d=json.load(sys.stdin); assert any(x["status"] == "active" for x in d["items"]), d'

SINGLE_PAYLOAD="{\"client_message_id\":\"$RUN_ID-single\",\"sender_id\":\"$SENDER\",\"recipient\":\"$TEST_RECIPIENT\",\"body\":\"Jazebeh local single canary\",\"message_type\":\"informational\",\"delivery_options\":{\"retry_count\":0,\"validity_period_seconds\":3600}}"
SINGLE_IDEM="$RUN_ID-single-idem"

step "Accept one real single SMS" request POST /v1/messages 202 "$MAIN_KEY" "$SINGLE_PAYLOAD" "$SINGLE_IDEM"
SINGLE_ID=$(json_value 'import json,sys; print(json.load(sys.stdin)["message"]["message_id"])')
json_assert 'Validate single acceptance' \
  'import json,sys; d=json.load(sys.stdin); assert d["message"]["status"] == "accepted", d'

step "Replay single acceptance idempotently" request POST /v1/messages 202 "$MAIN_KEY" "$SINGLE_PAYLOAD" "$SINGLE_IDEM"
json_assert 'Compare single replay with original' \
  "import json,sys; d=json.load(sys.stdin); assert d['message']['message_id'] == '$SINGLE_ID', d"

BATCH_PAYLOAD="{\"messages\":[{\"client_message_id\":\"$RUN_ID-batch-1\",\"sender_id\":\"$SENDER\",\"recipient\":\"$TEST_RECIPIENT\",\"body\":\"Jazebeh local batch canary 1\",\"message_type\":\"informational\",\"delivery_options\":{\"retry_count\":0,\"validity_period_seconds\":3600}},{\"client_message_id\":\"$RUN_ID-batch-2\",\"sender_id\":\"$SENDER\",\"recipient\":\"$TEST_RECIPIENT\",\"body\":\"Jazebeh local batch canary 2\",\"message_type\":\"informational\",\"delivery_options\":{\"retry_count\":0,\"validity_period_seconds\":3600}}]}"
BATCH_IDEM="$RUN_ID-batch-idem"

step "Accept one real two-item batch" request POST /v1/messages/batch 202 "$MAIN_KEY" "$BATCH_PAYLOAD" "$BATCH_IDEM"
BATCH_ID_TEXT=$(json_value 'import json,sys; d=json.load(sys.stdin); [print(x["message_id"]) for x in d["messages"]]')
mapfile -t BATCH_IDS <<<"$BATCH_ID_TEXT"
((${#BATCH_IDS[@]} == 2)) || die "Batch did not return two UUIDs: $BODY"
json_assert 'Validate batch ordering and count' \
  "import json,sys; d=json.load(sys.stdin); assert d['accepted_count'] == 2, d; assert [x['client_message_id'] for x in d['messages']] == ['$RUN_ID-batch-1','$RUN_ID-batch-2'], d"

step "Replay batch acceptance idempotently" request POST /v1/messages/batch 202 "$MAIN_KEY" "$BATCH_PAYLOAD" "$BATCH_IDEM"
json_assert 'Compare batch replay with original' \
  "import json,sys; d=json.load(sys.stdin); assert [x['message_id'] for x in d['messages']] == ['${BATCH_IDS[0]}','${BATCH_IDS[1]}'], d"

step "Wait for all three real messages to reach delivered state" poll_delivered "$SINGLE_ID" "${BATCH_IDS[@]}"

step "Read single message detail" request GET "/v1/messages/$SINGLE_ID" 200 "$MAIN_KEY"
json_assert 'Validate message detail' \
  "import json,sys; d=json.load(sys.stdin); assert d['message_id'] == '$SINGLE_ID', d; assert d['status'] in ('delivered','delivery_pending','provider_accepted'), d; assert d['financial_state'] == 'charged' and d['charged_amount_toman'] == 300, d"

LOOKUP_PAYLOAD="{\"message_ids\":[\"$SINGLE_ID\"],\"client_message_ids\":[\"$RUN_ID-single\",\"$RUN_ID-batch-1\",\"$RUN_ID-batch-2\"]}"
step "Lookup and deduplicate all messages" request POST /v1/messages/lookup 200 "$MAIN_KEY" "$LOOKUP_PAYLOAD"
json_assert 'Validate lookup results' \
  "import json,sys; d=json.load(sys.stdin); assert len(d['items']) == 3, d; assert {'$SINGLE_ID','${BATCH_IDS[0]}','${BATCH_IDS[1]}'} == {x['message_id'] for x in d['items']}, d"

step "Read report page with body opt-in" request GET "/v1/reports/messages?from=$FROM&to=$TO&include_body=true&limit=1" 200 "$MAIN_KEY"
json_assert 'Validate first report page and cursor' \
  'import json,sys; d=json.load(sys.stdin); assert len(d["items"]) == 1, d; assert d["items"][0].get("body"), d; assert d["next_cursor"], d'
CURSOR=$(json_value 'import json,sys; print(json.load(sys.stdin)["next_cursor"])')

step "Read second keyset report page" request GET "/v1/reports/messages?from=$FROM&to=$TO&include_body=true&limit=1&cursor=$CURSOR" 200 "$MAIN_KEY"
json_assert 'Validate second report page' \
  'import json,sys; d=json.load(sys.stdin); assert len(d["items"]) == 1, d; assert d["items"][0].get("body"), d'

step "Verify report bodies are omitted by default" request GET "/v1/reports/messages?from=$FROM&to=$TO&limit=1" 200 "$MAIN_KEY"
json_assert 'Validate default body omission' \
  'import json,sys; d=json.load(sys.stdin); assert "body" not in d["items"][0], d'

step "Validate delivered summary counts" request GET "/v1/reports/summary?from=$FROM&to=$TO&granularity=total" 200 "$MAIN_KEY"
json_assert 'Check summary totals after idempotent replays' \
  "import json,sys; d=json.load(sys.stdin); b=d['buckets'][0]; assert b['total_messages'] == 3, d; assert b['charged_amount_toman'] == 900 and b['delivered'] + b['pending'] == 3, d; assert b['failed'] == 0 and b['blacklisted'] == 0 and b['rejected'] == 0, d"

step "List inbound messages through the authorized route" request GET "/v1/inbound-messages?limit=10" 200 "$MAIN_KEY"
json_assert 'Validate inbound response shape' \
  'import json,sys; d=json.load(sys.stdin); assert isinstance(d["items"], list), d'

step "Check wallet balance" request GET /v1/account/balance 200 "$MAIN_KEY"
json_assert 'Validate exact balance' 'import json,sys; assert json.load(sys.stdin)["available_amount_toman"] == 0'
step "Check ledger" request GET /v1/account/ledger 200 "$MAIN_KEY"
json_assert 'Validate ledger' 'import json,sys; assert [r["amount_toman"] for r in json.load(sys.stdin)["items"]] == [-600,-300,900]'

CURRENT_STEP="Create isolated second tenant"
OTHER_CUSTOMER=$(admin customer-create --name "$RUN_ID-other")
issue_key "$OTHER_CUSTOMER" "$PERMISSIONS"
OTHER_KEY=$KEY_SECRET

step "Verify cross-tenant detail returns 404" request GET "/v1/messages/$SINGLE_ID" 404 "$OTHER_KEY"
step "Verify cross-tenant lookup is empty" request POST /v1/messages/lookup 200 "$OTHER_KEY" "$LOOKUP_PAYLOAD"
json_assert 'Check empty foreign lookup' \
  'import json,sys; d=json.load(sys.stdin); assert d["items"] == [], d'
step "Verify cross-tenant report is empty" request GET "/v1/reports/summary?from=$FROM&to=$TO&granularity=total" 200 "$OTHER_KEY"
json_assert 'Check zero foreign summary' \
  'import json,sys; d=json.load(sys.stdin); assert d["buckets"][0]["total_messages"] == 0, d'
step "Verify cross-tenant sender list is empty" request GET /v1/senders 200 "$OTHER_KEY"
json_assert 'Check empty foreign senders' \
  'import json,sys; d=json.load(sys.stdin); assert d["items"] == [], d'
step "Verify cross-tenant inbound list is empty" request GET "/v1/inbound-messages?limit=10" 200 "$OTHER_KEY"
json_assert 'Check empty foreign inbound list' \
  'import json,sys; d=json.load(sys.stdin); assert d["items"] == [], d'
step "Reject another tenant using the primary sender" request POST /v1/messages 403 "$OTHER_KEY" "$SINGLE_PAYLOAD" "$RUN_ID-other-sender-idem"

CURRENT_STEP="Create read-only key for scope checks"
issue_key "$CUSTOMER" 'messages:read'
READ_KEY=$KEY_SECRET
step "Reject send without messages:send scope" request POST /v1/messages 403 "$READ_KEY" "$SINGLE_PAYLOAD" "$RUN_ID-read-only-idem"
step "Allow detail with messages:read scope" request GET "/v1/messages/$SINGLE_ID" 200 "$READ_KEY"
step "Reject senders without senders:read scope" request GET /v1/senders 403 "$READ_KEY"
step "Reject an invalid API key" request GET /v1/senders 401 invalid-key

INVALID_PAYLOAD="{\"client_message_id\":\"$RUN_ID-invalid\",\"sender_id\":\"$SENDER\",\"recipient\":\"$TEST_RECIPIENT\",\"body\":\"\"}"
step "Reject semantic validation failure" request POST /v1/messages 422 "$MAIN_KEY" "$INVALID_PAYLOAD" "$RUN_ID-invalid-idem"

step "List unresolved submissions without exposing message bodies" admin unknown-list

printf '\nLive canary passed for single, batch, status, lookup, reports, scopes, isolation, and finance routes.\n'
printf 'Inbound API authorization passed. To test actual inbound synchronization, enable inbound polling and send a separate SMS to %s.\n' "$TEST_SENDER_NUMBER"
printf 'Accepted message IDs: %s %s %s\n' "$SINGLE_ID" "${BATCH_IDS[@]}"
