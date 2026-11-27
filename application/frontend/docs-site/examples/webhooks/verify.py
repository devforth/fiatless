import base64
import hashlib
import hmac
import json
import re
import time


def verify_fiatless_signature(secret, headers, raw_body, now=None):
    """Standard Webhooks' check by hand, where no library fits. secret: the whole "whsec_…" string.
    headers: the request's, read by lowercase name. raw_body: the request bytes, before any parsing."""
    msg_id = headers.get("webhook-id") or ""
    timestamp = headers.get("webhook-timestamp") or ""
    signatures = headers.get("webhook-signature") or ""
    if not (msg_id and re.fullmatch(r"[0-9]+", timestamp) and signatures):
        raise ValueError("malformed signature")
    key = base64.b64decode(secret.removeprefix("whsec_"))
    mac = hmac.new(key, f"{msg_id}.{timestamp}.".encode() + raw_body, hashlib.sha256).digest()
    expected = base64.b64encode(mac)
    entries = (entry.partition(",") for entry in signatures.split(" "))
    if not any(version == "v1" and hmac.compare_digest(signature.encode(), expected)
               for version, _, signature in entries):
        raise ValueError("signature mismatch")
    if abs((time.time() if now is None else now) - int(timestamp)) > 300:
        raise ValueError("signature expired")
    return json.loads(raw_body)
