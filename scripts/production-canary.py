#!/usr/bin/env python3
"""Small production canary. Never generates synthetic load or provisions customers."""
import argparse
import getpass
import json
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from datetime import datetime, timedelta, timezone


def fail(message):
    raise RuntimeError(message)


def call(base, method, path, key=None, payload=None, idem=None):
    headers = {"Accept": "application/json"}
    if key:
        headers["X-API-Key"] = key
    if idem:
        headers["Idempotency-Key"] = idem
    data = None
    if payload is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(payload, ensure_ascii=False).encode()
    req = urllib.request.Request(base + path, data=data, headers=headers, method=method)
    # Do not let redirects disclose credentials, and bypass host proxy variables.
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *args, **kwargs):
            return None
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        with opener.open(req, timeout=15) as response:
            status, body = response.status, response.read(1024 * 1024 + 1)
    except urllib.error.HTTPError as error:
        status, body = error.code, error.read(1024 * 1024 + 1)
    if len(body) > 1024 * 1024:
        fail("Response exceeds 1 MiB")
    try:
        result = json.loads(body)
        if not isinstance(result, dict):
            fail(f"Expected a JSON object (HTTP {status})")
        return status, result
    except (ValueError, UnicodeDecodeError):
        fail(f"Invalid JSON response (HTTP {status})")


def expect(status, expected, description):
    if status != expected:
        fail(f"{description}: expected HTTP {expected}, got {status}")


def write_record(path, record):
    # Update in place and flush each transition before issuing another request.
    with open(path, "r+", encoding="utf-8") as f:
        f.seek(0)
        json.dump(record, f, ensure_ascii=False, indent=2)
        f.truncate()
        f.flush()
        os.fsync(f.fileno())


def utc_now():
    return datetime.now(timezone.utc).isoformat()


def query(base, key, route, filters):
    status, result = call(base, "GET", "/v1/" + route + "?" + urllib.parse.urlencode(filters), key)
    if status != 200:
        fail(f"{route}: HTTP {status}, code={result.get('code')}, request_id={result.get('request_id')}")
    return result


def page_items(base, key, route, filters):
    filters = dict(filters)
    seen = set()
    while True:
        page = query(base, key, route, filters)
        yield from page["items"]
        cursor = page["next_cursor"]
        if cursor is None:
            return
        if not cursor or cursor in seen:
            fail(f"{route}: invalid pagination cursor")
        seen.add(cursor)
        filters["cursor"] = cursor


def verify_reports(base, key, entries, filters):
    expected = {entry["message_id"] for entry in entries}
    lookup = {"client_message_ids": [entry["payload"]["client_message_id"] for entry in entries]}
    status, result = call(base, "POST", "/v1/messages/lookup", key, lookup)
    expect(status, 200, "Fresh provider lookup")
    if len(result["items"]) != 2 or {row["message_id"] for row in result["items"]
                                      if row["status"] == "delivered"} != expected:
        fail("Fresh lookup did not confirm both deliveries")
    rows = list(page_items(base, key, "reports/messages", filters))
    if len(rows) != 2 or {row["message_id"] for row in rows
                          if row["status"] in ("provider_accepted", "delivery_pending", "delivered")
                          and row["financial_state"] == "charged"} != expected:
        fail("Message report did not contain both charged messages")
    summary = query(base, key, "reports/summary", dict(filters, granularity="total"))
    buckets = summary["buckets"]
    if len(buckets) != 1 or buckets[0]["total_messages"] != 2 or buckets[0]["delivered"] + buckets[0]["pending"] != 2 or buckets[0]["charged_amount_toman"] != sum(row["charged_amount_toman"] for row in rows):
        fail("Summary counts or charges disagree with the message report")
    print("Fresh lookup confirmed delivery. Both charged messages appear in reports.", flush=True)


