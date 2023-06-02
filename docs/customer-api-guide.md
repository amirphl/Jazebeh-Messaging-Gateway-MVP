# Jazebeh SMS API · Developer guide

**Guide and API version** `1.1.0` · **Updated** `2026-12-30` · [فارسی](customer-api-guide.fa.md)

Use the Jazebeh API from your company’s backend to send SMS messages to Iranian mobile numbers and track delivery. Ask your Jazebeh contact for a customer API key and an assigned sending line. The key needs `senders:read`, `messages:send`, and `messages:read` for the walkthrough below. Keep it in your server’s secret store and out of browser code, URLs, and logs.

**Base URL** `https://api.jazebeh.ir/v1`  
**API reference** [Interactive documentation](https://api.jazebeh.ir/docs/) · [OpenAPI schema](https://api.jazebeh.ir/openapi.yaml)

Before a live send, ask support to enable sending, set your price and fund your wallet. Send exactly one `X-API-Key` header per request. The examples below use production and incur charges.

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
jq . <<< "$RESPONSE"
MESSAGE_ID=$(jq -er '.message.message_id' <<< "$RESPONSE")
```

HTTP **202 Accepted** means the gateway saved the message and debited the wallet for asynchronous processing. Save the returned `message.message_id` UUID to track delivery.

In your application, persist the payload, client message ID, and idempotency key before the first POST. Each logical request needs an idempotency key of 16–128 characters. If the connection drops before you receive a response, retry the same operation with the same key and payload. In the example, call `send_sms` again in the same shell. Generating new IDs starts a new send. Client message IDs must be unique across your customer account, including across API keys.

| Request field | Accepted values |
|---|---|
| `client_message_id` | Required. Your unique ID, 1–128 characters |
| `sender_id`, `recipient` | Required. Active sender ID (1–64 characters) and destination mobile number (ASCII digits) |
| `body` | Required. UTF-8 text, 1–900 Unicode code points, up to 3,600 bytes |
| `message_type` | Optional. Defaults to `standard`. Also accepts `otp`, `transactional`, `commitment`, `informational`, or `advertising` |
| `client_reference` | Optional business reference, 1–128 characters |
| `delivery_options` | Optional object. `retry_count` (0–10) controls provider delivery retries. `validity_period_seconds` (0–172800) sets validity from acceptance. Both default to zero, with zero validity using the provider default |

Use `Content-Type: application/json` for every POST. Send UTF-8, omit unused fields and use integer literals for options. Unknown fields, duplicate keys, explicit `null` and invalid Unicode are rejected. The default request limit is 8 MiB and deployments may lower it.

**Validity** — The gateway checks expiry from acceptance before submission. An expired unsent message fails and is refunded. The provider receives the full original duration, so delivery can occur after the acceptance-based deadline.

**Safe retries** — Keys apply across the customer account. Replaying an accepted operation with the same key and equivalent payload returns the original 202 without another debit, even after a price change. JSON field order, explicit defaults and the recipient’s leading `+` do not matter. Preserve batch order. Changing the operation or content causes a conflict. The JSON `request_id` and `accepted_at` stay unchanged. Each attempt gets its own response `X-Request-Id`. Resolve `message.status_url` against the host because it already starts with `/v1/`.

## 3. Check delivery asynchronously

```bash
curl -fsS "$BASE/messages/$MESSAGE_ID" -H "X-API-Key: $API_KEY" |
  jq '{message_id, status, verification_state, last_status_at, delivered_at}'
```

GET reads stored state. With status checks enabled, routine verification normally starts 18 hours after submission. A handset may already have received a `delivery_pending` message. Avoid resending. Stored `delivered_at` records the first saved delivery observation and can remain after a correction.

| Status | How to handle it |
|---|---|
| `accepted`, `queued`, `submitting` | Submission is in progress. Poll later. |
| `provider_accepted`, `delivery_pending` | The provider has accepted the message or delivery is pending. Keep polling. |
| `submission_unknown` | The submission outcome is uncertain. Keep the existing ID while the gateway reconciles it. A fresh send could duplicate the SMS. |
| `delivered` | The provider reported delivery. |
| `failed`, `blacklisted`, `provider_rejected` | An unsuccessful outcome was recorded. Inspect verification state before treating it as final. |
| `manual_review` | Contact Jazebeh with the message ID. |

Read `verification_state` alongside `status`. A `provisional` result can change, including a delivery or rejection. A `verified` result is final for automatic billing. A verification state of `manual_review` requires operator investigation.

To recover a message by your own ID or check several records at once:

```bash
jq -n --arg id "$CLIENT_ID" '{client_message_ids:[$id]}' |
  curl -fsS "$BASE/messages/lookup" -H "X-API-Key: $API_KEY" \
    -H 'Content-Type: application/json' --data-binary @- | jq '.items'
```

Supply 1–100 identifiers in total across `message_ids` (gateway UUIDs) and `client_message_ids`. Either list can be omitted. Results contain each matching customer message once, newest first. Unmatched IDs are omitted. Match by ID, never by position.

Lookup is read-only. Each fresh observation is `provisional`, even when the stored financial fields already reflect settlement. For a fresh delivery, `delivered_at` uses the stored observation time if available, otherwise the lookup time. If any match lacks `submitted_at`, the whole lookup returns 409. If fresh results are unavailable, it returns 503 without partial results. Use the stored GET for verification and billing.

## 4. Verify a two-way integration with two phones

Ask for a service number that supports replies and a key with `inbound:read` and `reports:read` in addition to the three scopes above. Your backend uses the opaque `sender_id`; the person replying uses the dialable service number. The sender list returns the ID and label. Ask your Jazebeh contact for the service number if you do not know it.

The following batch sends **two additional live SMS messages**. Use two phones you control. A batch contains 1–1,000 messages (possibly fewer by deployment), one idempotency key and distinct client IDs. One invalid item, unavailable sender, duplicate ID or insufficient balance rejects the entire batch.

```bash
FROM=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
REF=$(uuidgen)
BATCH_KEY=$(uuidgen)
read -rp 'First phone: ' FIRST
read -rp 'Second phone: ' SECOND
BATCH=$(jq -n --arg ref "$REF" --arg s "$SENDER" --arg a "$FIRST" --arg b "$SECOND" \
  '{messages:[{recipient:$a,body:"Reply A1",client_message_id:($ref+"-1")},
              {recipient:$b,body:"Reply B2",client_message_id:($ref+"-2")}]
    | map(. + {sender_id:$s,client_reference:$ref,message_type:"informational"})}')
