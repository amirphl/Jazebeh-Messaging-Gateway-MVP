# Set up and verify inbound SMS for a customer

Use this runbook on the production gateway host in Bash. If the gateway already imports inbound SMS, adding another customer only requires a sender assignment and a scoped customer key. Polling is configured once for the gateway.

```bash
cd /srv/Jazebeh-Messaging-Gateway-MVP
dc=(docker compose --project-name jazebeh-messaging-gateway-mvp -f compose.yaml -f deploy/production.yaml)
admin() { "${dc[@]}" exec -T app /app/jazebeh admin "$@"; }
```

Inbound polling uses the environment account. An outbound provider assignment does not start another inbox poller. For an outbound or two-way test, also complete [provider assignment, pricing and funding](prepaid-operations.md) and verify that the environment account can see replies to this line.

## 1. Create the customer and assign the receiving line

Confirm with Candoo that the service number receives SMS and with the operator that this customer owns it. Check existing records before creating new ones.

```bash
admin customer-list
admin sender-list
```

For a **new customer and new line**, run:

```bash
read -rp 'Customer name: ' NAME
read -rp 'Approved service number (98...): ' NUMBER
CUSTOMER=$(admin customer-create --name "$NAME")
SENDER=$(admin sender-create --number "$NUMBER" --label "$NAME")
printf 'Customer UUID: %s\nSender ID: %s\n' "$CUSTOMER" "$SENDER"
```

For an existing customer or line, set the corresponding variable to its existing UUID or `snd_...` ID and skip its create command. Then enable inbound receipt:

```bash
admin sender-assign --customer "$CUSTOMER" --sender "$SENDER"
admin sender-assignments --customer "$CUSTOMER"
```

The current row has `valid_until` shown as `<nil>`. Its columns are `sender_id`, `enabled` (outbound), `inbound_enabled`, `valid_from`, and `valid_until`. A new assignment enables both directions. Repeating the assignment for the current owner preserves its start time. The old `--inbound` flag is optional. Assignments use database time, and the CLI no longer accepts `--inbound-since`.

### Transfer or release a line

If `sender-assign` returns `SENDER_ALREADY_ASSIGNED`, verify the current owner. For an immediate handoff, enter the new customer's UUID and transfer both directions in one transaction:

```bash
read -rp 'New customer UUID: ' NEW_CUSTOMER
admin sender-reassign --sender "$SENDER" --from-customer "$CUSTOMER" --customer "$NEW_CUSTOMER"
admin sender-assignments --customer "$NEW_CUSTOMER"
```

The previous owner can still read SMS received before the transfer, even if imported later. SMS received exactly at the transfer belongs to the new owner. To release the line without a successor, use `admin sender-unassign --sender "$SENDER" --customer "$CUSTOMER"`. Messages received during an unassigned gap stay quarantined. If a customer gets the line again, its history contains a separate row for each period.

**Upgrading existing data.** Migration 003 uses PostgreSQL's trusted `btree_gist` extension to enforce non-overlapping ownership periods. It preserves recorded inbound ownership starts. An existing outbound-only assignment with an unambiguous start gains inbound access from that time. If legacy records show releases or other owners, inbound coverage for that outbound-only assignment starts at upgrade. Previously inactive rows grant no historical access. Previously unmapped SMS are attributed only when their receipt time falls within a known period.

## 2. Verify or issue the customer API key

```bash
admin key-list --customer "$CUSTOMER"
```

The columns are key ID, prefix, scopes, active flag, expiry, and creation time. For a key formatted as `jz_<prefix>_<secret>`, match the prefix to the listed row. Use an active, unexpired key with `inbound:read`. For a new customer or a dedicated reader, issue a key:

```bash
admin key-issue --customer "$CUSTOMER" --scopes inbound:read
```

Store the printed `api_key` securely when issued. Use that value for `X-API-Key`. A separate inbound key can coexist with the customer's sending key.

## 3. Check gateway polling

Read the effective settings from the **running** app container:

```bash
"${dc[@]}" exec -T app printenv CANDOO_INBOUND_ENABLED CANDOO_INBOUND_REQUESTS_PER_SECOND INBOUND_START_AT
```

Expect `true`, a positive Candoo-approved request rate, and an RFC 3339 start timestamp. If these are already set and polling is working, continue to the handset test.