def verify_replies(base, key, path, record, timeout):
    deadline = time.monotonic() + timeout
    pending = list(record["messages"])
    while pending:
        for entry in pending.copy():
            payload = entry["payload"]
            phone = payload["recipient"].lstrip("+")
            filters = {"from": record["window_start"], "to": utc_now(), "sender_id": payload["sender_id"],
                       "from_number": phone}
            for row in page_items(base, key, "inbound-messages", filters):
                if (row["sender_id"] == payload["sender_id"] and row["from_number"] == phone
                        and row["message"].strip() == entry["reply_code"] and row["inbound_message_id"]):
                    entry["inbound_message_id"] = row["inbound_message_id"]
                    write_record(path, record)
                    print("Matched handset reply for", entry["message_id"], flush=True)
                    pending.remove(entry)
                    break
        if pending:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                fail("Timed out waiting for handset replies to " + ", ".join(e["message_id"] for e in pending))
            time.sleep(min(10, remaining))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", default="http://127.0.0.1:8080", help="Gateway origin; non-loopback origins require HTTPS")
    parser.add_argument("--send", action="store_true", help="Send exactly two test messages after an interactive confirmation")
    parser.add_argument("--poll-seconds", type=int, default=120)
    parser.add_argument("--end-to-end", action="store_true",
                        help="Send to both phones and verify fresh status, reports and a reply from each")
    parser.add_argument("--reply-seconds", type=int, default=600,
                        help="Seconds to wait for handset replies after delivery checks (default 600)")
    args = parser.parse_args()
    if not 1 <= args.reply_seconds <= 3600:
        fail("--reply-seconds must be between 1 and 3600")
    u = urllib.parse.urlsplit(args.base)
    if u.scheme not in ("http", "https") or not u.hostname or u.username or u.password or u.path not in ("", "/") or u.query or u.fragment:
        fail("--base must be a bare HTTP(S) origin")
    if u.scheme != "https" and u.hostname not in ("127.0.0.1", "::1", "localhost"):
        fail("Non-loopback origins require HTTPS")
    if not 1 <= args.poll_seconds <= 600:
        fail("--poll-seconds must be between 1 and 600")
    base = args.base.rstrip("/")
    status, health = call(base, "GET", "/health")
    expect(status, 200, "Health")
    if health.get("status") != "ok":
        fail("Gateway health is not OK")
    print("Health OK; admission_open=%s sending_enabled=%s" % (health.get("admission_open"), health.get("sending_enabled")))
    if not (args.send or args.end_to_end):
        print("Read-only check complete. Use --send for a two-message canary.")
        return
    if health.get("admission_open") is not True or health.get("sending_enabled") is not True:
        fail("Admission and provider sending must both be enabled before running --send")
    key = getpass.getpass("Test customer's API key (hidden): ").strip()
    sender = input("Assigned sender ID: ").strip()
    phones = [input(f"Controlled phone {i} (989XXXXXXXXX): ").strip() for i in (1, 2)]
    if not key or not 1 <= len(sender) <= 64 or any(not re.fullmatch(r"\+?989[0-9]{9}", p) for p in phones) or phones[0].lstrip("+") == phones[1].lstrip("+"):
        fail("Provide a key, a sender ID, and two distinct valid Iranian mobile numbers")
    status, senders = call(base, "GET", "/v1/senders", key)
    expect(status, 200, "List senders (key needs senders:read)")
    if not any(s.get("sender_id") == sender and s.get("status") == "active" for s in senders.get("items", [])):
        fail("Sender is not active and assigned to this customer")
    run_id = "canary-" + uuid.uuid4().hex
    # Allow for whole-second provider timestamps and small host clock differences.
    started = utc_now()
    window_start = (datetime.now(timezone.utc) - timedelta(minutes=2)).isoformat()
    report_filters = {"sender_id": sender, "client_reference": run_id, "from": window_start}
    if args.end_to_end:
        window = dict(report_filters, to=utc_now())
        query(base, key, "reports/messages", window)
        query(base, key, "reports/summary", dict(window, granularity="total"))
        query(base, key, "inbound-messages", {"sender_id": sender, "from_number": phones[0].lstrip("+"), "limit": 1})
        print("On EACH handset, reply by SMS to the service line with only the code in its message.")
    if input("This will submit TWO billable SMS messages. Type SEND TWO to continue: ").strip() != "SEND TWO":
        fail("Canary cancelled; no messages submitted")
    path = os.path.abspath(run_id + ".json")
    entries = []
    for i, phone in enumerate(phones, 1):
        client_id = f"{run_id}-{i}"
        payload = {
            "client_message_id": client_id,
            "sender_id": sender,
            "recipient": phone,
            "body": f"Jazebeh production canary {i}/2",
            "message_type": "informational",
            "delivery_options": {"retry_count": 0, "validity_period_seconds": 3600},
        }
        entry = {"idempotency_key": client_id, "payload": payload, "state": "not_started"}
        if args.end_to_end:
            code = f"JZ-{uuid.uuid4().hex[:12]}-{i}"
            entry["reply_code"] = code
            payload.update(body=f"Jazebeh delivery test. Reply with: {code}", client_reference=run_id)
        entries.append(entry)
    record = {"created_at": started, "window_start": window_start, "base": base, "messages": entries}
    fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump(record, f, ensure_ascii=False, indent=2)
        f.flush()
        os.fsync(f.fileno())
    print("Private canary record:", path, flush=True)
    for entry in entries:
        entry["state"] = "request_started"
        write_record(path, record)
        status, result = call(base, "POST", "/v1/messages", key, entry["payload"], entry["idempotency_key"])
        expect(status, 202, "Message acceptance; outcome may be uncertain")
        entry["message_id"] = result["message"]["message_id"]
        if any(other.get("message_id") == entry["message_id"] for other in entries if other is not entry):
            fail("Gateway returned the same message ID for distinct requests")
        entry["state"] = "accepted"
        write_record(path, record)
        status, replay = call(base, "POST", "/v1/messages", key, entry["payload"], entry["idempotency_key"])
        expect(status, 202, "Idempotent replay")
        if replay.get("message", {}).get("message_id") != entry["message_id"]:
            fail("Idempotent replay returned a different message ID")
        print("Accepted and replay matched:", entry["message_id"], flush=True)
    deadline = time.monotonic() + args.poll_seconds
    pending = {entry["message_id"] for entry in entries}
    while pending and time.monotonic() < deadline:
        for mid in list(pending):
            status, detail = call(base, "GET", "/v1/messages/" + mid, key)
            expect(status, 200, "Read message (key needs messages:read)")
            state = detail.get("status")
            print(f"{mid}: {state} ({detail.get('verification_state')})", flush=True)
            if state in ("provider_accepted", "delivery_pending", "delivered"):
                next(e for e in entries if e["message_id"] == mid)["submitted"] = True
            if state == "delivered":
                pending.remove(mid)
            elif state in ("failed", "blacklisted", "provider_rejected", "manual_review"):
                fail(f"Message {mid} requires investigation: {state}")
        if pending and all(entry.get("submitted") for entry in entries):
            status, result = call(base, "POST", "/v1/messages/lookup", key,
                                  {"client_message_ids": [e["payload"]["client_message_id"] for e in entries]})
            if status != 503:
                expect(status, 200, "Fresh delivery check")
                for row in result["items"]:
                    if row["status"] == "delivered":
                        pending.discard(row["message_id"])
                    elif row["status"] in ("failed", "blacklisted", "provider_rejected"):
                        fail(f"Fresh lookup requires investigation for {row['message_id']}")
        if pending and time.monotonic() < deadline:
            time.sleep(min(5, max(0, deadline - time.monotonic())))
    if pending:
        fail("Delivery remains unconfirmed for: " + ", ".join(sorted(pending)))
    if args.end_to_end:
        verify_reports(base, key, entries, dict(report_filters, to=utc_now()))
        print("Waiting for both replies. Send the code shown on each handset to the assigned service number.", flush=True)
        verify_replies(base, key, path, record, args.reply_seconds)
        print("END-TO-END PASS: both deliveries, reports and both handset replies confirmed.")
        return
    print("Provider reports both messages delivered. Confirm receipt on both phones.")


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, urllib.error.URLError, KeyError, ValueError, EOFError) as error:
        print("CANARY INCOMPLETE:", error, file=sys.stderr)
        print("If a request was started, inspect the private canary record and reconcile its idempotency key before attempting another send.", file=sys.stderr)
        sys.exit(1)
