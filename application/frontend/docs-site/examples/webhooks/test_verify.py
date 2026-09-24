import hashlib
import hmac
import json
import pathlib
import re
import time
import unittest

from .verify import verify_fiatless_signature as verify

# Signed by the backend's real signer; a Go test keeps it current.
VECTOR = json.loads(
    (pathlib.Path(__file__).resolve().parents[4] / "backend/api/webhook-signature-vector.json")
    .read_text()
)
SECRET, HEADER, NOW = VECTOR["secret"], VECTOR["header"], VECTOR["now"]
BODY = VECTOR["body"].encode()
T = int(re.search(r"(?:^|,)t=(\d+)", HEADER).group(1))
W = int(re.search(r"(?:^|,)w=(\d+)", HEADER).group(1))


class VerifyTest(unittest.TestCase):
    def fails(self, message, *args):
        with self.assertRaisesRegex(ValueError, f"^{message}$"):
            verify(*args)

    def test_accepts_the_vector_and_returns_its_event(self):
        self.assertEqual(verify(SECRET, HEADER, BODY, NOW)["id"], json.loads(BODY)["id"])

    def test_rejects_a_changed_body_before_looking_at_its_time(self):
        self.fails("signature mismatch", SECRET, HEADER, BODY + b" ", NOW)
        self.fails("signature mismatch", SECRET, HEADER, BODY + b" ", T + W + 1)

    def test_rejects_a_stale_time(self):
        self.fails("signature expired", SECRET, HEADER, BODY, T + W + 1)

    def test_rejects_a_widened_window(self):
        widened = HEADER.replace(f"w={W}", f"w={W * 1000}")
        self.assertNotEqual(widened, HEADER)
        self.fails("signature mismatch", SECRET, widened, BODY, T + W + 1)

    def test_rejects_a_hex_decoded_secret(self):
        decoded = bytes.fromhex(SECRET.removeprefix("whsec_"))
        self.assertEqual(len(decoded), 32)
        self.fails("signature mismatch", decoded, HEADER, BODY, NOW)

    def test_accepts_both_edges_of_the_window_and_nothing_past_them(self):
        self.assertTrue(verify(SECRET, HEADER, BODY, T + W))
        self.assertTrue(verify(SECRET, HEADER, BODY, T - W))
        self.fails("signature expired", SECRET, HEADER, BODY, T - W - 1)

    def test_reads_the_clock_in_seconds_when_now_is_omitted(self):
        fresh = int(time.time())
        mac = hmac.new(SECRET.encode(), f"{fresh}.{W}.".encode() + BODY, hashlib.sha256).hexdigest()
        self.assertTrue(verify(SECRET, f"t={fresh},w={W},v1={mac}", BODY))
        self.fails("signature expired", SECRET, HEADER, BODY)

    def test_ignores_unknown_header_keys(self):
        self.assertTrue(verify(SECRET, HEADER + ",v0=00,x", BODY, NOW))

    def test_splits_each_part_at_its_first_equals_sign(self):
        trailing = re.sub(r"v1=([0-9a-f]+)", r"v1=\1=00", HEADER)
        self.assertNotEqual(trailing, HEADER)
        self.fails("malformed signature", SECRET, trailing, BODY, NOW)

    def test_rejects_a_header_missing_t_w_or_v1(self):
        for key in ("t", "w", "v1"):
            stripped = ",".join(p for p in HEADER.split(",") if not p.startswith(f"{key}="))
            self.assertNotEqual(stripped, HEADER)
            self.fails("malformed signature", SECRET, stripped, BODY, NOW)
        self.fails("malformed signature", SECRET, None, BODY, NOW)
