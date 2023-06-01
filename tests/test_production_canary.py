import importlib.util
import io
import json
import os
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit


SCRIPT = Path(__file__).resolve().parents[1] / "scripts" / "production-canary.py"
spec = importlib.util.spec_from_file_location("production_canary", SCRIPT)
canary = importlib.util.module_from_spec(spec)
spec.loader.exec_module(canary)


class CanaryTests(unittest.TestCase):
    def test_round_trip(self):
        accepted = {}
        attempts = []
        phones = ["989123456781", "989123456782"]
        reply_pages = []

        def gateway(base, method, path, key=None, payload=None, idem=None):
            url = urlsplit(path)
            filters = parse_qs(url.query)
            if path == "/health":
                return 200, dict(status="ok", sending_enabled=True, admission_open=True)
            if path == "/v1/senders":
                return 200, {"items": [{"sender_id": "line", "status": "active"}]}
            if path == "/v1/messages":
                attempts.append(idem)
                if idem in accepted:
                    self.assertEqual(payload, accepted[idem])
                accepted[idem] = payload.copy()
                return 202, {"message": {"message_id": idem}}
            rows = [{"message_id": mid, "status": "delivered"} for mid in accepted]
            if path == "/v1/messages/lookup":
                self.assertEqual(set(payload["client_message_ids"]), set(accepted))
                return 200, {"items": rows}
            if path.startswith("/v1/messages/"):
                return 200, dict(status="provider_accepted", verification_state="provisional")
            if url.path.startswith("/v1/reports/"):
                for entry in accepted.values():
                    self.assertEqual(filters["client_reference"], [entry["client_reference"]])
                if url.path.endswith("summary"):
                    return 200, {"buckets": [{"total_messages": len(rows), "delivered": 0, "pending": len(rows), "charged_amount_toman": 300 * len(rows)}]}
                return 200, {"items": [dict(row, status="provider_accepted", financial_state="charged", charged_amount_toman=300) for row in rows], "next_cursor": None}
            self.assertEqual(url.path, "/v1/inbound-messages")
            if not accepted:
                return 200, {"items": [], "next_cursor": None}
            phone = filters["from_number"][0]
            reply_pages.append((phone, filters["to"], filters.get("cursor")))
            if "cursor" not in filters:
                return 200, {"items": [], "next_cursor": "next"}
            msg = next(entry for entry in accepted.values() if entry["recipient"] == phone)
            token = msg["body"].split()[-1]
            return 200, {"items": [dict(inbound_message_id="reply-" + phone, sender_id="line",
                                        from_number=phone, message=token)], "next_cursor": None}

        with tempfile.TemporaryDirectory() as work:
            previous = os.getcwd()
            try:
                os.chdir(work)
                with patch.object(canary, "call", gateway), patch("getpass.getpass", return_value="secret"), \
                     patch("sys.argv", ["canary", "--end-to-end"]), \
                     patch("builtins.input", side_effect=["line", *phones, "SEND TWO"]), redirect_stdout(io.StringIO()) as out:
                    canary.main()
                self.assertIn("END-TO-END PASS", out.getvalue())
                record_path, = Path(work).glob("canary-*.json")
                self.assertEqual(record_path.stat().st_mode & 0o777, 0o600)
                self.assertNotIn("secret", record_path.read_text())
                entries = json.loads(record_path.read_text())["messages"]
                self.assertEqual([e["inbound_message_id"] for e in entries], ["reply-" + p for p in phones])
                self.assertNotEqual(entries[0]["reply_code"], entries[1]["reply_code"])
                self.assertEqual(attempts, [e["idempotency_key"] for e in entries for _ in range(2)])
                for i in (0, 2):
                    self.assertEqual(reply_pages[i][:2], reply_pages[i+1][:2])
            finally:
                os.chdir(previous)

    def test_missing_or_unrelated_reply_times_out(self):
        record = {"window_start": "start", "messages": [
            {"message_id": "out", "reply_code": "token", "payload": {"sender_id": "line", "recipient": "+989123456781"}}
        ]}
        row = dict(sender_id="line", from_number="989123456781", message="token", inbound_message_id="in")
        for rows in ([], [dict(row, message="older")], [dict(row, sender_id="foreign")], [dict(row, from_number="other")]):
            with self.subTest(rows=rows), patch.object(canary, "page_items", return_value=rows), \
                 patch.object(canary.time, "monotonic", side_effect=[0, 2]):
                with self.assertRaisesRegex(RuntimeError, "Timed out.*out"):
                    canary.verify_replies("base", "key", None, record, 1)
