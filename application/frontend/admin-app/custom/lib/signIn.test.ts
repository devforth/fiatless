import assert from "node:assert/strict";
import test from "node:test";
import { CODE_STEP_PATHS, readableDuration, sessionEndedLine, signInMessages, stepDots } from "./signIn.js";

test("the vendor's sign-in words become the S words, remember-me named by its real duration", () => {
  const words = signInMessages("12h");
  assert.equal(words["Remember me"], "Stay signed in for 12 hours");
  assert.equal(words["Login to your account"], "Continue");
  assert.equal(words["Your password"], "Password");
  assert.equal(words["Back to login"], "Back");
  assert.equal(words["Authenticator code"], "Code");
  assert.equal(signInMessages("1d")["Remember me"], "Stay signed in for 1 day");
  assert.equal(readableDuration("90m"), "90 minutes");
  assert.equal(readableDuration(undefined), "12 hours");
});

test("the setup step names the time the plugin gives to scan the code", async () => {
  const { twoFactorOptions } = await import("../../src/twoFactor.js");
  assert.equal(twoFactorOptions("testnet").totpSetupValidityPeriod, "5m");
  assert.equal(signInMessages("12h")["Scan the QR code with your authenticator app"], "Scan it within 5 minutes");
});

test("a session that ran out names its length; any other ending says nothing", () => {
  assert.equal(sessionEndedLine({ iat: 1_800_000_000, exp: 1_800_043_200 }), "Session ended after 12 hours");
  assert.equal(sessionEndedLine({ iat: 1_800_000_000, exp: 1_800_003_600 }), "Session ended after 1 hour");
  assert.equal(sessionEndedLine({ iat: 1_800_000_000, exp: 1_800_001_000 }), "Session ended");
  assert.equal(sessionEndedLine(null), "");
});

test("two steps as dots: the current one a ring, the done one filled, each with its words for a screen reader", () => {
  assert.deepEqual(stepDots(1), [
    { label: "Password", state: "now", sr: "Step 1 of 2, now: Password" },
    { label: "Code", state: "todo", sr: "Step 2 of 2, to do: Code" },
  ]);
  assert.deepEqual(
    stepDots(2).map((dot) => dot.state),
    ["done", "now"],
  );
  assert.deepEqual(CODE_STEP_PATHS, ["/confirm2fa", "/setup2fa"]);
});