For first-time enablement, edit the existing production `.env.app`. Set `CANDOO_INBOUND_ENABLED=true`, set `CANDOO_INBOUND_REQUESTS_PER_SECOND` to the contracted rate, and set `INBOUND_START_AT` to the UTC start of the intended import. For receipt from now onward, run `date -u '+%Y-%m-%dT%H:%M:%SZ'` after assigning the line. Verify the provider credential and `CANDOO_TIMEZONE`. Existing syncs resume their persisted checkpoint.

If deploying the exclusive-owner migration, first run the [ownership conflict query](../README.md#2-create-customers-keys-and-approved-senders) and resolve any rows. For a code update, update the checkout and build or import the matching `jazebeh-gateway-mvp:local` image. The checked-in Compose file references that local tag. Apply configuration changes using the [production deployment procedure](../README.md#8-production-deployment):

```bash
bash scripts/deploy-production.sh --check
CONFIRM_PRODUCTION=DEPLOY_JAZEBEH CONFIRM_INBOUND=YES CONFIRM_LIVE_SEND=YES bash scripts/deploy-production.sh
```

Include `CONFIRM_LIVE_SEND=YES` when retaining an already enabled outbound service. Allow for the deployment interruption. Recheck the running settings above after deployment.

## 4. Prove a new SMS reaches this customer

Record the start time, then send a distinctive test text from a phone you control **to the service number**. Query the API using the **sender ID**. The default polling interval is 60 seconds. Allow for provider delivery and polling before checking.

```bash
FROM=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
read -rsp 'Customer API key: ' API_KEY; echo
read -rp 'Press Enter after sending the test SMS and allowing time for polling. '
BASE=https://api.jazebeh.ir/v1
TO=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
curl -sS -i --get "$BASE/inbound-messages" \
  -H "X-API-Key: $API_KEY" \
  --data-urlencode "sender_id=$SENDER" \
  --data-urlencode "from=$FROM" \
  --data-urlencode "to=$TO" \
  --data-urlencode 'limit=100'
```

Look for HTTP 200 and an item with the expected `sender_id`, handset `from_number`, test `message`, and `received_at`. Each item has its own `inbound_message_id`. Replies are associated with the receiving line and originating phone. The API does not identify a specific outbound message that prompted the reply.

The time window includes `from` and excludes `to`. When retrying for a fresh message, update `TO` to the current time. To narrow results, add `from_number` in the same format as returned by the API (for example, `98...`). To read the next page, keep the same filters and add `--data-urlencode "cursor=$NEXT_CURSOR"`, using the full `next_cursor` value from the previous page. A null cursor marks the last page.

**Observed on December 26, 2026.** The operator received HTTP 200 and retrieved two inbound messages for the same sender from different phones. The one-item response included a next cursor, and the two-item response ended with a null cursor.

## If verification fails

| Observation | What to check |
|---|---|
| Gateway returns 401 | Confirm the customer key value, its active flag and expiry, and the customer's active status. |
| Gateway returns 403 with `FORBIDDEN` and a missing-scope detail | Recheck the exact key prefix and `inbound:read` in step 2. To isolate the public proxy, repeat the same request on the host with `BASE=http://127.0.0.1:8080/v1`. |
| Worker encounters a provider authorization failure | Check the gateway's Candoo credential and the provider account's inbound permissions. Customer keys control access only to the gateway API. |
| HTTP 200 with an empty list | The key passed authorization. Check the customer, sender ID, inbound flag, ownership start, and time filters. Allow another poll and refresh the end time. |
| Health is OK but fresh messages never appear | Health checks the gateway and database. Inspect polling progress below, then check whether Candoo received the test SMS for that service number. |

Read the sync checkpoint twice, at least one configured polling interval apart, and inspect recent worker warnings:

```bash
"${dc[@]}" exec -T db sh -c 'psql -X -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "SELECT now(), window_start, window_end, page FROM inbound_sync_state WHERE id=1"'
"${dc[@]}" logs --since=15m app | grep -F 'inbound synchronization failed'
```

As polling progresses, the page advances within a window or `window_start` advances when the window completes. A completed window clears `window_end` and resets the page to zero. An old checkpoint alone cannot establish that the current worker is running. Seeing the fresh handset test in the customer response confirms the full path.
