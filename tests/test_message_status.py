import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

from scripts.check_message_status import TERMINAL_STATUSES, fetch_status, poll_status


class PollStatusTests(unittest.TestCase):
    def test_polls_again_until_message_is_delivered(self):
        responses = iter([
            {"status": "provider_accepted", "verification_state": "provisional"},
            {"status": "delivered", "verification_state": "verified"},
        ])
        calls = []
        sleeps = []

        def fetch(message_id):
            calls.append(message_id)
            return next(responses)

        result = poll_status(
            fetch,
            "message-uuid",
            interval=10,
            timeout=60,
            sleep=sleeps.append,
            monotonic=iter([0, 0, 10]).__next__,
        )

        self.assertEqual(result["status"], "delivered")
        self.assertEqual(calls, ["message-uuid", "message-uuid"])
        self.assertEqual(sleeps, [10])

    def test_stops_polling_on_provider_rejection(self):
        calls = []

        def fetch(message_id):
            calls.append(message_id)
            return {"status": "provider_rejected", "verification_state": "verified"}

        result = poll_status(
            fetch,
            "message-uuid",
            interval=10,
            timeout=60,
            sleep=lambda _: self.fail("terminal status must not sleep"),
            monotonic=lambda: 0,
        )

        self.assertEqual(result["status"], "provider_rejected")
        self.assertEqual(calls, ["message-uuid"])
        self.assertIn("provider_rejected", TERMINAL_STATUSES)

    def test_times_out_while_message_is_still_pending(self):
        sleeps = []
        times = iter([0, 0, 5])

        with self.assertRaisesRegex(TimeoutError, "last status was delivery_pending"):
            poll_status(
                lambda _: {
                    "status": "delivery_pending",
                    "verification_state": "provisional",
                },
                "message-uuid",
                interval=10,
                timeout=5,
                report=lambda _: None,
                sleep=sleeps.append,
                monotonic=times.__next__,
            )

        self.assertEqual(sleeps, [5])

    def test_fetches_tenant_message_status_with_api_key_header(self):
        requests = []

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                requests.append((self.path, self.headers.get("X-API-Key")))
                body = json.dumps({
                    "message_id": "message-uuid",
                    "status": "delivered",
                    "verification_state": "verified",
                }).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            result = fetch_status(
                f"http://127.0.0.1:{server.server_port}",
                "message-uuid",
                "secret-api-key",
            )
        finally:
            server.shutdown()
            thread.join()
            server.server_close()

        self.assertEqual(result["status"], "delivered")
        self.assertEqual(
            requests,
            [("/v1/messages/message-uuid", "secret-api-key")],
        )


if __name__ == "__main__":
    unittest.main()
