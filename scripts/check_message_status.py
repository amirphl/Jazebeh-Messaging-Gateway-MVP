#!/usr/bin/env python3
"""Poll one Jazebeh message until it reaches a terminal status or times out."""

import argparse
import getpass
import json
import math
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid


TERMINAL_STATUSES = {
    "delivered",
    "failed",
    "blacklisted",
    "provider_rejected",
    "manual_review",
}


def validate_base(base):
    parsed = urllib.parse.urlsplit(base)
    try:
        parsed.port
    except ValueError as error:
        raise ValueError("--base must have a valid port") from error
    if (
        parsed.scheme not in ("http", "https")
        or not parsed.hostname
        or parsed.username
        or parsed.password
        or parsed.path not in ("", "/")
        or parsed.query
        or parsed.fragment
    ):
        raise ValueError("--base must be a bare HTTP(S) origin")
    if parsed.scheme != "https" and parsed.hostname not in (
        "127.0.0.1",
        "::1",
        "localhost",
    ):
        raise ValueError("Non-loopback origins require HTTPS")
    return base.rstrip("/")


def fetch_status(base, message_id, key):
    url = f"{base}/v1/messages/{urllib.parse.quote(message_id, safe='')}"
    request = urllib.request.Request(
        url,
        headers={"Accept": "application/json", "X-API-Key": key},
        method="GET",
    )

    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *args, **kwargs):
            return None

    opener = urllib.request.build_opener(
        urllib.request.ProxyHandler({}),
        NoRedirect(),
    )
    try:
        with opener.open(request, timeout=15) as response:
            body = response.read(1024 * 1024 + 1)
            status_code = response.status
    except urllib.error.HTTPError as error:
        body = error.read(1024 * 1024 + 1)
        try:
            detail = json.loads(body).get("detail", "")
        except (ValueError, UnicodeDecodeError, AttributeError):
            detail = ""
        message = f"Gateway returned HTTP {error.code}"
        if detail:
            message += f": {detail}"
        raise RuntimeError(message) from error
    except urllib.error.URLError as error:
        raise RuntimeError(f"Gateway request failed: {error.reason}") from error

    if len(body) > 1024 * 1024:
        raise RuntimeError("Gateway response exceeds 1 MiB")
    try:
        detail = json.loads(body)
    except (ValueError, UnicodeDecodeError) as error:
        raise RuntimeError(f"Gateway returned invalid JSON (HTTP {status_code})") from error
    if not isinstance(detail, dict) or not isinstance(detail.get("status"), str):
        raise RuntimeError("Gateway response is missing message status")
    if not isinstance(detail.get("verification_state"), str):
        raise RuntimeError("Gateway response is missing verification state")
    return detail


def poll_status(
    fetch,
    message_id,
    interval,
    timeout,
    report=print,
    sleep=time.sleep,
    monotonic=time.monotonic,
):
    deadline = monotonic() + timeout
    last_status = None
    while True:
        if last_status is not None and monotonic() >= deadline:
            raise TimeoutError(
                f"Timed out waiting for {message_id}; last status was {last_status}"
            )
        detail = fetch(message_id)
        status = detail["status"]
        last_status = status
        report(f"{message_id}: {status} ({detail['verification_state']})")
        if status in TERMINAL_STATUSES:
            return detail

        remaining = deadline - monotonic()
        if remaining <= 0:
            raise TimeoutError(
                f"Timed out waiting for {message_id}; last status was {status}"
            )
        sleep(min(interval, remaining))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("message_id", help="Jazebeh message UUID")
    parser.add_argument(
        "--base",
        default="http://127.0.0.1:8080",
        help="Gateway origin; non-loopback origins require HTTPS",
    )
    parser.add_argument("--interval-seconds", type=float, default=10)
    parser.add_argument("--timeout-seconds", type=float, default=600)
    args = parser.parse_args(argv)

    try:
        base = validate_base(args.base)
        message_id = str(uuid.UUID(args.message_id))
    except ValueError as error:
        parser.error(str(error))
    if (
        not math.isfinite(args.interval_seconds)
        or not math.isfinite(args.timeout_seconds)
        or args.interval_seconds <= 0
        or args.timeout_seconds <= 0
    ):
        parser.error("interval and timeout must be finite values greater than zero")

    try:
        key = getpass.getpass("Customer API key (hidden): ").strip()
    except EOFError:
        print("API key input was closed", file=sys.stderr)
        return 2
    if not key:
        print("API key must not be empty", file=sys.stderr)
        return 2

    try:
        detail = poll_status(
            lambda mid: fetch_status(base, mid, key),
            message_id,
            args.interval_seconds,
            args.timeout_seconds,
        )
    except (RuntimeError, TimeoutError, EOFError) as error:
        print(f"Status check incomplete: {error}", file=sys.stderr)
        return 1

    if detail["status"] == "delivered":
        print("Message delivery confirmed.")
        return 0
    print(f"Message reached terminal status: {detail['status']}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