send_batch() {
  curl -sS "$BASE/messages/batch" -H "X-API-Key: $API_KEY" \
    -H "Idempotency-Key: $BATCH_KEY" -H 'Content-Type: application/json' \
    --data-binary "$BATCH"
}
BATCH_RESPONSE=$(send_batch)
jq . <<< "$BATCH_RESPONSE"
```

On 202, check `accepted_count` is 2. Save each `messages[]` entry’s `client_message_id`, `message_id`, `status` and `status_url`. Track each UUID separately using section 3. After submission, look up both client IDs together. If the acceptance response is lost, rerun only `send_batch` with the original variables.

Reply with A1 or B2 from the SIM that received that code. Inbound messages have no outbound UUID. Match the sender ID, originating phone, code and receipt window.

After replying, run the following for each phone. Set `PHONE=$FIRST` for A1 and `PHONE=$SECOND` for B2. Refresh `TO` on each new poll so a late reply can enter the window.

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

## 5. Endpoint reference

Paths are relative to `/v1`. Successful sends return 202. All other successful requests return 200.

| Method and path | Required scope | Result |
|---|---|---|
| POST `/messages` | `messages:send` | `message` |
| POST `/messages/batch` | `messages:send` | `accepted_count`, `messages[]` |
| GET `/messages/{message_id}` | `messages:read` | Stored detail |
| POST `/messages/lookup` | `messages:read` | Fresh `items[]` |
| GET `/senders` | `senders:read` | `items[]` (`active`, `disabled`) |
| GET `/account/balance` | `account:read` | Wallet snapshot |
| GET `/account/ledger` | `account:read` | Wallet entries |
| GET `/reports/messages` | `reports:read` | Stored message rows |
| GET `/reports/summary` | `reports:read` | `granularity`, `currency`, `buckets[]` |
| GET `/inbound-messages` | `inbound:read` | Received SMS |

### Filters and pagination

Use RFC3339 timestamps. The gateway compares them in UTC, including `from` and excluding `to`. When both are present, `from` must precede `to`. Omit unused parameters. Unknown, empty or repeated report filters are invalid.

- Both outbound reports require `from` and `to` on acceptance time (`created_at`). Optional exact filters are `sender_id`, `provider_id`, `message_type`, `status` and `client_reference`. Results reflect current stored states.
- Only `/reports/messages` accepts `include_body=true`. The default is `false`. Protect returned message text.
- Summary requires `granularity`. UTC buckets start at midnight for `day`, Monday for `week` and the first of the month for `month`. Empty periods are omitted. `total` always returns one bucket with `period_start` equal to `from`. Summary has no pagination.
- Inbound accepts optional `from` and `to` on `received_at`, plus `sender_id` and `from_number`. Messages received during your assignment remain accessible after a transfer.
- Message reports, inbound and ledger return `items` newest first. Use `limit` (1–1,000, default 100). Pass `next_cursor` unchanged as `cursor` with the same account, route and filters until it is `null`. Ledger accepts only these two parameters.

## 6. Prepaid billing and reconciliation

Each accepted message costs one unit of the configured price in integer TOMAN. One batch creates one debit. A verified failure, blacklisting, definitive rejection or proven non-transmission refunds the original price once per eligible message. At 300 TOMAN per message, 100 accepted messages and ten refunds leave a net cost of 27,000 TOMAN, even if the price later changes.

Read `financial_state` in message detail and reports. A debit starts as `charged`. A refund changes it to `refunded`. An unresolved submission normally enters `review` after 24 hours and retains the charge. Historical `unbilled` messages have no charge allocation. Verification times are configurable. Fresh lookup cannot finalize a message or trigger a refund.

```bash
curl -fsS "$BASE/account/balance" -H "X-API-Key: $API_KEY" | jq .
curl -fsS "$BASE/account/ledger?limit=100" -H "X-API-Key: $API_KEY" | jq .
curl -fsS "$BASE/messages/$MESSAGE_ID" -H "X-API-Key: $API_KEY" |
  jq '{status, verification_state, status_finalized_at, financial_state, charge_entry_id, charged_amount_toman, refunded_amount_toman}'
