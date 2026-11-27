import base64
import hashlib
import hmac
import json
import pathlib
import time
import unittest

from .verify import verify_fiatless_signature as verify

# Signed by the backend's real signer; a Go test keeps it current.
VECTOR = json.loads(
    (pathlib.Path(__file__).resolve().parents[4] / "backend/api/webhook-signature-vector.json")
    .read_text()
)
SECRET, HEADERS, NOW = VECTOR["secret"], VECTOR["headers"], VECTOR["now"]
BODY = VECTOR["body"].encode()
T = int(HEADERS["webhook-timestamp"])
KEY = base64.b64decode(SECRET.removeprefix("whsec_"))


def sign(msg_id, timestamp):
    mac = hmac.new(KEY, f"{msg_id}.{timestamp}.".encode() + BODY, hashlib.sha256).digest()
    return "v1," + base64.b64encode(mac).decode()


def edited(**changes):
    headers = dict(HEADERS)
    for name, value in changes.items():
        name = name.replace("_", "-")
        if value is None:
            del headers[name]
        else:
            headers[name] = value
    return headers


class VerifyTest(unittest.TestCase):
    def fails(self, message, *args):
        with self.assertRaisesRegex(ValueError, f"^{message}$"):
            verify(*args)

    def test_accepts_the_vector_and_returns_its_event(self):
        self.assertEqual(verify(SECRET, HEADERS, BODY, NOW)["id"], json.loads(BODY)["id"])

    def test_rejects_a_changed_body_before_looking_at_its_time(self):
        self.fails("signature mismatch", SECRET, HEADERS, BODY + b" ", NOW)
        self.fails("signature mismatch", SECRET, HEADERS, BODY + b" ", T + 301)

    def test_rejects_a_stale_time_and_both_edges_of_the_window_pass(self):
        self.fails("signature expired", SECRET, HEADERS, BODY, T + 301)
        self.fails("signature expired", SECRET, HEADERS, BODY, T - 301)
        self.assertTrue(verify(SECRET, HEADERS, BODY, T + 300))
        self.assertTrue(verify(SECRET, HEADERS, BODY, T - 300))

    def test_rejects_a_moved_timestamp_or_another_id(self):
        self.fails("signature mismatch", SECRET, edited(webhook_timestamp=str(T + 1)), BODY, NOW)
        self.fails("signature mismatch", SECRET, edited(webhook_id="00000000-0000-4000-8000-000000000000"), BODY, NOW)

    def test_accepts_a_list_where_one_v1_entry_matches_and_no_other_version(self):
        signature = HEADERS["webhook-signature"]
        listed = edited(webhook_signature="v1,c2lnbmVkIHdpdGggdGhlIG9sZCBzZWNyZXQ= " + signature)
        self.assertTrue(verify(SECRET, listed, BODY, NOW))
        self.fails("signature mismatch", SECRET, edited(webhook_signature="v2," + signature[3:]), BODY, NOW)

    def test_rejects_the_whole_secret_string_as_the_key(self):
        old = hmac.new(SECRET.encode(), f"{T}.300.".encode() + BODY, hashlib.sha256).hexdigest()
        self.fails("signature mismatch", SECRET, edited(webhook_signature="v1," + old), BODY, NOW)

    def test_reads_the_clock_in_seconds_when_now_is_omitted(self):
        fresh = str(int(time.time()))
        fresh_headers = edited(webhook_timestamp=fresh, webhook_signature=sign(HEADERS["webhook-id"], fresh))
        self.assertTrue(verify(SECRET, fresh_headers, BODY))
        self.fails("signature expired", SECRET, HEADERS, BODY)

    def test_rejects_a_request_missing_a_header(self):
        for name in ("webhook_id", "webhook_timestamp", "webhook_signature"):
            self.fails("malformed signature", SECRET, edited(**{name: None}), BODY, NOW)
