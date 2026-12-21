import assert from "node:assert/strict";
import test from "node:test";
import { STEP_UP_HEADER, withStepUp } from "./stepUp.js";

type Reply = { status: number };
const asked = (reply: Reply) => reply.status === 428;

// The page sends the change, and only when it is asked for a code opens the dialog: each code typed goes again with the
// change, a refused one keeps the dialog open, and the first one taken is the answer.
test("a change asked for a fresh code goes again with each code typed until one is taken", async () => {
  const sent: Record<string, string>[] = [];
  const answers = [428, 428, 200];
  const send = async (headers: Record<string, string>) => (sent.push(headers), { status: answers.shift()! });
  const kept: boolean[] = [];
  const modal = {
    async get2FaConfirmationResult(_title?: string, verifying?: (code: string) => Promise<boolean> | boolean) {
      for (const code of ["111111", "222222"]) kept.push(await verifying!(code));
      return { mode: "totp", result: "222222" };
    },
  };
  assert.deepEqual(await withStepUp(send, asked, modal), { status: 200 });
  assert.deepEqual(kept, [false, true], "the refused code kept the dialog open");
  assert.deepEqual(sent, [
    {},
    { [STEP_UP_HEADER]: JSON.stringify({ mode: "totp", result: "111111" }) },
    { [STEP_UP_HEADER]: JSON.stringify({ mode: "totp", result: "222222" }) },
  ]);
});

test("a change nobody asks a code for opens no dialog; a cancelled dialog, or none, answers the refusal", async () => {
  let opened = 0;
  const modal = {
    async get2FaConfirmationResult(): Promise<{ mode?: string }> {
      opened += 1;
      throw "Cancel";
    },
  };
  assert.deepEqual(await withStepUp(async () => ({ status: 200 }), asked, modal), { status: 200 });
  assert.equal(opened, 0);
  assert.deepEqual(await withStepUp(async () => ({ status: 428 }), asked, modal), { status: 428 });
  assert.equal(opened, 1);
  assert.deepEqual(await withStepUp(async () => ({ status: 428 }), asked, undefined), { status: 428 });
});

// The dialog says what the change does, a sentence the page gives, under the plugin's "You are approving".
test("the code's dialog lists what the change does, where the page says it", async () => {
  const shown: unknown[] = [];
  const modal = {
    async get2FaConfirmationResult(
      _title?: string,
      _verifying?: (code: string) => Promise<boolean> | boolean,
      content?: { items?: string[] },
    ): Promise<{ mode?: string }> {
      shown.push(content);
      throw "Cancel";
    },
  };
  await withStepUp(async () => ({ status: 428 }), asked, modal, "Send 0.5 BTC to bc1qexample");
  await withStepUp(async () => ({ status: 428 }), asked, modal);
  assert.deepEqual(shown, [{ items: ["Send 0.5 BTC to bc1qexample"] }, undefined]);
});