```

Balance takes no parameters. At `as_of`, `available_amount_toman` equals `total_amount_toman` and `reserved_amount_toman` is zero. Ledger `amount_toman` is signed. Compare `balance_before_toman` and `balance_after_toman` at posting time (`created_at`).

Match `charge_entry_id` to the `message_charge` ledger row’s `entry_id`. Its `reference` is the internal send-request UUID. Each `refund` links to that debit via `original_entry_id` and uses the message UUID as `reference`. Use the ledger for `top_up` and `adjustment` entries too.

### Reading a summary bucket

- `delivered`, `failed`, `blacklisted`, `rejected` (`provider_rejected`) and `pending` (all remaining states) sum to `total_messages`, including provisional outcomes.
- `provider_submitted` counts rows with `submitted_at`, including uncertain attempts. `provider_accepted` counts rows with `provider_accepted_at`.
- `finalized` counts rows with `status_finalized_at`. `outstanding` counts unfinalized rows outside manual review. `manual_review` counts verification flags and can overlap status counts and previously finalized rows.
- `delivery_percentage` is the delivered share of finalized messages with a submission timestamp. `failure_percentage` is 100 minus that share in percent. Both are `null` when none qualify.
- `net_amount_toman` equals `charged_amount_toman` minus `refunded_amount_toman`. Later refunds update the original acceptance period. Use the ledger for actual posting dates.

## 7. Errors and recovery

Read `code` and `detail` from the `application/problem+json` response. Monitor `X-RateLimit-Limit` and `X-RateLimit-Remaining`. Limits apply by IP and key. For 429 and 503, respect `Retry-After` and increase the delay between retries.

| HTTP and code | Action |
|---|---|
| 400 | Check JSON, headers, lookup IDs, filters and cursor. |
| 401 `UNAUTHORIZED` | Check the API key. |
| 402 `INSUFFICIENT_BALANCE` | Nothing was accepted. Fund the wallet and retry with the same key. |
| 403 `FORBIDDEN`, `CUSTOMER_DISABLED`, `SENDER_NOT_ASSIGNED` | Verify scope, account and line assignment. |
| 404 `NOT_FOUND` | Check the message UUID and account. |
| 409 `IDEMPOTENCY_CONFLICT` | Recover the original operation and payload. |
| 409 `DUPLICATE_CLIENT_MESSAGE_ID` | Locate the existing message before sending again. |
| 409 `PRICING_NOT_CONFIGURED` | Ask support to set the price. |
| 409 `MESSAGE_NOT_SUBMITTED` | Read stored detail before retrying lookup. |
| 413 `PAYLOAD_TOO_LARGE` | Reduce request size. |
| 422 `INVALID_MESSAGE`, `AMOUNT_OVERFLOW` | Check each item, quantity and price. |
| 429 `RATE_LIMITED` | Reduce request frequency. |
| 503 `SENDING_UNAVAILABLE` | No charge. Confirm activation with support, then retry unchanged. |
| 503 `STATUS_DISABLED`, `STATUS_UNAVAILABLE`, `STATUS_RATE_LIMITED` | Use stored GET. Ask support about disabled checks or archive access. |
| 503 `ADMISSION_CLOSED`, `OVERLOADED`, `REPORT_BUSY` | Wait and retry the same operation. |
| 503 `ACCEPTANCE_UNCERTAIN`, `DATABASE_BUSY`, `DATABASE_UNAVAILABLE` | As with timeouts or 500, a debit may exist. Retry the original send with the same key, IDs and payload. |

For support, provide the response `X-Request-Id`, client message ID, gateway UUID if available and UTC time. Never share your API key.

## Version history

Guide versions follow the OpenAPI `info.version`. The URL prefix stays `/v1`.

- **1.1.0** · `2026-12-30` — Prepaid acceptance, wallet and ledger, settlement and report metrics, batch ceiling raised from 200 to 1,000.
- **1.0.0** — Initial send, tracking, reporting and inbound guide. Account operations were unavailable.
