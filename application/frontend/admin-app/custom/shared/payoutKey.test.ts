import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { consoleKeyLink, keyCreatesPayouts, keyRefused } from "./payoutKey.js";

test("only the backend's no hides New payout: a failed or odd read leaves it, and its 403 is told apart", () => {
  assert.equal(keyCreatesPayouts(true, { creates_payouts: false }), false);
  assert.equal(keyCreatesPayouts(true, { creates_payouts: true }), true);
  assert.equal(keyCreatesPayouts(false, { error: "The backend did not answer" }), true);
  assert.equal(keyCreatesPayouts(true, null), true);
  assert.equal(keyRefused(403, { error: { code: "permission_denied", message: "permission denied" } }), true);
  // The console's own refusal of the session's role is another 403.
  assert.equal(keyRefused(403, { error: "Your role does not hold custom:withdrawals.create" }), false);
  assert.equal(keyRefused(422, { error: { code: "permission_denied" } }), false);
});

test("the line links a section the docs site has", () => {
  const link = consoleKeyLink("https://docs.example");
  assert.equal(link, "https://docs.example/operate/run/access#console-key");
  const page = readFileSync(new URL("../../../docs-site/operate/run/access.md", import.meta.url), "utf8");
  assert.match(page, /^### .* \{#console-key\}$/m);
});
