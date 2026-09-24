import hashlib
import hmac
import json
import re
import time


def verify_fiatless_signature(secret, header, raw_body, now=None):
    """secret: the whole "whsec_…" string. raw_body: the request bytes, before any parsing."""
    fields = {}
    for part in (header or "").split(","):
        key, _, value = part.strip().partition("=")
        fields[key] = value
    t, w, v1 = fields.get("t", ""), fields.get("w", ""), fields.get("v1", "")
    if not (re.fullmatch(r"[0-9]+", t) and re.fullmatch(r"[1-9][0-9]*", w)
            and re.fullmatch(r"[0-9a-fA-F]{64}", v1)):
        raise ValueError("malformed signature")
    key = secret.encode() if isinstance(secret, str) else secret
    mac = hmac.new(key, f"{t}.{w}.".encode() + raw_body, hashlib.sha256).hexdigest()
    if not hmac.compare_digest(mac, v1.lower()):
        raise ValueError("signature mismatch")
    if abs((time.time() if now is None else now) - int(t)) > int(w):
        raise ValueError("signature expired")
    return json.loads(raw_body)
