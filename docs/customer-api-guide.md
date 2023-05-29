# Jazebeh SMS API · Developer guide

Use the Jazebeh API from your company’s backend to send SMS messages to Iranian mobile numbers and track delivery. Ask your Jazebeh contact for a customer API key and an assigned sending line. The key needs `senders:read`, `messages:send`, and `messages:read` for the walkthrough below. Keep it in your server’s secret store and out of browser code, URLs, and logs.

**Base URL** `https://api.jazebeh.ir/v1`  
**API reference** [Interactive documentation](https://api.jazebeh.ir/docs/) · [OpenAPI schema](https://api.jazebeh.ir/openapi.yaml)

## 1. Find your sender ID

These examples use Bash, curl, jq, and uuidgen. Run them in the same shell.

```bash
BASE=https://api.jazebeh.ir/v1
read -rsp 'Customer API key: ' API_KEY; echo
curl -fsS "$BASE/senders" -H "X-API-Key: $API_KEY" | jq '.items'
```

Choose an active entry and copy its `sender_id`. If your line is missing, ask your Jazebeh contact to check the assignment.

## 2. Send one SMS

This request submits a live SMS. For an integration test, enter a phone you control in the format `989XXXXXXXXX`. An optional leading plus is accepted.

```bash
read -rp 'Assigned sender ID: ' SENDER
read -rp 'Test recipient: ' PHONE
CLIENT_ID=$(uuidgen)
IDEMPOTENCY_KEY=$(uuidgen)
PAYLOAD=$(jq -n --arg id "$CLIENT_ID" --arg sender "$SENDER" --arg phone "$PHONE" \
  '{client_message_id:$id, sender_id:$sender, recipient:$phone,
    body:"Jazebeh SMS integration test", message_type:"informational"}')

send_sms() {
  curl -sS "$BASE/messages" \
    -H "X-API-Key: $API_KEY" -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
    -H 'Content-Type: application/json' --data-binary "$PAYLOAD"
}
RESPONSE=$(send_sms)
echo "$RESPONSE" | jq .
MESSAGE_ID=$(jq -er '.message.message_id' <<< "$RESPONSE")
```

HTTP **202 Accepted** means the gateway saved the message for asynchronous processing. Save the returned `message.message_id` UUID to track delivery.

In your application, persist the payload, client message ID, and idempotency key before the first POST. Each logical request needs an idempotency key of 16–128 characters. If the connection drops before you receive a response, retry the same operation with the same key and payload. In the example, call `send_sms` again in the same shell. Generating new IDs starts a new send. Client message IDs must be unique across your customer account, including across API keys.

| Request field | Accepted values |
|---|---|
| `client_message_id` | Required. Your unique ID, 1–128 characters |
| `sender_id`, `recipient` | Required. Assigned sender ID and destination mobile number |
| `body` | Required. UTF-8 text, 1–900 Unicode code points, up to 3,600 bytes |
| `message_type` | Optional. Defaults to `standard`. Also accepts `otp`, `transactional`, `commitment`, `informational`, or `advertising` |
| `client_reference` | Optional business reference, 1–128 characters |
| `delivery_options` | Optional object. `retry_count` (0–10) controls provider delivery retries. `validity_period_seconds` (0–172800) sets validity from acceptance. Both default to zero, with zero validity using the provider default |

## 3. Check delivery asynchronously

```bash
curl -fsS "$BASE/messages/$MESSAGE_ID" -H "X-API-Key: $API_KEY" |
  jq '{message_id, status, verification_state, last_status_at, delivered_at}'
```

Poll this GET with increasing intervals. The gateway updates the record in the background. For a live integration test, also confirm receipt on the test phone.

| Status | How to handle it |
|---|---|
| `accepted`, `queued`, `submitting` | Submission is in progress. Poll later. |
| `provider_accepted`, `delivery_pending` | The provider has accepted the message or delivery is pending. Keep polling. |
| `submission_unknown` | The submission outcome is uncertain. Keep the existing ID while the gateway reconciles it. A fresh send could duplicate the SMS. |
| `delivered` | The provider reported delivery. |
| `failed`, `blacklisted`, `provider_rejected` | An unsuccessful outcome was recorded. Inspect verification state before treating it as final. |
| `manual_review` | Contact Jazebeh with the message ID. |

Read `verification_state` alongside `status`. A `provisional` result can change, including a delivery or rejection. A `verified` result has been confirmed by a later matching observation. A verification state of `manual_review` requires operator investigation.

To recover a message by your own ID or check several records at once:

```bash
jq -n --arg id "$CLIENT_ID" '{client_message_ids:[$id]}' |
  curl -fsS "$BASE/messages/lookup" -H "X-API-Key: $API_KEY" \
    -H 'Content-Type: application/json' --data-binary @- | jq '.items'
```

Batch lookup accepts up to 100 identifiers across both lists. It checks the provider for each matching message. If a message is awaiting submission, the request can return 409. If a fresh status is unavailable for any match, the whole request returns 503. Use the single-message GET endpoint to read the stored status.

## 4. Verify a two-way integration with two phones

Ask for a service number that supports replies and a key with `inbound:read` and `reports:read` in addition to the three scopes above. Your backend uses the opaque `sender_id`; the person replying uses the dialable service number. The sender list returns the ID and label. Ask your Jazebeh contact for the service number if you do not know it.

1. Before sending, record a UTC start time and a reference for this test using the commands below. Add `client_reference` with that reference to each outgoing payload. Use two phones you control, a distinct client message ID and idempotency key per send, and a short, different reply code in each SMS body. Keep a mapping of phone, expected code, client ID and returned gateway UUID.
2. Track each UUID with the single-message GET in section 3. Once submitted, use the batch lookup to request a fresh observation for both client IDs. Check that the returned IDs match the two accepted messages. A 503 from fresh lookup means the gateway could not obtain a complete fresh result. Read the stored status and retry lookup later.
3. On each handset, read the SMS and send its code back to the assigned service number from the same SIM that received it. A handset reply is a separate inbound message. Correlate by sender ID, originating phone, reply code and time window. The inbound API has no outbound-message UUID field.

Run this **before** the two sends in the same Bash session as the earlier examples. In the section 2 payload, add `--arg ref "$REF"` to the jq arguments and `client_reference:$ref` to the object.

```bash
FROM=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
REF=$(uuidgen)
```

After replying, run the following for each phone. Set `PHONE` to its mobile number. Refresh `TO` on each new poll so a late reply can enter the window.

```bash
TO=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
curl -fsSG "$BASE/inbound-messages" -H "X-API-Key: $API_KEY" \
  --data-urlencode "sender_id=$SENDER" --data-urlencode "from_number=${PHONE#+}" \
  --data-urlencode "from=$FROM" --data-urlencode "to=$TO" |
  jq '{items, next_cursor}'
```

Match the expected `message` text and `from_number` for each phone. Persist each `inbound_message_id` so overlapping polls can safely deduplicate replies. If `next_cursor` is present, fetch the remaining pages with the same filters and the **same** `TO` before advancing the window. An HTTP 200 response with no matching item can mean the next import has yet to run. Check the destination service number and ownership at the provider’s receipt time if replies continue to be missing.

Use the same reference to reconcile the outbound report against both accepted UUIDs. The total summary should show two messages and, once delivery is recorded for both, two delivered. Other traffic on the same line is excluded by the reference.

```bash
for route in messages summary; do
  extra=()
  if [[ $route == summary ]]; then extra=(--data-urlencode granularity=total); fi
  curl -fsSG "$BASE/reports/$route" -H "X-API-Key: $API_KEY" \
    --data-urlencode "client_reference=$REF" --data-urlencode "sender_id=$SENDER" \
    --data-urlencode "from=$FROM" --data-urlencode "to=$TO" "${extra[@]}" | jq .
done
```

## Other endpoints

Paths are relative to the base URL. All calls require the customer’s API key.

| Method and path | Scope | Usage |
|---|---|---|
| POST `/messages/batch` | `messages:send` | Send `{"messages":[...]}` with one idempotency key and a distinct client message ID per item. Up to 200 items, subject to deployment limits. Validation and acceptance are atomic. |
| GET `/reports/messages` | `reports:read` | List messages with required RFC3339 `from` (inclusive) and `to` (exclusive). |
| GET `/reports/summary` | `reports:read` | Use the same time range and a required `granularity` of `day`, `week`, `month`, or `total`. |
| GET `/inbound-messages` | `inbound:read` | Retrieve SMS received during any period your company owned the line. Earlier periods remain readable after transfer. |
| GET `/account/balance`, GET `/account/ledger` | `account:read` | Financial processing is disabled. Authorized calls return HTTP 501. |

For paginated results, pass the returned `next_cursor` as `cursor` on the next request and keep the original filters.

## Handling errors

Read the HTTP status and the JSON problem’s `code`. Check the payload on validation errors, check the customer key on 401, and check its scopes or sender assignment on authorization errors. A 409 can indicate a reused idempotency key with changed content or a duplicate client message ID. Reconcile the original request before submitting again. For 429 or transient server errors, back off and preserve the original send identifiers when retrying.

For support, provide the response’s `X-Request-Id`, your client message ID, the gateway message ID if available, and the UTC time. Keep your API key private.
