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
from datetime import datetime, timezone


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
        return status, json.loads(body)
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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", default="http://127.0.0.1:8080", help="Gateway origin; non-loopback origins require HTTPS")
    parser.add_argument("--send", action="store_true", help="Send exactly two test messages after an interactive confirmation")
    parser.add_argument("--poll-seconds", type=int, default=120)
    args = parser.parse_args()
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
    if not args.send:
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
    if input("This will submit TWO billable SMS messages. Type SEND TWO to continue: ").strip() != "SEND TWO":
        fail("Canary cancelled; no messages submitted")
    run_id = "canary-" + uuid.uuid4().hex
    path = os.path.abspath(run_id + ".json")
    entries = []
    for i, phone in enumerate(phones, 1):
        entries.append({"idempotency_key": run_id + "-" + str(i), "payload": {"client_message_id": run_id + "-" + str(i), "sender_id": sender, "recipient": phone, "body": f"Jazebeh production canary {i}/2", "message_type": "informational", "delivery_options": {"retry_count": 0, "validity_period_seconds": 3600}}, "state": "not_started"})
    record = {"created_at": datetime.now(timezone.utc).isoformat(), "base": base, "messages": entries}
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
            if state == "delivered":
                pending.remove(mid)
            elif state in ("failed", "blacklisted", "provider_rejected", "manual_review"):
                fail(f"Message {mid} requires investigation: {state}")
        if pending and time.monotonic() < deadline:
            time.sleep(min(5, max(0, deadline - time.monotonic())))
    if pending:
        fail("Delivery remains unconfirmed for: " + ", ".join(sorted(pending)))
    print("Provider reports both messages delivered. Confirm receipt on both phones.")


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, urllib.error.URLError, KeyError, ValueError, EOFError) as error:
        print("CANARY INCOMPLETE:", error, file=sys.stderr)
        print("If a request was started, inspect the private canary record and reconcile its idempotency key before attempting another send.", file=sys.stderr)
        sys.exit(1)
