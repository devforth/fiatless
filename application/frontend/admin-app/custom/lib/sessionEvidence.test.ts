import assert from "node:assert/strict";
import test from "node:test";
import { expiredSession, sessionEvidence } from "./sessionEvidence.js";

test("session copy uses actual server timestamps and only claims observed expiry", () => {
  const evidence = { iat: 1_800_000_000, exp: 1_800_043_200 };
  assert.deepEqual(sessionEvidence({ ...evidence, token: "secret", dbUser: { email: "private" } }), evidence);
  assert.equal(expiredSession(JSON.stringify(evidence), evidence.exp * 1000 - 1), null);
  assert.deepEqual(expiredSession(JSON.stringify(evidence), evidence.exp * 1000), evidence);
  for (const invalid of [null, "bad", {}, { iat: 2, exp: 1 }, { iat: "1", exp: 2 }, { iat: 1, exp: 1e20 }]) {
    assert.equal(sessionEvidence(invalid), null);
  }
  assert.equal(expiredSession("invalid JSON"), null);
  assert.equal(expiredSession(null), null);
});
